//go:build integration
// +build integration

package mongo

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
)

// TestDDLWorkloadIntegration runs DDL (index build and drop, a temporary
// collection, renames of the workload collection) while workers insert,
// update, and read, then checks that no document went to a stray collection
// and that everything the DDL changed was undone.
func TestDDLWorkloadIntegration(t *testing.T) {
	runDDLWorkloadIntegration(t, config.DDLRenameCoord, false)
}

// TestDDLWorkloadShardedIntegration runs the same DDL on a sharded workload
// collection through mongos (coordinated and live renames): the collection
// is renamed and renamed back while sharded, and stays sharded on its key.
// Opt-in like the other mongos test: CI runs replica sets with
// PLGM_IT_REQUIRE_MONGO set, where a missing mongos must skip, not fail.
func TestDDLWorkloadShardedIntegration(t *testing.T) {
	if !integrationBoolEnv("PLGM_IT_ENABLE_MONGOS_SHARD_TEST") {
		t.Skip("skipping sharded DDL integration test: set PLGM_IT_ENABLE_MONGOS_SHARD_TEST=true and point PLGM_IT_MONGO_URI at a mongos")
	}
	client := connectIntegrationMongoOrSkip(t)
	requireMongosOrSkip(t, client)
	requireShardingPrivilegesOrSkip(t, client)
	client.Disconnect(context.Background())
	for _, mode := range []string{config.DDLRenameCoord, config.DDLRenameLive} {
		t.Run(mode, func(t *testing.T) { runDDLWorkloadIntegration(t, mode, true) })
	}
}

// TestDDLWorkloadLiveIntegration renames without pausing traffic: writes to
// the old name create stray collections, which the end of the run drops
// before the collection gets its name back.
func TestDDLWorkloadLiveIntegration(t *testing.T) {
	runDDLWorkloadIntegration(t, config.DDLRenameLive, false)
}

func runDDLWorkloadIntegration(t *testing.T, renameMode string, sharded bool) {
	client := connectIntegrationMongoOrSkip(t)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) }) // after the database drops registered below
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dbName := fmt.Sprintf("plgm_it_ddl_%d", time.Now().UnixNano())
	db := client.Database(dbName)
	t.Cleanup(func() { _ = db.Drop(context.Background()) })

	cols := []config.CollectionDefinition{{
		DatabaseName: dbName, Name: "flights",
		Fields: map[string]config.CollectionField{
			"flight_id": {Type: "int"},
			"status":    {Type: "string", Enum: []interface{}{"open", "closed"}},
			"gate":      {Type: "string"},
		},
		Indexes: []config.IndexDefinition{{Keys: config.IndexKeys{{Field: "status", Value: int32(1)}}}},
	}}
	if sharded {
		cols[0].ShardConfig = &config.ShardConfig{Key: config.IndexKeys{{Field: "flight_id", Value: "hashed"}}}
	}
	queries := []config.QueryDefinition{
		{Database: dbName, Collection: "flights", Operation: "find", Filter: map[string]interface{}{"flight_id": "<int>"}, Limit: 5},
		{Database: dbName, Collection: "flights", Operation: "updateOne", Filter: map[string]interface{}{"flight_id": "<int>"}, Update: map[string]interface{}{"$set": map[string]interface{}{"gate": "<string>"}}},
		{Database: dbName, Collection: "flights", Operation: "aggregate", Pipeline: []interface{}{map[string]interface{}{"$match": map[string]interface{}{"status": "open"}}, map[string]interface{}{"$limit": 5}}},
	}
	if err := config.NormalizeAndValidateQueries(queries); err != nil {
		t.Fatal(err)
	}
	queries, err := config.ValidateAndBindQueriesToCollections(queries, cols)
	if err != nil {
		t.Fatal(err)
	}
	defs, err := config.ParseDDLBytes([]byte(fmt.Sprintf(`[
		{"label":"gate index","database":%[1]q,"collection":"flights","operation":"createIndex","keys":{"gate":1},"name":"ddl_gate","revert":{"after":"300ms"}},
		{"label":"swap","database":%[1]q,"collection":"flights","operation":"renameCollection","to":"flights_ddl_<seq>","revert":{"after":"300ms"}},
		{"label":"tmp","database":%[1]q,"collection":"ddl_tmp_<seq>","operation":"createCollection"},
		{"label":"tmp index","database":%[1]q,"collection":"ddl_tmp_<seq>","operation":"createIndex","keys":{"a":1}}
	]`, dbName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.ValidateDDLDefinitions(defs, cols); err != nil {
		t.Fatal(err)
	}

	cfg := config.AppConfig{
		Duration: "5s", StatusRefreshRateSec: 1, Concurrency: 8, DocumentsCount: 2000, SeedBatchSize: 500, SeedConcurrency: 2,
		InsertPercent: 40, FindPercent: 25, UpdatePercent: 25, AggregatePercent: 10,
		FindBatchSize: 10, FindLimit: 5, InsertBatchSize: 10, InsertCacheSize: 100, RecordPoolBootstrapSample: 500, RecordPoolMaxSize: 10000,
		ExistingRecordHitRate: 90, OpTimeoutMs: 2000,
		DDLWorkload: &config.DDLWorkloadConfig{Enabled: true, Interval: "250ms", StartAfter: "300ms", StopBefore: "500ms", RenameMode: renameMode},
	}
	cfg.WebUI.Enabled = true
	config.ApplyDDLDefaults(&cfg)
	if err := config.ValidateDDLWorkload(&cfg); err != nil {
		t.Fatal(err)
	}
	file := &config.CollectionsFile{Collections: cols}
	if err := CheckDDLLeftovers(ctx, client, defs, false); err != nil {
		t.Fatal(err)
	}
	if err := CreateCollectionsFromConfig(ctx, db, file, true); err != nil {
		t.Fatal(err)
	}
	if err := CreateIndexesFromConfig(ctx, db, file); err != nil {
		t.Fatal(err)
	}
	if err := InsertRandomDocuments(ctx, db, cols[0], cfg.DocumentsCount, &cfg); err != nil {
		t.Fatal(err)
	}

	c := stats.NewCollector()
	if err := RunWorkload(WithDDLWorkload(ctx, defs), db, cols, queries, &cfg, c); err != nil {
		t.Fatal(err)
	}

	byLabel := map[string]int{}
	strays := 0
	for _, e := range c.DDLEvents() {
		if e.Operation == "dropStray" {
			strays++
		}
		if e.OK && e.Kind == stats.DDLKindStatement {
			byLabel[e.Label]++
		}
		if !e.OK && !e.Skipped {
			t.Errorf("DDL event failed: %+v", e)
		}
	}
	if byLabel["swap"] == 0 || byLabel["gate index"] == 0 || byLabel["tmp"] == 0 {
		t.Fatalf("statements that ran: %v", byLabel)
	}
	if renameMode == config.DDLRenameCoord && strays != 0 {
		t.Fatalf("coordinated renames left %d stray collection(s)", strays)
	}
	t.Logf("%s: %d stray collection(s) dropped, renames %d", renameMode, strays, byLabel["swap"])
	cmp := c.DDLLatency()
	if cmp == nil || cmp.BusySec <= 0 || len(cmp.Rows) == 0 || cmp.Rows[0].Op != "total" {
		t.Fatalf("no during-vs-outside DDL latency: %+v", cmp)
	}
	if total := cmp.Rows[0]; total.During.Ops == 0 || total.Outside.Ops == 0 {
		t.Fatalf("operations during DDL %d, outside %d: both must be counted", total.During.Ops, total.Outside.Ops)
	}
	c.AddUIChartSample(stats.UIChartSample{Elapsed: 6})
	marked := false
	for _, p := range c.UIChartHistory(0) {
		marked = marked || strings.Contains(p.Marker, "DDL swap")
	}
	if !marked {
		t.Fatal("no dashboard marker for the rename")
	}
	if atomic.LoadUint64(&c.InsertOps) == 0 || atomic.LoadUint64(&c.UpdateOps) == 0 {
		t.Fatal("the workload did not write")
	}

	names, err := db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "flights" {
		t.Fatalf("collections after the run = %v, want only flights (renamed back, temporary ones dropped, no stray collection)", names)
	}
	indexes := existingIndexNames(ctx, db.Collection("flights"))
	if indexes["ddl_gate"] || !indexes["status_1"] {
		t.Fatalf("indexes after the run = %v", indexes)
	}
	n, err := db.Collection("flights").CountDocuments(ctx, bson.D{})
	if err != nil || n < int64(cfg.DocumentsCount) {
		t.Fatalf("flights has %d documents (err %v), want at least the %d seeded", n, err, cfg.DocumentsCount)
	}
	if sharded {
		// The cluster's catalog holds the original name, still sharded on
		// its key, and no renamed or stray name.
		cur, err := client.Database("config").Collection("collections").Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$regex", Value: "^" + dbName + `\.`}}}})
		if err != nil {
			t.Fatal(err)
		}
		var docs []bson.M
		if err := cur.All(ctx, &docs); err != nil {
			t.Fatal(err)
		}
		if len(docs) != 1 || docs[0]["_id"] != dbName+".flights" {
			t.Fatalf("config.collections for %s = %v, want only %s.flights", dbName, docs, dbName)
		}
		if key, _ := docs[0]["key"].(bson.D); len(key) != 1 || key[0].Key != "flight_id" || key[0].Value != "hashed" {
			t.Fatalf("shard key after the run = %v", docs[0]["key"])
		}
	}
}

func TestCheckDDLLeftoversIntegration(t *testing.T) {
	client := connectIntegrationMongoOrSkip(t)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) }) // after the database drops registered below
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dbName := fmt.Sprintf("plgm_it_ddl_left_%d", time.Now().UnixNano())
	db := client.Database(dbName)
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	if _, err := db.Collection("flights_ddl_7").InsertOne(ctx, bson.D{{Key: "x", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	defs := []config.DDLDefinition{{Database: dbName, Collection: "flights", Operation: config.DDLRenameCollection, To: "flights_ddl_<seq>"}}
	err := CheckDDLLeftovers(ctx, client, defs, false)
	if err == nil || !strings.Contains(err.Error(), "flights_ddl_7") || !strings.Contains(err.Error(), "recover_renames") {
		t.Fatalf("err = %v", err)
	}
	if err := CheckDDLLeftovers(ctx, client, defs, true); err != nil {
		t.Fatal(err)
	}
	names, _ := db.ListCollectionNames(ctx, bson.D{})
	if len(names) != 1 || names[0] != "flights" {
		t.Fatalf("collections after recovery = %v", names)
	}
	if err := CheckDDLLeftovers(ctx, client, defs, false); err != nil {
		t.Fatalf("nothing left over: %v", err)
	}
}

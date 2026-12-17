//go:build integration
// +build integration

package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/oplogimport"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	"go.mongodb.org/mongo-driver/v2/bson"
	driverMongo "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// TestOplogWorkloadIntegration writes known traffic (with canary values) on a
// replica set, reads those oplog entries, derives a workload from them, and
// runs it on a fresh database: no errors, updates and deletes find their
// documents, the mix matches the oplog's, transactions run, the indexes
// exist, and no canary value reached the definitions.
func TestOplogWorkloadIntegration(t *testing.T) {
	client := connectIntegrationMongoOrSkip(t)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) }) // after the database drops registered below
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	var hello bson.M
	if err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		skipIntegration(t, "skipping oplog integration test: hello failed: %v", err)
	}
	if hello["setName"] == nil {
		skipIntegration(t, "skipping oplog integration test: %s is not a replica set member (an oplog and transactions need one)", integrationMongoURI())
	}

	stamp := time.Now().UnixNano()
	source := fmt.Sprintf("plgm_it_oplog_src_%d", stamp)
	t.Cleanup(func() { _ = client.Database(source).Drop(context.Background()) })

	var last bson.M
	if err := client.Database("local").Collection("oplog.rs").FindOne(ctx, bson.D{}, options.FindOne().SetSort(bson.D{{Key: "$natural", Value: -1}})).Decode(&last); err != nil {
		skipIntegration(t, "skipping oplog integration test: cannot read local.oplog.rs: %v", err)
	}
	start := last["ts"]

	// Source traffic: 200 inserts, then updates (nested, array, $inc) and
	// deletes on seeded documents, and transactions across two collections.
	src := client.Database(source)
	if _, err := src.Collection("orders").Indexes().CreateOne(ctx, mongoIndex(bson.D{{Key: "customer_email", Value: 1}}, true)); err != nil {
		t.Fatal(err)
	}
	var docs []interface{}
	for i := 0; i < 200; i++ {
		docs = append(docs, bson.D{
			{Key: "customer_email", Value: fmt.Sprintf("canary.user%d@example.test", i)},
			{Key: "status", Value: []string{"canary_new", "canary_paid", "canary_sent"}[i%3]},
			{Key: "total", Value: 987654.5 + float64(i)},
			{Key: "qty", Value: int32(i % 5)},
			{Key: "items", Value: bson.A{bson.D{{Key: "sku", Value: fmt.Sprintf("CANARYSKU-%d", i)}}}},
			{Key: "address", Value: bson.D{{Key: "city", Value: "CanaryCity"}}},
		})
	}
	res, err := src.Collection("orders").InsertMany(ctx, docs)
	if err != nil {
		t.Fatal(err)
	}
	ids := res.InsertedIDs
	for i := 0; i < 120; i++ {
		u := bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: "canary_shipped"}}}, {Key: "$inc", Value: bson.D{{Key: "qty", Value: int32(1)}}}}
		if i%3 == 1 {
			u = bson.D{{Key: "$set", Value: bson.D{{Key: "address.city", Value: "CanaryTown"}}}}
		} else if i%3 == 2 {
			u = bson.D{{Key: "$push", Value: bson.D{{Key: "items", Value: bson.D{{Key: "sku", Value: "CANARYSKU-X"}}}}}}
		}
		if _, err := src.Collection("orders").UpdateOne(ctx, bson.D{{Key: "_id", Value: ids[i]}}, u); err != nil {
			t.Fatal(err)
		}
	}
	for i := 150; i < 170; i++ {
		if _, err := src.Collection("orders").DeleteOne(ctx, bson.D{{Key: "_id", Value: ids[i]}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if _, err := src.Collection("customers").InsertOne(ctx, bson.D{{Key: "_id", Value: int32(424242 + i)}, {Key: "name", Value: "Canary Person"}, {Key: "tier", Value: int32(i % 2)}}); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := client.StartSession()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		_, err := sess.WithTransaction(ctx, func(sc context.Context) (interface{}, error) {
			if _, err := src.Collection("customers").UpdateOne(sc, bson.D{{Key: "_id", Value: int32(424242 + i%10)}}, bson.D{{Key: "$set", Value: bson.D{{Key: "tier", Value: int32(i + 7)}}}}); err != nil {
				return nil, err
			}
			return src.Collection("orders").UpdateOne(sc, bson.D{{Key: "_id", Value: ids[180+i]}}, bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: fmt.Sprintf("canary_tx_%d", i)}}}})
		})
		if err != nil {
			sess.EndSession(ctx)
			t.Fatalf("transaction: %v", err)
		}
	}
	sess.EndSession(ctx)

	// The oplog entries written since start, as a BSON stream (what
	// mongodump writes).
	cur, err := client.Database("local").Collection("oplog.rs").Find(ctx, bson.D{{Key: "ts", Value: bson.D{{Key: "$gt", Value: start}}}}, options.Find().SetSort(bson.D{{Key: "$natural", Value: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	for cur.Next(ctx) {
		stream.Write(cur.Current)
	}
	if err := cur.Err(); err != nil {
		t.Fatal(err)
	}
	cur.Close(ctx)

	result, err := oplogimport.Analyze([]oplogimport.Input{{Name: "oplog.bson", R: &stream}}, oplogimport.Options{Namespaces: []string{source + ".*"}})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(result)
	for _, canary := range []string{"canary", "example.test", "987654", "424242"} {
		if strings.Contains(strings.ToLower(string(out)), canary) {
			t.Fatalf("a source value (%q) reached the derived workload", canary)
		}
	}

	// Run it on a fresh database with the same collection names.
	target := fmt.Sprintf("plgm_it_oplog_dst_%d", stamp)
	t.Cleanup(func() { _ = client.Database(target).Drop(context.Background()) })
	cols := result.Collections
	for i := range cols {
		cols[i].DatabaseName = target
	}
	queries := result.Queries
	for i := range queries {
		queries[i].Database = target
	}
	if err := config.NormalizeAndValidateQueries(queries); err != nil {
		t.Fatal(err)
	}
	if queries, err = config.ValidateAndBindQueriesToCollections(queries, cols); err != nil {
		t.Fatal(err)
	}
	st := result.Settings
	cfg := config.AppConfig{
		Duration: "6s", StatusRefreshRateSec: 1, Concurrency: 4, DropCollections: true,
		DocumentsCount: 0, SeedBatchSize: 100, SeedConcurrency: 1,
		InsertPercent: st.InsertPercent, UpdatePercent: st.UpdatePercent, DeletePercent: st.DeletePercent,
		UseTransactions: st.UseTransactions, TransactionPercent: st.TransactionPercent, MaxTransactionOps: st.MaxTransactionOps,
		FindBatchSize: 10, FindLimit: 5, InsertBatchSize: 10, InsertCacheSize: 100, RecordPoolBootstrapSample: 500, RecordPoolMaxSize: 10000,
		ExistingRecordHitRate: 100, OpTimeoutMs: 2000,
	}
	cfg.WebUI.Enabled = true
	db := client.Database(target)
	file := &config.CollectionsFile{Collections: cols}
	if err := CreateCollectionsFromConfig(ctx, db, file, true); err != nil {
		t.Fatal(err)
	}
	if err := CreateIndexesFromConfig(ctx, db, file); err != nil {
		t.Fatal(err)
	}
	for _, col := range cols {
		if err := InsertRandomDocuments(ctx, db, col, col.SeedCount(cfg.DocumentsCount), &cfg); err != nil {
			t.Fatalf("seed %s: %v", col.Name, err)
		}
	}
	c := stats.NewCollector()
	if err := RunWorkload(ctx, db, cols, queries, &cfg, c); err != nil {
		t.Fatal(err)
	}

	acc := c.AccuracyStats()
	if acc.UpdateOps == 0 || float64(acc.UpdateMatched) < 0.95*float64(acc.UpdateOps) {
		t.Fatalf("updates found their documents %d of %d times", acc.UpdateMatched, acc.UpdateOps)
	}
	if acc.DeleteOps > 0 && float64(acc.DeleteDeleted) < 0.9*float64(acc.DeleteOps) {
		t.Fatalf("deletes found their documents %d of %d times", acc.DeleteDeleted, acc.DeleteOps)
	}
	ins, upd, del, tx := atomic.LoadUint64(&c.InsertOps), atomic.LoadUint64(&c.UpdateOps), atomic.LoadUint64(&c.DeleteOps), atomic.LoadUint64(&c.TransOps)
	if c.FindOps != 0 || c.AggOps != 0 {
		t.Fatalf("an oplog workload sent reads: find %d aggregate %d", c.FindOps, c.AggOps)
	}
	if st.UseTransactions && tx == 0 {
		t.Fatal("no transaction ran")
	}
	total := float64(ins + upd + del + tx)
	for name, got := range map[string]struct {
		n    uint64
		want int
	}{"insert": {ins, st.InsertPercent}, "update": {upd, st.UpdatePercent}, "delete": {del, st.DeletePercent}} {
		// Operations inside transactions are counted as their type too, so
		// allow for the transaction share.
		if pct := 100 * float64(got.n) / total; math.Abs(pct-float64(got.want)) > 2+float64(st.TransactionPercent) {
			t.Fatalf("%s share %.1f%%, want %d%% (+/- 2): insert %d update %d delete %d tx %d", name, pct, got.want, ins, upd, del, tx)
		}
	}
	idx, err := db.Collection("orders").Indexes().ListSpecifications(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range idx {
		if s.Name == "customer_email_1" && s.Unique != nil && *s.Unique {
			found = true
		}
	}
	if !found {
		t.Fatalf("the unique index from the oplog was not created: %+v", idx)
	}
	t.Logf("insert %d update %d delete %d transactions %d; updates matched %d/%d; mix %+v", ins, upd, del, tx, acc.UpdateMatched, acc.UpdateOps, st)
}

func mongoIndex(keys bson.D, unique bool) driverMongo.IndexModel {
	return driverMongo.IndexModel{Keys: keys, Options: options.Index().SetUnique(unique)}
}

//go:build integration
// +build integration

package multitarget

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/datagen"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/db"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/mongo"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
)

// integrationTargets returns the instances A (recording), B, and C. B and C
// must be separate mongod instances: every target uses the same database.
func integrationTargets(t *testing.T) (string, string, string) {
	t.Helper()
	a := os.Getenv("PLGM_IT_MONGO_URI")
	if a == "" {
		a = "mongodb://127.0.0.1:30777"
	}
	b, c := os.Getenv("PLGM_IT_MONGO_URI_B"), os.Getenv("PLGM_IT_MONGO_URI_C")
	if b == "" || c == "" {
		t.Skip("skipping multi-target integration test: set PLGM_IT_MONGO_URI_B and PLGM_IT_MONGO_URI_C to two more MongoDB instances")
	}
	for _, u := range []string{a, b, c} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := db.Connect(ctx, &config.AppConfig{URI: u}, "admin")
		if err == nil {
			err = conn.Client.Ping(ctx, nil)
			conn.Disconnect(context.Background())
		}
		cancel()
		if err != nil {
			t.Skipf("skipping multi-target integration test: %s unreachable: %v", u, err)
		}
	}
	return a, b, c
}

func intPtr(v int) *int { return &v }

// TestMultiTargetReplayIntegration records a workload on instance A, then
// replays it on B and C, sequentially and concurrently, from the same seeded
// starting data, and runs a deterministic workload on B and C. Every
// comparison of C with B must show identical results.
func TestMultiTargetReplayIntegration(t *testing.T) {
	uriA, uriB, uriC := integrationTargets(t)
	t.Cleanup(func() { datagen.ConfigureSeed(0) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dbName := fmt.Sprintf("plgm_it_multi_target_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, u := range []string{uriA, uriB, uriC} {
			if conn, err := db.Connect(context.Background(), &config.AppConfig{URI: u}, dbName); err == nil {
				_ = conn.Database.Drop(context.Background())
				conn.Disconnect(context.Background())
			}
		}
	})
	collections := []config.CollectionDefinition{
		{DatabaseName: dbName, Name: "users", Fields: map[string]config.CollectionField{
			"age": {Type: "int", Min: intPtr(18), Max: intPtr(90)}, "name": {Type: "string", Provider: "first_name"},
		}, Indexes: []config.IndexDefinition{{Keys: config.IndexKeys{{Field: "age", Value: int32(1)}}}}},
	}
	queries := []config.QueryDefinition{
		{Name: "users_by_age", Database: dbName, Collection: "users", Operation: "find", Filter: map[string]interface{}{"age": map[string]interface{}{"$gte": "<int>"}}},
		{Name: "touch_user", Database: dbName, Collection: "users", Operation: "updateOne", Filter: map[string]interface{}{"age": "<int>"}, Update: map[string]interface{}{"$inc": map[string]interface{}{"age": 1}}},
		{Name: "drop_user", Database: dbName, Collection: "users", Operation: "deleteOne", Filter: map[string]interface{}{"age": "<int>"}},
	}
	dir := t.TempDir()
	// One worker keeps the replayed writes in one order, so B and C must
	// return identical results.
	base := config.AppConfig{
		Duration: "1s", StatusRefreshRateSec: 1, Concurrency: 1, RandomSeed: 2026, DropCollections: true,
		DocumentsCount: 200, SeedBatchSize: 50, SeedConcurrency: 1,
		FindPercent: 60, UpdatePercent: 20, DeletePercent: 5, InsertPercent: 15,
		FindBatchSize: 5, FindLimit: 5, InsertBatchSize: 5, InsertCacheSize: 50, RecordPoolBootstrapSample: 50, RecordPoolMaxSize: 1000,
		ExistingRecordHitRate: 50, InsightsEnabled: true, InsightsSamplingRate: 1, InsightsMaxEvents: 1000, InsightsMaxGroups: 500,
		WorkloadRecordOutcomes: true, WorkloadRecordResultChecksums: true,
	}
	base.WebUI.Enabled = true

	recPath := filepath.Join(dir, "rec.ndjson")
	recCfg := base
	recCfg.URI, recCfg.WorkloadRecordEnabled, recCfg.WorkloadRecordPath, recCfg.WorkloadDataFingerprint = uriA, true, recPath, config.DataFingerprintCounts
	config.NormalizeWorkloadRecordReplay(&recCfg)
	connA, err := db.Connect(ctx, &recCfg, dbName)
	if err != nil {
		t.Fatal(err)
	}
	defer connA.Disconnect(context.Background())
	if err := DefaultPrepare(ctx, &Target{Config: &recCfg, Collections: collections}, connA.Database); err != nil {
		t.Fatalf("prepare A: %v", err)
	}
	recCtx, finish := mongo.WithWorkloadRecordingSession(ctx)
	recorded := stats.NewCollector()
	err = mongo.RunWorkload(recCtx, connA.Database, collections, config.CloneQueries(queries), &recCfg, recorded)
	finish()
	if err != nil {
		t.Fatalf("record on A: %v", err)
	}
	info, err := workloadrec.Scan(recPath)
	if err != nil || info.Ops == 0 || info.Header.DataFingerprint == nil {
		t.Fatalf("recording: %+v %v", info, err)
	}

	for _, mode := range []string{config.WorkloadTargetsSequential, config.WorkloadTargetsConcurrent} {
		t.Run("replay "+mode, func(t *testing.T) {
			cfg := base
			cfg.WorkloadReplayEnabled, cfg.WorkloadReplayPath = true, recPath
			cfg.WorkloadReplayOutcomesPath = filepath.Join(t.TempDir(), "out.ndjson")
			cfg.WorkloadReplayTargets = []config.ReplayTarget{{Label: "b", URI: uriB}, {Label: "c", URI: uriC}}
			cfg.WorkloadReplayTargetsMode = mode
			config.NormalizeWorkloadRecordReplay(&cfg)
			p, err := NewPlan(&cfg, dbName, collections, queries)
			if err != nil {
				t.Fatal(err)
			}
			p.WriteReports = true
			res := p.Run(ctx)
			t.Log(res.SummaryText())
			for _, s := range res.Targets {
				if s.Status != StatusComplete || s.OpsDone != info.Ops || s.DataFingerprintMatch == nil || !*s.DataFingerprintMatch {
					t.Fatalf("target %s = %+v", s.Label, s)
				}
			}
			if mode == config.WorkloadTargetsConcurrent && res.Targets[1].LagMaxMs == nil {
				t.Fatal("a concurrent replay must report client-side lag")
			}
			c := res.Comparisons[0]
			if c.Error != "" || c.Report == nil || !c.Report.IdentityMatch || c.DifferingOps != 0 || c.Report.Overall.Matched != info.Ops || c.Report.Overall.ChecksumsCompared == 0 {
				t.Fatalf("b vs c = %+v overall %+v", c, c.Report.Overall)
			}
			for _, path := range []string{c.JSONPath, c.HTMLPath, p.Targets[0].OutcomesPath, p.Targets[1].OutcomesPath} {
				if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
					t.Fatalf("%s: %v %v", path, st, err)
				}
			}
		})
	}

	t.Run("deterministic concurrent", func(t *testing.T) {
		cfg := base
		cfg.Duration = "3s"
		cfg.WorkloadDeterministic, cfg.OperationsPerWorker = true, 200
		cfg.WorkloadDeterministicOutcomesPath = filepath.Join(t.TempDir(), "det.ndjson")
		cfg.WorkloadReplayTargets = []config.ReplayTarget{{Label: "b", URI: uriB}, {Label: "c", URI: uriC}}
		cfg.WorkloadReplayTargetsMode = config.WorkloadTargetsConcurrent
		config.NormalizeWorkloadRecordReplay(&cfg)
		p, err := NewPlan(&cfg, dbName, collections, queries)
		if err != nil {
			t.Fatal(err)
		}
		res := p.Run(ctx)
		t.Log(res.SummaryText())
		if res.FingerprintsMatch == nil || !*res.FingerprintsMatch || res.Targets[0].TrafficFingerprint == "" {
			t.Fatalf("fingerprints: %+v", res.Targets)
		}
		if c := res.Comparisons[0]; c.Error != "" || c.Report == nil || !c.Report.IdentityMatch || c.Report.Overall.Matched < 200 {
			t.Fatalf("b vs c = %+v", c)
		}
	})
}

// TestMultiTargetDDLReplayIntegration records a workload with DDL on A, then
// replays it in timed mode on B and C at the same time. Each target runs the
// DDL on its own name map and scheduler: every statement runs on both, no
// replayed operation fails, and each ends with only its original collection.
func TestMultiTargetDDLReplayIntegration(t *testing.T) {
	uriA, uriB, uriC := integrationTargets(t)
	t.Cleanup(func() { datagen.ConfigureSeed(0) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dbName := fmt.Sprintf("plgm_it_multi_target_ddl_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, u := range []string{uriA, uriB, uriC} {
			if conn, err := db.Connect(context.Background(), &config.AppConfig{URI: u}, dbName); err == nil {
				_ = conn.Database.Drop(context.Background())
				conn.Disconnect(context.Background())
			}
		}
	})
	collections := []config.CollectionDefinition{{DatabaseName: dbName, Name: "users", Fields: map[string]config.CollectionField{
		"age": {Type: "int", Min: intPtr(18), Max: intPtr(90)}, "name": {Type: "string", Provider: "first_name"},
	}}}
	queries := []config.QueryDefinition{
		{Name: "by_age", Database: dbName, Collection: "users", Operation: "find", Filter: map[string]interface{}{"age": map[string]interface{}{"$gte": "<int>"}}},
		{Name: "touch", Database: dbName, Collection: "users", Operation: "updateOne", Filter: map[string]interface{}{"age": "<int>"}, Update: map[string]interface{}{"$inc": map[string]interface{}{"age": 1}}},
	}
	defs, err := config.ParseDDLBytes([]byte(fmt.Sprintf(`[
		{"label":"age index","database":%[1]q,"collection":"users","operation":"createIndex","keys":{"age":1},"name":"ddl_age","revert":{"after":"200ms"}},
		{"label":"swap","database":%[1]q,"collection":"users","operation":"renameCollection","to":"users_ddl_<seq>","revert":{"after":"200ms"}}
	]`, dbName)))
	if err != nil {
		t.Fatal(err)
	}
	base := config.AppConfig{
		Duration: "3s", StatusRefreshRateSec: 1, Concurrency: 2, RandomSeed: 2026, DropCollections: true,
		DocumentsCount: 200, SeedBatchSize: 50, SeedConcurrency: 1,
		FindPercent: 60, UpdatePercent: 25, InsertPercent: 15,
		FindBatchSize: 5, FindLimit: 5, InsertBatchSize: 5, InsertCacheSize: 50, RecordPoolBootstrapSample: 50, RecordPoolMaxSize: 1000,
		ExistingRecordHitRate: 50, WorkloadRecordOutcomes: true,
	}
	base.WebUI.Enabled = true

	recPath := filepath.Join(t.TempDir(), "ddl.ndjson")
	recCfg := base
	recCfg.URI, recCfg.WorkloadRecordEnabled, recCfg.WorkloadRecordPath = uriA, true, recPath
	recCfg.DDLWorkload = &config.DDLWorkloadConfig{Enabled: true, DDLPath: "test", Interval: "400ms", StartAfter: "300ms", StopBefore: "600ms"}
	config.ApplyDDLDefaults(&recCfg)
	config.NormalizeWorkloadRecordReplay(&recCfg)
	connA, err := db.Connect(ctx, &recCfg, dbName)
	if err != nil {
		t.Fatal(err)
	}
	defer connA.Disconnect(context.Background())
	if err := DefaultPrepare(ctx, &Target{Config: &recCfg, Collections: collections}, connA.Database); err != nil {
		t.Fatalf("prepare A: %v", err)
	}
	recCtx, finish := mongo.WithWorkloadRecordingSession(mongo.WithDDLWorkload(ctx, defs))
	err = mongo.RunWorkload(recCtx, connA.Database, collections, config.CloneQueries(queries), &recCfg, stats.NewCollector())
	finish()
	if err != nil {
		t.Fatalf("record on A: %v", err)
	}
	info, err := workloadrec.Scan(recPath)
	if err != nil || len(info.DDL) < 3 {
		t.Fatalf("recording: %d ddl lines, %v", len(info.DDL), err)
	}

	cfg := base
	cfg.WorkloadReplayEnabled, cfg.WorkloadReplayPath, cfg.WorkloadReplayMode = true, recPath, config.WorkloadReplayModeTimed
	cfg.WorkloadReplayOutcomesPath = filepath.Join(t.TempDir(), "out.ndjson")
	cfg.WorkloadReplayTargets = []config.ReplayTarget{{Label: "b", URI: uriB}, {Label: "c", URI: uriC}}
	cfg.WorkloadReplayTargetsMode = config.WorkloadTargetsConcurrent
	config.NormalizeWorkloadRecordReplay(&cfg)
	p, err := NewPlan(&cfg, dbName, collections, queries)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.DDL) != 2 {
		t.Fatalf("plan DDL = %+v", p.DDL)
	}
	res := p.Run(ctx)
	t.Log(res.SummaryText())
	for i, s := range res.Targets {
		tg := p.Targets[i]
		rep := tg.Collector.WorkloadReplay()
		if s.Status != StatusComplete || rep == nil || rep.DDLStatements != len(info.DDL) || rep.OpsFailed != 0 || rep.OpsReplayed != info.Ops {
			t.Fatalf("target %s = %+v replay %+v (recording %d ops, %d DDL)", s.Label, s, rep, info.Ops, len(info.DDL))
		}
		statements := 0
		for _, e := range tg.Collector.DDLEvents() {
			if e.Kind == stats.DDLKindStatement {
				statements++
			}
			if (!e.OK && !e.Skipped) || e.Operation == "dropStray" {
				t.Errorf("target %s DDL event %+v", s.Label, e)
			}
		}
		if statements != len(info.DDL) {
			t.Fatalf("target %s ran %d statements, recording holds %d", s.Label, statements, len(info.DDL))
		}
		conn, err := db.Connect(ctx, &config.AppConfig{URI: tg.Config.URI}, dbName)
		if err != nil {
			t.Fatal(err)
		}
		names, err := conn.Database.ListCollectionNames(ctx, map[string]any{})
		conn.Disconnect(context.Background())
		if err != nil || len(names) != 1 || names[0] != "users" {
			t.Fatalf("target %s collections after the replay = %v (%v), want only users", s.Label, names, err)
		}
	}
	if c := res.Comparisons[0]; c.Error != "" || c.Report == nil || !c.Report.IdentityMatch {
		t.Fatalf("b vs c = %+v", c)
	}
}

// TestMultiTargetDeterministicDDLIntegration runs deterministic traffic with
// DDL on B and C at the same time: each target runs the same seeded DDL
// schedule on its own name map, the traffic stays identical, and each ends
// with only its original collection.
func TestMultiTargetDeterministicDDLIntegration(t *testing.T) {
	_, uriB, uriC := integrationTargets(t)
	t.Cleanup(func() { datagen.ConfigureSeed(0) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dbName := fmt.Sprintf("plgm_it_multi_target_det_ddl_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, u := range []string{uriB, uriC} {
			if conn, err := db.Connect(context.Background(), &config.AppConfig{URI: u}, dbName); err == nil {
				_ = conn.Database.Drop(context.Background())
				conn.Disconnect(context.Background())
			}
		}
	})
	collections := []config.CollectionDefinition{{DatabaseName: dbName, Name: "users", Fields: map[string]config.CollectionField{
		"age": {Type: "int", Min: intPtr(18), Max: intPtr(90)}, "name": {Type: "string", Provider: "first_name"},
	}}}
	queries := []config.QueryDefinition{
		{Name: "by_age", Database: dbName, Collection: "users", Operation: "find", Filter: map[string]interface{}{"age": map[string]interface{}{"$gte": "<int>"}}},
		{Name: "touch", Database: dbName, Collection: "users", Operation: "updateOne", Filter: map[string]interface{}{"age": "<int>"}, Update: map[string]interface{}{"$inc": map[string]interface{}{"age": 1}}},
	}
	defs, err := config.ParseDDLBytes([]byte(fmt.Sprintf(`[
		{"label":"age index","database":%[1]q,"collection":"users","operation":"createIndex","keys":{"age":1},"name":"ddl_age","revert":{"after":"200ms"}},
		{"label":"swap","database":%[1]q,"collection":"users","operation":"renameCollection","to":"users_ddl_<seq>","revert":{"after":"200ms"}}
	]`, dbName)))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.AppConfig{
		// Deterministic workers repeat their budget until the duration
		// ends; the first budget must finish within it, also on a slow
		// target (a remote mongos), so the budget is small.
		Duration: "20s", StatusRefreshRateSec: 1, Concurrency: 2, RandomSeed: 2026, DropCollections: true,
		DocumentsCount: 200, SeedBatchSize: 50, SeedConcurrency: 1, ThinkTimeMs: 10,
		FindPercent: 60, UpdatePercent: 25, InsertPercent: 15,
		FindBatchSize: 5, FindLimit: 5, InsertBatchSize: 5, InsertCacheSize: 50, RecordPoolBootstrapSample: 50, RecordPoolMaxSize: 1000,
		ExistingRecordHitRate: 50, WorkloadRecordOutcomes: true,
		WorkloadDeterministic: true, OperationsPerWorker: 150,
		DDLWorkload: &config.DDLWorkloadConfig{Enabled: true, DDLPath: "test", Interval: "300ms", StartAfter: "300ms", StopBefore: "1s"},
	}
	cfg.WebUI.Enabled = true
	cfg.WorkloadDeterministicOutcomesPath = filepath.Join(t.TempDir(), "det.ndjson")
	cfg.WorkloadReplayTargets = []config.ReplayTarget{{Label: "b", URI: uriB}, {Label: "c", URI: uriC}}
	cfg.WorkloadReplayTargetsMode = config.WorkloadTargetsConcurrent
	config.ApplyDDLDefaults(&cfg)
	config.NormalizeWorkloadRecordReplay(&cfg)
	if err := config.ValidateDDLWorkload(&cfg); err != nil {
		t.Fatal(err)
	}
	p, err := NewPlan(&cfg, dbName, collections, queries)
	if err != nil {
		t.Fatal(err)
	}
	res := p.Run(mongo.WithDDLWorkload(ctx, defs))
	t.Log(res.SummaryText())
	var ran []int
	for i, s := range res.Targets {
		tg := p.Targets[i]
		if s.Status != StatusComplete {
			t.Fatalf("target %s = %+v", s.Label, s)
		}
		statements := 0
		for _, e := range tg.Collector.DDLEvents() {
			if e.Kind == stats.DDLKindStatement {
				statements++
			}
			if (!e.OK && !e.Skipped) || e.Operation == "dropStray" {
				t.Errorf("target %s DDL event %+v", s.Label, e)
			}
		}
		if statements == 0 {
			t.Fatalf("target %s ran no DDL", s.Label)
		}
		ran = append(ran, statements)
		conn, err := db.Connect(ctx, &config.AppConfig{URI: tg.Config.URI}, dbName)
		if err != nil {
			t.Fatal(err)
		}
		names, err := conn.Database.ListCollectionNames(ctx, map[string]any{})
		conn.Disconnect(context.Background())
		if err != nil || len(names) != 1 || names[0] != "users" {
			t.Fatalf("target %s collections after the run = %v (%v), want only users", s.Label, names, err)
		}
	}
	t.Logf("DDL statements per target: %v", ran)
	if res.FingerprintsMatch == nil || !*res.FingerprintsMatch {
		t.Fatalf("traffic fingerprints differ: %+v", res.Targets)
	}
	if c := res.Comparisons[0]; c.Error != "" || c.Report == nil || !c.Report.IdentityMatch {
		t.Fatalf("b vs c = %+v", c)
	}
}

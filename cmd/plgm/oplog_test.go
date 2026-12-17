package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/oplogimport"
	"go.mongodb.org/mongo-driver/v2/bson"
	mongodrv "go.mongodb.org/mongo-driver/v2/mongo"
)

var oplogFixture = filepath.Join("..", "..", "internal", "oplogimport", "testdata", "oplog.bson")

func runOplogCmd(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runOplog(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestOplogScanCommand(t *testing.T) {
	code, out, errOut := runOplogCmd("scan", oplogFixture)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"NAMESPACE", "shop.orders", "analytics.events", "Schema changes (DDL) are not run", "oplog import --namespaces"} {
		if !strings.Contains(out, want) {
			t.Fatalf("scan output lacks %q:\n%s", want, out)
		}
	}
	code, out, _ = runOplogCmd("scan", "--json", oplogFixture)
	var rep oplogimport.ScanReport
	if code != 0 || json.Unmarshal([]byte(out), &rep) != nil || len(rep.Namespaces) != 4 {
		t.Fatalf("json scan: exit %d %s", code, out)
	}
	if code, _, _ := runOplogCmd("scan"); code != 2 {
		t.Fatalf("scan without files: exit %d", code)
	}
	if code, _, _ := runOplogCmd("bogus"); code != 2 {
		t.Fatalf("unknown command: exit %d", code)
	}
	if code, _, _ := runOplogCmd(); code != 2 {
		t.Fatalf("no command: exit %d", code)
	}
}

func TestOplogImportCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "workload")
	code, out, errOut := runOplogCmd("import", "--namespaces", "shop.orders, shop.customers", "--out", dir, oplogFixture)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"shop.orders", "DOCUMENTS TO SEED", "Mix: insert", "Schema changes (DDL) not run", "No customer values are stored", "--config " + filepath.Join(dir, "settings.yaml")} {
		if !strings.Contains(out, want) {
			t.Fatalf("import output lacks %q:\n%s", want, out)
		}
	}
	for _, f := range []string{"collections.json", "queries.json", "settings.yaml", "report.json"} {
		info, err := os.Stat(filepath.Join(dir, f))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", f, info, err)
		}
	}

	// The settings are a complete run configuration for the generated files.
	cfg, err := config.LoadAppConfig(filepath.Join(dir, "settings.yaml"), false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultWorkload || !cfg.DropCollections || cfg.SkipSeed || cfg.Concurrency != 4 || cfg.Duration != "60s" ||
		cfg.StatusRefreshRateSec != 1 || cfg.OpTimeoutMs != 500 || cfg.ExistingRecordHitRate != 100 {
		t.Fatalf("run settings = %+v", cfg)
	}
	if cfg.InsertPercent+cfg.UpdatePercent+cfg.DeletePercent+cfg.TransactionPercent != 100 || cfg.FindPercent != 0 || cfg.BulkInsertPercent != 0 || !cfg.UseTransactions {
		t.Fatalf("mix = insert %d update %d delete %d txn %d find %d bulk %d", cfg.InsertPercent, cfg.UpdatePercent, cfg.DeletePercent, cfg.TransactionPercent, cfg.FindPercent, cfg.BulkInsertPercent)
	}
	cols, err := config.LoadCollections(cfg.CollectionsPath, cfg.DefaultWorkload)
	if err != nil {
		t.Fatal(err)
	}
	qs, err := config.LoadQueries(cfg.QueriesPath, cfg.DefaultWorkload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.ValidateAndBindQueriesToCollections(qs.Queries, cols.Collections); err != nil {
		t.Fatal(err)
	}
	if len(cols.Collections) != 2 || config.SeedTotal(cols.Collections, cfg.DocumentsCount) == 0 {
		t.Fatalf("collections = %d, seed %d", len(cols.Collections), config.SeedTotal(cols.Collections, cfg.DocumentsCount))
	}

	// Importing again into the same directory replaces the workload.
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.orders", "--out", dir, oplogFixture); code != 0 {
		t.Fatalf("re-import: exit %d %s", code, errOut)
	}
}

func TestOplogImportErrors(t *testing.T) {
	tmp := t.TempDir()
	if code, _, errOut := runOplogCmd("import", "--out", filepath.Join(tmp, "a"), oplogFixture); code != 2 || !strings.Contains(errOut, "--namespaces is required") {
		t.Fatalf("no namespaces: exit %d %s", code, errOut)
	}
	code, _, errOut := runOplogCmd("import", "--namespaces", "shop.missing", "--out", filepath.Join(tmp, "b"), oplogFixture)
	if code != 1 || !strings.Contains(errOut, "namespaces with operations: analytics.events, shop.customers, shop.orders") {
		t.Fatalf("unknown namespace: exit %d %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(tmp, "b")); !os.IsNotExist(err) {
		t.Fatal("a failed import must not create the directory")
	}
	busy := filepath.Join(tmp, "busy")
	os.MkdirAll(busy, 0o755)
	os.WriteFile(filepath.Join(busy, "notes.txt"), []byte("mine"), 0o600)
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.orders", "--out", busy, oplogFixture); code != 1 || !strings.Contains(errOut, "holds other files") {
		t.Fatalf("busy dir: exit %d %s", code, errOut)
	}
	file := filepath.Join(tmp, "file")
	os.WriteFile(file, nil, 0o600)
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.orders", "--out", file, oplogFixture); code != 1 || !strings.Contains(errOut, "is a file") {
		t.Fatalf("file as out: exit %d %s", code, errOut)
	}
	if code, _, _ := runOplogCmd("import", "--namespaces", "shop.orders", "--out", filepath.Join(tmp, "c"), filepath.Join(tmp, "missing.bson")); code != 1 {
		t.Fatalf("missing file: exit %d", code)
	}
}

func TestOplogImportIndexFile(t *testing.T) {
	tmp := t.TempDir()
	idx := filepath.Join(tmp, "indexes.json")
	os.WriteFile(idx, []byte(`{"shop.customers": [{"v": 2, "key": {"_id": 1}, "name": "_id_"}, {"v": 2, "key": {"tier": -1}, "name": "tier_-1"}]}`), 0o600)
	dir := filepath.Join(tmp, "w")
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.customers", "--indexes", idx, "--out", dir, oplogFixture); code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "collections.json"))
	var cols []config.CollectionDefinition
	if err := json.Unmarshal(b, &cols); err != nil || len(cols[0].Indexes) != 1 || cols[0].Indexes[0].Name != "tier_-1" {
		t.Fatalf("indexes: %s %v", b, err)
	}
	os.WriteFile(idx, []byte(`{"shop.customers": {"key": 1}}`), 0o600)
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.customers", "--indexes", idx, "--out", filepath.Join(tmp, "x"), oplogFixture); code != 1 || !strings.Contains(errOut, "array of index specs") {
		t.Fatalf("bad index file: exit %d %s", code, errOut)
	}
}

// fakeLister records what the import asks the source server.
type fakeLister struct {
	calls []string
}

func (f *fakeLister) collections(_ context.Context, db string) ([]string, error) {
	f.calls = append(f.calls, "listCollections "+db)
	return []string{"orders", "system.views", "customers"}, nil
}

func (f *fakeLister) indexes(_ context.Context, db, coll string) ([]bson.Raw, error) {
	f.calls = append(f.calls, "listIndexes "+db+"."+coll)
	if coll == "customers" {
		return nil, mongodrv.CommandError{Code: 26, Name: "NamespaceNotFound"}
	}
	spec, _ := bson.Marshal(bson.D{{Key: "v", Value: 2}, {Key: "key", Value: bson.D{{Key: "status", Value: 1}}}, {Key: "name", Value: "status_from_source"}})
	return []bson.Raw{spec}, nil
}

func (f *fakeLister) close(context.Context) {}

func TestOplogImportSourceIndexes(t *testing.T) {
	fake := &fakeLister{}
	old := newIndexLister
	newIndexLister = func(context.Context, string) (indexLister, error) { return fake, nil }
	defer func() { newIndexLister = old }()

	dir := filepath.Join(t.TempDir(), "w")
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.*", "--source-uri", "mongodb://source", "--out", dir, oplogFixture); code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	want := "listCollections shop | listIndexes shop.customers | listIndexes shop.orders"
	if got := strings.Join(fake.calls, " | "); got != want {
		t.Fatalf("source calls = %s, want %s", got, want)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "report.json"))
	if !strings.Contains(string(b), `"status_from_source"`) || !strings.Contains(string(b), `"source": "source"`) {
		t.Fatalf("report lacks the source index: %s", b)
	}
}

func TestOplogImportWritesDDL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "workload")
	code, out, errOut := runOplogCmd("import", "--namespaces", "shop.*", "--ddl", "--out", dir, oplogFixture)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	ddlPath := filepath.Join(dir, "ddl.json")
	for _, want := range []string{"Schema changes (DDL): 6 written to the DDL file, 4 not written:", "  - drop on shop.tmp2: dropCollection only drops collections", "DDL oplog createIndex shop.orders total_partial_range: partialFilterExpression: not kept.", "are in the DDL file and run during the workload", ddlPath} {
		if !strings.Contains(out, want) {
			t.Fatalf("import output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Schema changes (DDL) not run") {
		t.Fatalf("output still says the DDL is not run:\n%s", out)
	}
	if info, err := os.Stat(ddlPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ddl.json: %v %v", info, err)
	}

	// settings.yaml runs the DDL file during the workload, each statement once.
	cfg, err := config.LoadAppConfig(filepath.Join(dir, "settings.yaml"), false)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.DDLWorkload
	if !cfg.DDLEnabled() || d.DDLPath != ddlPath || d.Schedule != config.DDLScheduleCount || d.Count != 6 || d.Order != config.DDLOrderSequential || !d.CleanupEnabled() || d.RenameMode != config.DDLRenameCoord {
		t.Fatalf("ddl_workload = %+v", d)
	}
	defs, err := config.LoadDDL(d.DDLPath)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := config.LoadCollections(cfg.CollectionsPath, cfg.DefaultWorkload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.ValidateDDLDefinitions(defs, cols.Collections); err != nil || len(defs) != 6 {
		t.Fatalf("ddl.json (%d statements) does not validate: %v", len(defs), err)
	}

	// Importing again without --ddl removes the stale DDL file.
	if code, _, errOut := runOplogCmd("import", "--namespaces", "shop.*", "--out", dir, oplogFixture); code != 0 {
		t.Fatalf("re-import: exit %d %s", code, errOut)
	}
	if _, err := os.Stat(ddlPath); !os.IsNotExist(err) {
		t.Fatalf("ddl.json left from the earlier import: %v", err)
	}
	if cfg, err := config.LoadAppConfig(filepath.Join(dir, "settings.yaml"), false); err != nil || cfg.DDLEnabled() {
		t.Fatalf("settings without --ddl: ddl %v err %v", cfg.DDLWorkload, err)
	}
}

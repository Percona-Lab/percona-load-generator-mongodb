package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/db"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/definitions"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/mongo"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/report"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	driverMongo "go.mongodb.org/mongo-driver/v2/mongo"
)

var oplogFixturePath = filepath.Join("..", "oplogimport", "testdata", "oplog.bson")

func newOplogServer(t *testing.T) *WebServer {
	t.Helper()
	s := newServerWithTempDefinitions(t)
	s.oplogState = &oplogState{storePath: filepath.Join(t.TempDir(), "oplog_workloads.json")}
	return s
}

// oplogRequest builds a multipart request; values may repeat a field.
func oplogRequest(t *testing.T, path string, values [][2]string, files map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, kv := range values {
		w.WriteField(kv[0], kv[1])
	}
	for field, src := range files {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		part, _ := w.CreateFormFile(field, filepath.Base(src))
		part.Write(b)
	}
	w.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func scanFixture(t *testing.T, s *WebServer) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleOplogScan(rec, oplogRequest(t, "/api/oplog/scan", nil, map[string]string{"oplog_file": oplogFixturePath}))
	if rec.Code != http.StatusOK {
		t.Fatalf("scan: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
		Scan  struct {
			Namespaces []struct {
				Namespace string `json:"namespace"`
			} `json:"namespaces"`
		} `json:"scan"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Token == "" || len(out.Scan.Namespaces) != 4 {
		t.Fatalf("scan response %s: %v", rec.Body.String(), err)
	}
	return out.Token
}

func createOplogWorkloadFor(t *testing.T, s *WebServer, token string, namespaces ...string) *httptest.ResponseRecorder {
	t.Helper()
	values := [][2]string{{"token", token}, {"name", "Shop oplog"}}
	for _, ns := range namespaces {
		values = append(values, [2]string{"namespace", ns})
	}
	rec := httptest.NewRecorder()
	s.handleOplogWorkloads(rec, oplogRequest(t, "/api/oplog/workloads", values, nil))
	return rec
}

func TestOplogScanAndCreateWorkload(t *testing.T) {
	s := newOplogServer(t)
	token := scanFixture(t, s)
	up := s.oplog().uploads[token]
	if info, err := os.Stat(up.files[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stored upload: %v %v", info, err)
	}

	rec := createOplogWorkloadFor(t, s, token, "shop.orders", "shop.customers")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct{ Workload OplogWorkload }
	json.Unmarshal(rec.Body.Bytes(), &created)
	wl := created.Workload
	if wl.Name != "Shop oplog" || len(wl.Namespaces) != 2 || wl.Report == nil || wl.Settings.InsertPercent == 0 ||
		len(wl.Queries) == 0 || wl.Queries[0].Operation == "" || wl.Queries[0].Weight == 0 || strings.Contains(wl.Queries[0].Label, "from oplog") {
		t.Fatalf("workload = %+v", wl)
	}
	// The upload is deleted once the definitions exist.
	if _, err := os.Stat(up.dir); !os.IsNotExist(err) {
		t.Fatal("upload kept after create")
	}
	if _, ok := s.oplog().uploads[token]; ok {
		t.Fatal("token kept after create")
	}
	cols, err := s.DefinitionStore.Get(definitions.KindCollection, wl.CollectionDefinitionID)
	if err != nil || !strings.Contains(cols.Content, `"operationMix"`) || !strings.Contains(cols.Description, "No values from the oplog") {
		t.Fatalf("collection definition: %+v %v", cols, err)
	}
	if strings.Contains(strings.ToLower(cols.Content), "canary") {
		t.Fatal("a value from the oplog reached the stored definition")
	}

	// Listed; a second import of the same namespaces reuses the definitions.
	token2 := scanFixture(t, s)
	if rec := createOplogWorkloadFor(t, s, token2, "shop.orders", "shop.customers"); rec.Code != http.StatusOK {
		t.Fatalf("second create: %d %s", rec.Code, rec.Body.String())
	}
	list, err := s.oplogWorkloads()
	if err != nil || len(list) != 2 || list[0].CollectionDefinitionID != wl.CollectionDefinitionID {
		t.Fatalf("list = %+v %v", list, err)
	}
	stored, _ := s.DefinitionStore.List(definitions.KindCollection)
	if len(stored) != 1 {
		t.Fatalf("collection definitions = %d, want the identical one reused", len(stored))
	}

	// Deleting a definition hides the workloads that use it.
	if err := s.DefinitionStore.Delete(definitions.KindQuery, wl.QueryDefinitionID); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.oplogWorkloads(); len(list) != 0 {
		t.Fatalf("workloads with a deleted definition listed: %+v", list)
	}
	get := httptest.NewRecorder()
	s.handleOplogWorkloads(get, httptest.NewRequest(http.MethodGet, "/api/oplog/workloads", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"workloads":[]`) {
		t.Fatalf("GET: %d %s", get.Code, get.Body.String())
	}
}

func TestOplogCreateErrors(t *testing.T) {
	s := newOplogServer(t)
	if rec := createOplogWorkloadFor(t, s, "unknown", "shop.orders"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "scan it again") {
		t.Fatalf("unknown token: %d %s", rec.Code, rec.Body.String())
	}
	token := scanFixture(t, s)
	if rec := createOplogWorkloadFor(t, s, token); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at least one namespace") {
		t.Fatalf("no namespace: %d %s", rec.Code, rec.Body.String())
	}
	if rec := createOplogWorkloadFor(t, s, token, "shop.missing"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "namespaces with operations") {
		t.Fatalf("unknown namespace: %d %s", rec.Code, rec.Body.String())
	}
	// Expired uploads are removed.
	up := s.oplog().uploads[token]
	up.expires = time.Now().Add(-time.Minute)
	if rec := createOplogWorkloadFor(t, s, token, "shop.orders"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expired: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(up.dir); !os.IsNotExist(err) {
		t.Fatal("expired upload kept")
	}
	rec := httptest.NewRecorder()
	s.handleOplogScan(rec, oplogRequest(t, "/api/oplog/scan", nil, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("scan without files: %d", rec.Code)
	}
	// Shutdown cleanup.
	token = scanFixture(t, s)
	dir := s.oplog().uploads[token].dir
	s.removeOplogUploads()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("upload kept after shutdown cleanup")
	}
}

func TestApplyOperationModeOplog(t *testing.T) {
	cfg := &config.AppConfig{DefaultWorkload: true, WorkloadRecordEnabled: true, ExistingRecordHitRate: 90}
	if err := applyOperationMode(cfg, "oplog"); err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultWorkload || cfg.WorkloadRecordEnabled || cfg.WorkloadReplayEnabled || cfg.RawInjector.Enabled || cfg.ExistingRecordHitRate != 100 {
		t.Fatalf("cfg = %+v", cfg)
	}
	if got := dashboardLabel(nil, "oplog", time.Time{}); got != "Oplog workload" {
		t.Fatalf("label = %q", got)
	}
}

func TestHandleStartOplogUsesTheWorkloadDefinitions(t *testing.T) {
	runCalled := make(chan []config.CollectionDefinition, 1)
	withWebUISeams(t, webuiSeams{
		connect: func(ctx context.Context, cfg *config.AppConfig, dbName string) (*db.Connection, error) {
			return &db.Connection{}, nil
		},
		disconnect:        func(c *db.Connection, ctx context.Context) {},
		createCollections: func(context.Context, *driverMongo.Database, *config.CollectionsFile, bool) error { return nil },
		createIndexes:     func(context.Context, *driverMongo.Database, *config.CollectionsFile) error { return nil },
		insertRandomDocs: func(context.Context, *driverMongo.Database, config.CollectionDefinition, int, *config.AppConfig) error {
			return nil
		},
		runWorkload: func(ctx context.Context, database *driverMongo.Database, collections []config.CollectionDefinition, queries []config.QueryDefinition, cfg *config.AppConfig, uiCollector ...*stats.Collector) error {
			runCalled <- collections
			return nil
		},
	})
	s := newOplogServer(t)
	s.AppConfig.Duration = "1s"
	s.AppConfig.Iterations = 1

	// Without a workload the run is refused.
	req, rec := newMultipartRequest(t, map[string]string{"operation_mode": "oplog"}, nil)
	s.handleStart(rec, req)
	assertStartErrorResponse(t, rec, http.StatusBadRequest, "choose an oplog workload")

	token := scanFixture(t, s)
	created := createOplogWorkloadFor(t, s, token, "shop.orders")
	var out struct{ Workload OplogWorkload }
	json.Unmarshal(created.Body.Bytes(), &out)

	// Stale custom definition IDs in the form are ignored.
	req, rec = newMultipartRequest(t, map[string]string{"operation_mode": "oplog", "oplog_workload_id": out.Workload.ID,
		"collection_definition_id": "stale", "query_definition_id": "stale"}, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case cols := <-runCalled:
		if len(cols) != 1 || cols[0].Name != "orders" || cols[0].OperationMix == nil {
			t.Fatalf("collections = %+v", cols)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runWorkload not called")
	}
	s.mu.Lock()
	mode, wl := s.dashboardMode, s.dashboardOplog
	s.mu.Unlock()
	if mode != "oplog" || wl == nil || wl.Name != "Shop oplog" {
		t.Fatalf("dashboard mode %q workload %+v", mode, wl)
	}
}

// TestUIFixturesMatchAPIOplog writes testdata/ui/oplog.json from the real
// scan and create responses (ids and times normalized) for the DOM tests.
func TestUIFixturesMatchAPIOplog(t *testing.T) {
	s := newOplogServer(t)
	rec := httptest.NewRecorder()
	s.handleOplogScan(rec, oplogRequest(t, "/api/oplog/scan", nil, map[string]string{"oplog_file": oplogFixturePath}))
	var scan map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &scan); err != nil {
		t.Fatal(err)
	}
	token := scan["token"].(string)
	created := createOplogWorkloadFor(t, s, token, "shop.orders", "shop.customers")
	if created.Code != http.StatusOK {
		t.Fatalf("create: %s", created.Body.String())
	}
	var out struct{ Workload OplogWorkload }
	json.Unmarshal(created.Body.Bytes(), &out)
	wl := out.Workload
	text := strings.NewReplacer(token, "fixture-token", wl.ID, "fixture-workload-1", wl.CollectionDefinitionID, "fixture-collections",
		wl.QueryDefinitionID, "fixture-queries", wl.CreatedAt, "2026-11-24T00:00:00Z").Replace(
		`{"scan":` + rec.Body.String() + `,"workload":` + strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(created.Body.String()), "}"), `{"workload":`) + `}`)
	var fixture map[string]interface{}
	if err := json.Unmarshal([]byte(text), &fixture); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	checkUIFixture(t, "oplog.json", fixture)
}

func TestDeleteOplogWorkload(t *testing.T) {
	s := newOplogServer(t)
	a := createOplogWorkloadFor(t, s, scanFixture(t, s), "shop.orders")
	b := createOplogWorkloadFor(t, s, scanFixture(t, s), "shop.orders") // same definitions
	c := createOplogWorkloadFor(t, s, scanFixture(t, s), "shop.customers")
	ids := []string{}
	var defs []OplogWorkload
	for _, rec := range []*httptest.ResponseRecorder{a, b, c} {
		var out struct{ Workload OplogWorkload }
		json.Unmarshal(rec.Body.Bytes(), &out)
		ids = append(ids, out.Workload.ID)
		defs = append(defs, out.Workload)
	}
	del := func(id string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleOplogWorkloads(rec, httptest.NewRequest(http.MethodDelete, "/api/oplog/workloads?id="+id, nil))
		return rec
	}
	// a and b share definitions: deleting a keeps them for b.
	if rec := del(ids[0]); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.DefinitionStore.Get(definitions.KindCollection, defs[1].CollectionDefinitionID); err != nil {
		t.Fatal("shared definition deleted")
	}
	// c's definitions are its own.
	del(ids[2])
	if _, err := s.DefinitionStore.Get(definitions.KindCollection, defs[2].CollectionDefinitionID); err == nil {
		t.Fatal("definitions of a deleted workload kept")
	}
	if list, _ := s.oplogWorkloads(); len(list) != 1 || list[0].ID != ids[1] {
		t.Fatalf("list after deletes = %+v", list)
	}
	if rec := del("missing"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing: %d", rec.Code)
	}
	if rec := del(""); rec.Code != http.StatusBadRequest {
		t.Fatalf("no id: %d", rec.Code)
	}
}

func TestOplogRunSummaryInReports(t *testing.T) {
	s := newOplogServer(t)
	var out struct{ Workload OplogWorkload }
	json.Unmarshal(createOplogWorkloadFor(t, s, scanFixture(t, s), "shop.orders", "shop.customers").Body.Bytes(), &out)
	sum := newOplogRunSummary(&out.Workload)
	if sum.Name != "Shop oplog" || sum.IndexesApplied != 4 || sum.QueryShapes == 0 || sum.DDLNotUsed["commitIndexBuild"] != 3 || !strings.Contains(sum.Mix, "transactions") {
		t.Fatalf("summary = %+v", sum)
	}
	// A stored run keeps it in its config (JSON round trip) and its report shows it.
	b, _ := json.Marshal(map[string]any{"mode": "oplog", "oplog_workload": sum})
	var cfg map[string]any
	json.Unmarshal(b, &cfg)
	stored, ok := storedOplogRunSummary(cfg)
	if !ok || stored.Name != sum.Name || len(stored.Seeded) != 2 {
		t.Fatalf("stored = %+v %v", stored, ok)
	}
	data := reportFromDashboard(&RunDashboard{Config: cfg})
	html, err := report.RenderBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<h2>Oplog Workload</h2>", "Shop oplog", "shop.orders 51", "Schema changes (DDL) not run", "commitIndexBuild 3", "No customer values are stored", "not its exact order"} {
		if !strings.Contains(string(html), want) {
			t.Fatalf("report lacks %q", want)
		}
	}
	if _, ok := storedOplogRunSummary(map[string]any{"mode": "custom"}); ok {
		t.Fatal("summary for a run without an oplog workload")
	}
	plain, _ := report.RenderBytes(reportFromDashboard(&RunDashboard{Config: map[string]any{"mode": "custom"}}))
	if strings.Contains(string(plain), "Oplog Workload") {
		t.Fatal("oplog section in another run's report")
	}
}

func TestStatsCarryTheOplogRunSummary(t *testing.T) {
	s := newOplogServer(t)
	var out struct{ Workload OplogWorkload }
	json.Unmarshal(createOplogWorkloadFor(t, s, scanFixture(t, s), "shop.orders").Body.Bytes(), &out)
	get := func() map[string]interface{} {
		rec := httptest.NewRecorder()
		s.handleStats(rec, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
		var payload map[string]interface{}
		json.Unmarshal(rec.Body.Bytes(), &payload)
		return payload
	}
	s.CurrentStats = stats.NewCollector()
	s.AppConfig = &config.AppConfig{Duration: "5s"}
	if _, ok := get()["oplogWorkload"]; ok {
		t.Fatal("oplog summary without an oplog run")
	}
	s.mu.Lock()
	s.dashboardOplog = &out.Workload
	s.mu.Unlock()
	sum, ok := get()["oplogWorkload"].(map[string]interface{})
	if !ok || sum["name"] != "Shop oplog" || sum["mix"] == "" {
		t.Fatalf("stats oplogWorkload = %v", get()["oplogWorkload"])
	}
}

// TestOplogWorkloadWithDDLRunsItsSchemaChanges creates an oplog workload with
// "Run the oplog's schema changes": its DDL definition goes to the library,
// an oplog run with the DDL card uses it, and deleting the workload removes
// it.
func TestOplogWorkloadWithDDLRunsItsSchemaChanges(t *testing.T) {
	calls := withDDLStartSeams(t)
	s := newOplogServer(t)
	s.AppConfig.Duration = "1m"
	s.AppConfig.Iterations = 1
	token := scanFixture(t, s)
	rec := httptest.NewRecorder()
	s.handleOplogWorkloads(rec, oplogRequest(t, "/api/oplog/workloads", [][2]string{{"token", token}, {"name", "Shop"}, {"namespace", "shop.*"}, {"ddl", "true"}}, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var out struct{ Workload OplogWorkload }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	wl := out.Workload
	if wl.DDLDefinitionID == "" || wl.DDLStatements != 6 || wl.Report.DDL == nil || wl.Report.DDL.Written != 6 {
		t.Fatalf("workload %+v report ddl %+v", wl, wl.Report.DDL)
	}
	def, err := s.DefinitionStore.Get(definitions.KindDDL, wl.DDLDefinitionID)
	if err != nil || def.Name != "Shop (DDL)" || strings.Contains(def.Content, "canary_pending") {
		t.Fatalf("DDL definition %+v %v", def, err)
	}

	req, rec := newMultipartRequest(t, map[string]string{"operation_mode": "oplog", "oplog_workload_id": wl.ID,
		"ddl_enabled": "true", "ddl_definition_id": wl.DDLDefinitionID, "ddl_schedule": "count", "ddl_count": "6", "ddl_start_after": "10s", "ddl_stop_before": "10s"}, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	if defs := <-calls.leftovers; len(defs) != 6 {
		t.Fatalf("leftover check got %d statements", len(defs))
	}
	ctx := <-calls.run
	if defs := mongo.DDLDefinitionsFrom(ctx); len(defs) != 6 || defs[0].Operation != config.DDLCreateIndex {
		t.Fatalf("run DDL = %+v", defs)
	}
	s.runWG.Wait()

	// Any DDL file of the library also runs with an oplog workload.
	other, err := s.DefinitionStore.Create(definitions.KindDDL, definitions.Input{Name: "own", Content: `[{"database":"shop","collection":"orders","operation":"createIndex","keys":{"status":1},"name":"own_status"}]`})
	if err != nil {
		t.Fatal(err)
	}
	req, rec = newMultipartRequest(t, map[string]string{"operation_mode": "oplog", "oplog_workload_id": wl.ID, "ddl_enabled": "true", "ddl_definition_id": other.ID, "ddl_interval": "20s", "ddl_start_after": "10s", "ddl_stop_before": "10s"}, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start with own DDL: %d %s", rec.Code, rec.Body.String())
	}
	<-calls.leftovers
	if defs := mongo.DDLDefinitionsFrom(<-calls.run); len(defs) != 1 || defs[0].Name != "own_status" {
		t.Fatalf("run DDL = %+v", defs)
	}
	s.runWG.Wait()

	if err := s.deleteOplogWorkload(wl.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DefinitionStore.Get(definitions.KindDDL, wl.DDLDefinitionID); err == nil {
		t.Fatal("the workload's DDL definition must go with it")
	}
	if _, err := s.DefinitionStore.Get(definitions.KindDDL, other.ID); err != nil {
		t.Fatal("a DDL definition the user added must stay")
	}
}

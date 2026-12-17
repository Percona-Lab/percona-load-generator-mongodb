package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	driverMongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/db"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/definitions"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/mongo"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/report"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
)

const testDDLContent = `[
	{"label":"gate index","database":"stored_db","collection":"orders","operation":"createIndex","keys":{"gate":1},"revert":{"after":"1m"}},
	{"label":"swap","database":"stored_db","collection":"orders","operation":"renameCollection","to":"orders_<seq>","revert":{"after":"30s"}}
]`

func formRequest(fields map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/start", nil)
	r.Form = map[string][]string{}
	for k, v := range fields {
		r.Form.Set(k, v)
	}
	return r
}

func TestApplyDDLForm(t *testing.T) {
	on := true
	base := &config.DDLWorkloadConfig{Enabled: true, DDLPath: "x.json", Interval: "5m", Cleanup: &on}
	cfg := &config.AppConfig{DDLWorkload: base}
	applyDDLForm(cfg, formRequest(map[string]string{}))
	if cfg.DDLWorkload != nil {
		t.Fatal("without ddl_enabled the run has no DDL, also when config.yaml turns it on")
	}

	cfg = &config.AppConfig{DDLWorkload: base}
	applyDDLForm(cfg, formRequest(map[string]string{
		"ddl_enabled": "true", "ddl_schedule": "count", "ddl_count": "4", "ddl_rename_mode": "live",
		"ddl_cleanup": "false", "ddl_recover_renames": "true", "ddl_max_concurrent": "2", "ddl_start_after": "10s",
	}))
	d := cfg.DDLWorkload
	if d == nil || d == base || !d.Enabled || d.Schedule != "count" || d.Count != 4 || d.RenameMode != "live" || d.CleanupEnabled() || !d.RecoverRenames || d.MaxConcurrent != 2 || d.StartAfter != "10s" || d.Interval != "5m" {
		t.Fatalf("form not applied: %+v", d)
	}
	if base.Interval != "5m" || !base.CleanupEnabled() || base.Schedule != "" {
		t.Fatalf("the server's config was changed: %+v", base)
	}
	if d.StopBefore != "30s" || d.Timeout != "30m" || d.Order != "sequential" {
		t.Fatalf("defaults not filled: %+v", d)
	}
	// Absent checkboxes keep the configured value (API clients without them).
	cfg = &config.AppConfig{}
	applyDDLForm(cfg, formRequest(map[string]string{"ddl_enabled": "on"}))
	if !cfg.DDLWorkload.CleanupEnabled() {
		t.Fatal("cleanup must default to on")
	}
}

func TestDDLDefinitionLibrary(t *testing.T) {
	s := newServerWithTempDefinitions(t)
	list := func() []definitions.Definition {
		rec := httptest.NewRecorder()
		s.handleDDLDefinitions(rec, httptest.NewRequest(http.MethodGet, "/api/ddl-definitions", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Definitions []definitions.Definition `json:"definitions"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Definitions
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("no built-in DDL definition expected, got %+v", got)
	}

	req, rec := newDefinitionUploadRequest(t, "/api/ddl-definitions/upload", "file", "schema.json", testDDLContent)
	s.handleDDLDefinitionItem(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var created definitions.Definition
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.Type != definitions.KindDDL || created.Name != "schema" || !strings.Contains(created.Content, `"renameCollection"`) {
		t.Fatalf("created = %+v", created)
	}
	if got := list(); len(got) != 1 || got[0].ID != created.ID {
		t.Fatalf("list after upload = %+v", got)
	}
	rec = httptest.NewRecorder()
	s.handleDDLDefinitionItem(rec, httptest.NewRequest(http.MethodGet, "/api/ddl-definitions/"+created.ID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gate index") {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	// The kinds stay apart.
	rec = httptest.NewRecorder()
	s.handleQueryDefinitionItem(rec, httptest.NewRequest(http.MethodGet, "/api/query-definitions/"+created.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("a DDL definition was served as a query definition: %d", rec.Code)
	}

	for name, body := range map[string]string{
		"refused op":   `[{"database":"a","collection":"b","operation":"dropDatabase"}]`,
		"unknown key":  `[{"database":"a","collection":"b","operation":"createIndex","key":{"a":1}}]`,
		"drop foreign": `[{"database":"a","collection":"b","operation":"dropCollection"}]`,
	} {
		req, rec := newDefinitionUploadRequest(t, "/api/ddl-definitions/upload", "file", "bad.json", body)
		s.handleDDLDefinitionItem(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: upload accepted (%d %s)", name, rec.Code, rec.Body.String())
		}
	}
}

type ddlStartCalls struct {
	leftovers chan []config.DDLDefinition
	order     chan string
	run       chan context.Context
}

func withDDLStartSeams(t *testing.T) *ddlStartCalls {
	t.Helper()
	c := &ddlStartCalls{leftovers: make(chan []config.DDLDefinition, 1), order: make(chan string, 4), run: make(chan context.Context, 1)}
	orig := checkDDLLeftoversFn
	t.Cleanup(func() { checkDDLLeftoversFn = orig })
	checkDDLLeftoversFn = func(ctx context.Context, database *driverMongo.Database, defs []config.DDLDefinition, recover bool) error {
		c.order <- "leftovers"
		c.leftovers <- defs
		return nil
	}
	withWebUISeams(t, webuiSeams{
		connect: func(ctx context.Context, cfg *config.AppConfig, dbName string) (*db.Connection, error) {
			return &db.Connection{}, nil
		},
		disconnect: func(c *db.Connection, ctx context.Context) {},
		createCollections: func(ctx context.Context, database *driverMongo.Database, cfg *config.CollectionsFile, drop bool) error {
			c.order <- "create"
			return nil
		},
		createIndexes: func(ctx context.Context, database *driverMongo.Database, cfg *config.CollectionsFile) error {
			return nil
		},
		insertRandomDocs: func(context.Context, *driverMongo.Database, config.CollectionDefinition, int, *config.AppConfig) error {
			return nil
		},
		runWorkload: func(ctx context.Context, database *driverMongo.Database, collections []config.CollectionDefinition, queries []config.QueryDefinition, cfg *config.AppConfig, uiCollector ...*stats.Collector) error {
			c.run <- ctx
			return nil
		},
	})
	return c
}

func ddlTestServer(t *testing.T) (*WebServer, map[string]string) {
	t.Helper()
	s := newServerWithTempDefinitions(t)
	s.AppConfig.Duration = "5m"
	s.AppConfig.Iterations = 1
	collDef, err := s.DefinitionStore.Create(definitions.KindCollection, definitions.Input{Name: "cols", Content: `{"collections":[{"database":"stored_db","collection":"orders","fields":{}}]}`})
	if err != nil {
		t.Fatal(err)
	}
	queryDef, err := s.DefinitionStore.Create(definitions.KindQuery, definitions.Input{Name: "qs", Content: `{"queries":[{"name":"f","collection":"orders","operation":"find","filter":{}}]}`})
	if err != nil {
		t.Fatal(err)
	}
	return s, map[string]string{"operation_mode": "custom", "collection_definition_id": collDef.ID, "query_definition_id": queryDef.ID}
}

func TestHandleStartRunsDDLFromTheLibrary(t *testing.T) {
	calls := withDDLStartSeams(t)
	s, fields := ddlTestServer(t)
	ddlDef, err := s.DefinitionStore.Create(definitions.KindDDL, definitions.Input{Name: "schema", Content: testDDLContent})
	if err != nil {
		t.Fatal(err)
	}
	fields["ddl_enabled"] = "true"
	fields["ddl_definition_id"] = ddlDef.ID
	fields["ddl_interval"] = "20s"
	req, rec := newMultipartRequest(t, fields, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case ctx := <-calls.run:
		defs := mongo.DDLDefinitionsFrom(ctx)
		if len(defs) != 2 || defs[1].Operation != config.DDLRenameCollection || defs[0].SourceFile != "schema" {
			t.Fatalf("DDL handed to the run: %+v", defs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run not started")
	}
	if first := <-calls.order; first != "leftovers" {
		t.Fatalf("leftover check must run before setup, got %q first", first)
	}
	if defs := <-calls.leftovers; len(defs) != 2 {
		t.Fatalf("leftover check got %d statements", len(defs))
	}
	s.runWG.Wait()
	s.mu.Lock()
	cfg, name := s.AppConfig, s.dashboardDDL
	events := s.LifecycleEvents
	s.mu.Unlock()
	if !cfg.DDLEnabled() || cfg.DDLWorkload.Interval != "20s" || name != "schema" {
		t.Fatalf("run config %+v, definition %q", cfg.DDLWorkload, name)
	}
	var noted bool
	for _, e := range events {
		noted = noted || strings.Contains(e.Message, `2 statement(s) from "schema"`)
	}
	if !noted {
		t.Fatalf("no lifecycle event for the DDL: %+v", events)
	}
	stored := redactRunConfig(cfg, "custom")
	if got, _ := stored["ddl_workload"].(string); !strings.Contains(got, "every 20s") || !strings.Contains(got, "coordinated renames") {
		t.Fatalf("stored config ddl_workload = %q", got)
	}
}

func TestHandleStartDDLErrors(t *testing.T) {
	withDDLStartSeams(t)
	cases := map[string]struct {
		fields  map[string]string
		content string
		want    string
	}{
		"no definition":    {map[string]string{"ddl_enabled": "true"}, "", "choose a DDL definition"},
		"bad window":       {map[string]string{"ddl_enabled": "true", "ddl_start_after": "4m", "ddl_stop_before": "2m"}, testDDLContent, "shorter than the duration"},
		"rename elsewhere": {map[string]string{"ddl_enabled": "true"}, `[{"database":"stored_db","collection":"other","operation":"renameCollection","to":"x"}]`, "only applies to workload collections"},
		"bad rename mode":  {map[string]string{"ddl_enabled": "true", "ddl_rename_mode": "fast"}, testDDLContent, "rename_mode"},
	}
	for name, tc := range cases {
		s, fields := ddlTestServer(t)
		for k, v := range tc.fields {
			fields[k] = v
		}
		if tc.content != "" {
			def, err := s.DefinitionStore.Create(definitions.KindDDL, definitions.Input{Name: "d", Content: tc.content})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			fields["ddl_definition_id"] = def.ID
		}
		req, rec := newMultipartRequest(t, fields, nil)
		s.handleStart(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want 400 mentioning %q", name, rec.Code, rec.Body.String(), tc.want)
		}
		s.runWG.Wait()
	}
}

func TestHandleStartWithoutDDLHandsNoStatements(t *testing.T) {
	calls := withDDLStartSeams(t)
	s, fields := ddlTestServer(t)
	s.AppConfig.DDLWorkload = &config.DDLWorkloadConfig{Enabled: true}
	req, rec := newMultipartRequest(t, fields, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	ctx := <-calls.run
	if defs := mongo.DDLDefinitionsFrom(ctx); defs != nil {
		t.Fatalf("a run without ddl_enabled got DDL: %+v", defs)
	}
	s.runWG.Wait()
	if s.AppConfig.DDLEnabled() {
		t.Fatal("the run config kept config.yaml's DDL")
	}
	if _, ok := redactRunConfig(s.AppConfig, "custom")["ddl_workload"]; ok {
		t.Fatal("a run without DDL stores ddl_workload")
	}
}

func TestNewDDLRunSummary(t *testing.T) {
	cfg := &config.AppConfig{Duration: "5m", DDLWorkload: &config.DDLWorkloadConfig{Enabled: true}}
	config.ApplyDDLDefaults(cfg)
	events := []stats.DDLEvent{
		{Kind: stats.DDLKindStatement, Operation: "createIndex", OK: true},
		{Kind: stats.DDLKindStatement, Operation: "createIndex", Error: "boom"},
		{Kind: stats.DDLKindStatement, Operation: "renameCollection", OK: true},
		{Kind: stats.DDLKindRevert, Operation: "renameCollection", OK: true},
		{Kind: stats.DDLKindStatement, Operation: "dropCollection", Skipped: true},
		{Kind: stats.DDLKindCleanup, Operation: "dropStray", OK: true, Documents: 12},
		{Kind: stats.DDLKindCleanup, Operation: "dropIndex", Error: "x"},
	}
	got := ddlRunSummaryFrom(cfg, "schema", events, nil, 0)
	want := DDLRunSummary{Definition: "schema", Settings: ddlSettingsLabel(cfg.DDLWorkload), Statements: 3, Errors: 1, Skipped: 1, Renames: 1, Strays: 1, StrayDocuments: 12, CleanupErrors: 1, Rows: stats.DDLStatementRows(events)}
	if got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("summary = %+v\nwant      %+v", got, want)
	}
	if ddlRunSummaryFrom(&config.AppConfig{}, "", events, nil, 0) != nil || newDDLRunSummary(&config.AppConfig{}, "", stats.NewCollector()) != nil {
		t.Fatal("no DDL, no summary")
	}
}

func TestDDLReportSectionLiveAndStored(t *testing.T) {
	cfg := &config.AppConfig{Duration: "5m", DDLWorkload: &config.DDLWorkloadConfig{Enabled: true}}
	config.ApplyDDLDefaults(cfg)
	events := []stats.DDLEvent{
		{Kind: stats.DDLKindStatement, Label: "gate index", Operation: "createIndex", OK: true, Duration: 3 * time.Second},
		{Kind: stats.DDLKindStatement, Label: "swap", Operation: "renameCollection", OK: true, Duration: 20 * time.Millisecond, Pause: 25 * time.Millisecond},
		{Kind: stats.DDLKindStatement, Label: "swap", Operation: "renameCollection", Error: "boom"},
	}
	cmp := &stats.DDLLatencyComparison{BusySec: 6, Rows: []stats.DDLLatencyRow{
		{Op: "total", During: stats.DDLLatencyStats{Ops: 50, P95Ms: 9, P99Ms: 30}, Outside: stats.DDLLatencyStats{Ops: 950, P95Ms: 4, P99Ms: 10}},
	}}
	sum := ddlRunSummaryFrom(cfg, "schema", events, cmp, 60)
	if sum.SharePct != 10 || sum.BusySec != 6 || len(sum.Latency) != 1 || len(sum.Rows) != 2 {
		t.Fatalf("summary = %+v", sum)
	}

	// A stored run keeps the summary as JSON and rebuilds the report from it.
	raw, err := json.Marshal(RunDashboard{RunSummary: RunSummary{ID: "r1", DDL: sum}})
	if err != nil {
		t.Fatal(err)
	}
	var stored RunDashboard
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]report.ReportData{
		"live":   {Title: "x", DDL: sum.reportSection()},
		"stored": reportFromDashboard(&stored),
	} {
		html, err := report.RenderBytes(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		page := string(html)
		for _, want := range []string{`id="ddl-workload"`, "Schema Changes (DDL)", "schema", "6.0s (10% of the workload time)", "3 run, 1 failed", "gate index", "3s", "25ms", "First error: boom", `id="ddl-latency"`, "&#43;200%" /* html/template escapes + */, "30.00", "10.00"} {
			if !strings.Contains(page, want) {
				t.Errorf("%s report lacks %q", name, want)
			}
		}
	}
	html, err := report.RenderBytes(reportFromDashboard(&RunDashboard{RunSummary: RunSummary{ID: "r2"}}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(html), "ddl-workload") {
		t.Fatal("a run without DDL has no DDL section")
	}
}

func TestDashboardStatsCarryDDL(t *testing.T) {
	s := newServerWithTempDefinitions(t)
	c := stats.NewCollector()
	if _, ok := dashboardStats(s, c, nil, nil, 0)["ddl"]; ok {
		t.Fatal("ddl in the stats of a run without DDL")
	}
	s.AppConfig.Duration = "5m"
	s.AppConfig.DDLWorkload = &config.DDLWorkloadConfig{Enabled: true}
	config.ApplyDDLDefaults(s.AppConfig)
	s.dashboardDDL = "schema"
	c.EnableDDLLatency()
	c.Track("find", time.Millisecond)
	c.RecordDDL(stats.DDLEvent{Kind: stats.DDLKindStatement, Label: "idx", Operation: "createIndex", OK: true})
	sum, ok := dashboardStats(s, c, nil, nil, 0)["ddl"].(*DDLRunSummary)
	if !ok || sum.Definition != "schema" || sum.Statements != 1 || len(sum.Latency) != 2 || sum.Latency[0].Outside.Ops != 1 {
		t.Fatalf("ddl stats = %+v", sum)
	}
}

// writeDDLRecording writes a recording whose header holds DDL: one
// statement renaming stored_db.orders, started once.
func writeDDLRecording(t *testing.T, dir string) string {
	t.Helper()
	h, _ := json.Marshal(workloadrec.Header{Type: workloadrec.LineHeader, Format: workloadrec.FormatVersionDDL, PLGMVersion: "test", CreatedAt: "2026-12-17T10:00:00Z", Workers: 1,
		DDL: &workloadrec.DDLRecording{Definitions: json.RawMessage(`{"ddl":[{"database":"stored_db","collection":"orders","operation":"renameCollection","to":"orders_x"}]}`), RenameMode: "coordinated", MaxConcurrent: 1, Timeout: "30m", OnError: "continue", AtEnd: "wait", Cleanup: true}})
	content := string(h) + "\n" +
		`{"type":"op","seq":1,"worker":1,"worker_seq":1}` + "\n" +
		`{"type":"ddl","offset_us":10,"index":0,"op":"renameCollection","ns":"stored_db.orders"}` + "\n" +
		`{"type":"trailer","status":"complete","ops":1,"bytes":100,"ddl_statements":1}` + "\n"
	p := filepath.Join(dir, "with_ddl.ndjson")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRecordingListMarksDDL(t *testing.T) {
	dir := t.TempDir()
	p := writeDDLRecording(t, dir)
	plain := writeTestRecording(t, dir, "plain.ndjson")
	for path, want := range map[string]bool{p: true, plain: false} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		e, ok := describeRecording(path, filepath.Base(path), recordingSourceDirectory, fi)
		if !ok || e.Problem != "" || e.DDL != want {
			t.Fatalf("%s: entry %+v", path, e)
		}
		if want && (e.DDLStatements == nil || *e.DDLStatements != 1) {
			t.Fatalf("ddl statements = %v", e.DDLStatements)
		}
		if !want && e.DDLStatements != nil {
			t.Fatal("ddl_statements on a recording without DDL")
		}
	}
}

func TestHandleStartRefusesPerWorkerReplayOfDDLRecording(t *testing.T) {
	calls := withDDLStartSeams(t)
	s, fields := ddlTestServer(t)
	path := writeDDLRecording(t, t.TempDir())
	fields["operation_mode"] = "replay"
	fields["workload_replay_enabled"] = "true"
	fields["workload_replay_path"] = path
	fields["workload_replay_mode"] = "per_worker"
	req, rec := newMultipartRequest(t, fields, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "replay only with workload_replay_mode: timed") {
		t.Fatalf("per_worker: %d %s", rec.Code, rec.Body.String())
	}
	s.runWG.Wait()

	// Timed passes and checks the recording's renames for leftovers first.
	fields["workload_replay_mode"] = "timed"
	req, rec = newMultipartRequest(t, fields, nil)
	s.handleStart(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("timed: %d %s", rec.Code, rec.Body.String())
	}
	if first := <-calls.order; first != "leftovers" {
		t.Fatalf("leftover check must run before setup, got %q first", first)
	}
	if defs := <-calls.leftovers; len(defs) != 1 || defs[0].Operation != config.DDLRenameCollection {
		t.Fatalf("leftover check got %+v", defs)
	}
	ctx := <-calls.run
	if mongo.DDLDefinitionsFrom(ctx) != nil {
		t.Fatal("a replay takes its DDL from the recording, not from the run context")
	}
	s.runWG.Wait()
}

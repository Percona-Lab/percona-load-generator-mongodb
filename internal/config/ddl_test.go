package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ddlTestCollections() []CollectionDefinition {
	return []CollectionDefinition{
		{
			DatabaseName: "airline",
			Name:         "flights",
			Indexes:      []IndexDefinition{{Keys: IndexKeys{{Field: "status", Value: int32(1)}}}, {Keys: IndexKeys{{Field: "origin", Value: int32(1)}}, Name: "by_origin"}},
			ShardConfig:  &ShardConfig{Key: IndexKeys{{Field: "flight_id", Value: int32(1)}}},
			Sequence:     &SequenceConfig{Field: "seq"},
		},
		{DatabaseName: "airline", Name: "crew"},
	}
}

func parseDDL(t *testing.T, s string) []DDLDefinition {
	t.Helper()
	defs, err := ParseDDLBytes([]byte(s))
	if err != nil {
		t.Fatalf("ParseDDLBytes: %v", err)
	}
	return defs
}

func TestLoadAppConfigWithoutDDLSectionLeavesItNil(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte("duration: 10s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAppConfig(path, false)
	if err != nil {
		t.Fatalf("LoadAppConfig: %v", err)
	}
	if cfg.DDLWorkload != nil || cfg.DDLEnabled() {
		t.Fatalf("DDLWorkload = %+v, want nil", cfg.DDLWorkload)
	}
	b, _ := json.Marshal(cfg)
	if strings.Contains(string(b), "DDLWorkload") {
		t.Fatalf("/api/config output gained DDLWorkload without the section: %s", b)
	}
}

func TestLoadAppConfigDDLDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte("duration: 5m\nddl_workload:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAppConfig(path, false)
	if err != nil {
		t.Fatalf("LoadAppConfig: %v", err)
	}
	d := cfg.DDLWorkload
	want := DDLWorkloadConfig{Enabled: true, DDLPath: DefaultDDLPath, Schedule: "interval", Interval: "60s", Jitter: "0s", StartAfter: "30s", StopBefore: "30s", Order: "sequential", MaxConcurrent: 1, Timeout: "30m", OnError: "continue", AtEnd: "wait", RenameMode: "coordinated"}
	got := *d
	got.Cleanup = nil
	if got != want {
		t.Fatalf("defaults = %+v\nwant %+v", got, want)
	}
	if !d.CleanupEnabled() {
		t.Fatal("cleanup must default to true")
	}
}

func TestDDLEnvOverrides(t *testing.T) {
	t.Setenv("PLGM_DDL_ENABLED", "true")
	t.Setenv("PLGM_DDL_PATH", "/tmp/ddl.json")
	t.Setenv("PLGM_DDL_SCHEDULE", "count")
	t.Setenv("PLGM_DDL_COUNT", "4")
	t.Setenv("PLGM_DDL_ORDER", "random")
	t.Setenv("PLGM_DDL_MAX_CONCURRENT", "2")
	t.Setenv("PLGM_DDL_CLEANUP", "false")
	t.Setenv("PLGM_DDL_RECOVER_RENAMES", "true")
	t.Setenv("PLGM_DDL_ON_ERROR", "stop")
	t.Setenv("PLGM_DURATION", "10m")
	cfg, err := LoadAppConfig(filepath.Join(t.TempDir(), "missing.yaml"), false)
	if err != nil {
		t.Fatalf("LoadAppConfig: %v", err)
	}
	d := cfg.DDLWorkload
	if d == nil || !d.Enabled || d.DDLPath != "/tmp/ddl.json" || d.Schedule != "count" || d.Count != 4 || d.Order != "random" || d.MaxConcurrent != 2 || d.CleanupEnabled() || !d.RecoverRenames || d.OnError != "stop" {
		t.Fatalf("env overrides not applied: %+v", d)
	}
}

func TestValidateDDLWorkload(t *testing.T) {
	base := func() *AppConfig {
		cfg := &AppConfig{Duration: "5m", DDLWorkload: &DDLWorkloadConfig{Enabled: true}}
		ApplyDDLDefaults(cfg)
		return cfg
	}
	if err := ValidateDDLWorkload(base()); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	off := &AppConfig{DDLWorkload: &DDLWorkloadConfig{Enabled: false, Schedule: "bogus"}}
	if err := ValidateDDLWorkload(off); err != nil {
		t.Fatalf("a disabled section is not validated: %v", err)
	}
	cases := map[string]struct {
		mut  func(c *AppConfig)
		want string
	}{
		"schedule":       {func(c *AppConfig) { c.DDLWorkload.Schedule = "cron" }, "schedule"},
		"count zero":     {func(c *AppConfig) { c.DDLWorkload.Schedule = "count" }, "count must be greater than 0"},
		"interval zero":  {func(c *AppConfig) { c.DDLWorkload.Interval = "0s" }, "interval must be greater than 0"},
		"bad duration":   {func(c *AppConfig) { c.DDLWorkload.Jitter = "soon" }, "jitter"},
		"window":         {func(c *AppConfig) { c.DDLWorkload.StartAfter = "3m"; c.DDLWorkload.StopBefore = "2m" }, "shorter than the duration"},
		"no duration":    {func(c *AppConfig) { c.Duration = "" }, "duration greater than 0"},
		"order":          {func(c *AppConfig) { c.DDLWorkload.Order = "lifo" }, "order"},
		"max concurrent": {func(c *AppConfig) { c.DDLWorkload.MaxConcurrent = -1 }, "max_concurrent"},
		"on_error":       {func(c *AppConfig) { c.DDLWorkload.OnError = "retry" }, "on_error"},
		"at_end":         {func(c *AppConfig) { c.DDLWorkload.AtEnd = "kill" }, "at_end"},
		"rename mode":    {func(c *AppConfig) { c.DDLWorkload.RenameMode = "fast" }, "rename_mode"},
		"replay":         {func(c *AppConfig) { c.WorkloadReplayEnabled = true }, "replay"},
	}
	for name, tc := range cases {
		cfg := base()
		tc.mut(cfg)
		err := ValidateDDLWorkload(cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
	// Deterministic traffic, also on several servers, runs the DDL on the
	// same seeded schedule on each.
	det := base()
	det.WorkloadDeterministic = true
	det.WorkloadReplayTargets = []ReplayTarget{{Label: "a", URI: "mongodb://a"}, {Label: "b", URI: "mongodb://b"}}
	if err := ValidateDDLWorkload(det); err != nil {
		t.Fatalf("deterministic with DDL refused: %v", err)
	}
	// A recording holds the DDL, so recording with DDL is allowed.
	cfg := base()
	cfg.WorkloadRecordEnabled = true
	if err := ValidateDDLWorkload(cfg); err != nil {
		t.Fatalf("recording with DDL refused: %v", err)
	}
}

func TestValidateDDLDefinitionsRefusesDestructiveStatements(t *testing.T) {
	cases := map[string]struct {
		ddl  string
		want string
	}{
		"drop workload collection": {`[{"database":"airline","collection":"flights","operation":"dropCollection"}]`, "would break the workload"},
		"drop other collection":    {`[{"database":"airline","collection":"other","operation":"dropCollection"}]`, "only drops collections this DDL workload creates"},
		"dropDatabase":             {`[{"database":"airline","collection":"flights","operation":"dropDatabase"}]`, "never run"},
		"drop alias":               {`[{"database":"airline","collection":"flights","operation":"drop"}]`, "refused"},
		"rename dropTarget":        {`[{"database":"airline","collection":"flights","operation":"renameCollection","to":"f2","options":{"dropTarget":true}}]`, "dropTarget"},
		"rename cross db":          {`[{"database":"airline","collection":"flights","operation":"renameCollection","to":"other.flights"}]`, "another database"},
		"rename onto workload":     {`[{"database":"airline","collection":"flights","operation":"renameCollection","to":"crew"}]`, "another workload collection"},
		"rename non workload":      {`[{"database":"airline","collection":"misc","operation":"renameCollection","to":"misc2"}]`, "only applies to workload collections"},
		"rename without to":        {`[{"database":"airline","collection":"flights","operation":"renameCollection"}]`, "needs 'to'"},
		"drop definition index":    {`[{"database":"airline","collection":"flights","operation":"dropIndex","name":"by_origin"}]`, "belongs to the collection definition"},
		"drop generated def index": {`[{"database":"airline","collection":"flights","operation":"dropIndex","keys":{"status":1}}]`, "belongs to the collection definition"},
		"drop shard key index":     {`[{"database":"airline","collection":"flights","operation":"dropIndex","name":"flight_id_1"}]`, "shard key"},
		"drop sequence index":      {`[{"database":"airline","collection":"flights","operation":"dropIndex","name":"seq_1"}]`, "sequence"},
		"drop _id":                 {`[{"database":"airline","collection":"flights","operation":"dropIndex","name":"_id_"}]`, "_id"},
		"drop all indexes":         {`[{"database":"airline","collection":"flights","operation":"dropIndex","name":"*"}]`, "one index name"},
		"create def index name":    {`[{"database":"airline","collection":"flights","operation":"createIndex","keys":{"gate":1},"name":"by_origin"}]`, "another name"},
		"create on workload":       {`[{"database":"airline","collection":"crew","operation":"createCollection"}]`, "workload collection"},
		"seq on workload":          {`[{"database":"airline","collection":"flights_<seq>","operation":"collMod","options":{"validationLevel":"off"}}]`, "<seq>"},
		"createIndex elsewhere":    {`[{"database":"airline","collection":"misc","operation":"createIndex","keys":{"a":1}}]`, "neither"},
		"collMod revert":           {`[{"database":"airline","collection":"flights","operation":"collMod","options":{"validationLevel":"off"},"revert":{"after":"1m"}}]`, "cannot be reverted"},
		"bad revert":               {`[{"database":"airline","collection":"flights","operation":"createIndex","keys":{"a":1},"revert":{"after":"later"}}]`, "revert.after"},
		"unknown op":               {`[{"database":"airline","collection":"flights","operation":"compact"}]`, "unknown operation"},
		"view without viewOn":      {`[{"database":"airline","collection":"v","operation":"createView"}]`, "viewOn"},
		"missing database":         {`[{"collection":"flights","operation":"createIndex","keys":{"a":1}}]`, "database and collection are required"},
	}
	for name, tc := range cases {
		_, err := ValidateDDLDefinitions(parseDDL(t, tc.ddl), ddlTestCollections())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestValidateDDLDefinitionsAllowsSupportedStatements(t *testing.T) {
	defs := parseDDL(t, `[
		{"database":"airline","collection":"flights","operation":"createIndex","keys":{"gate":1},"name":"ddl_gate","revert":{"after":"2m"}},
		{"database":"airline","collection":"flights","operation":"dropIndex","name":"ddl_gate"},
		{"database":"airline","collection":"tmp_<seq>","operation":"createCollection","revert":{"after":"1m"}},
		{"database":"airline","collection":"tmp_<seq>","operation":"createIndex","keys":{"a":1}},
		{"database":"airline","collection":"tmp_<seq>","operation":"dropCollection"},
		{"database":"airline","collection":"v_<seq>","operation":"createView","options":{"viewOn":"flights","pipeline":[{"$match":{"status":"open"}}]}},
		{"database":"airline","collection":"flights","operation":"COLLMOD","options":{"validator":{"x":{"$exists":true}}}},
		{"database":"airline","collection":"flights","operation":"renameCollection","to":"flights_<seq>","revert":{"after":"30s"}}
	]`)
	warnings, err := ValidateDDLDefinitions(defs, ddlTestCollections())
	if err != nil {
		t.Fatalf("ValidateDDLDefinitions: %v", err)
	}
	if defs[6].Operation != DDLCollMod {
		t.Fatalf("operation not normalized: %q", defs[6].Operation)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"validator rejects", "does not update views", "sharded"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %q lack %q", joined, want)
		}
	}
}

func TestParseDDLBytesRefusesUnknownFields(t *testing.T) {
	if _, err := ParseDDLBytes([]byte(`[{"database":"a","collection":"b","operation":"createIndex","key":{"a":1}}]`)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("err = %v, want unknown field", err)
	}
	defs, err := ParseDDLBytes([]byte(`{"ddl":[{"database":"a","collection":"b","operation":"createIndex","keys":{"z":1,"a":-1}}]}`))
	if err != nil || len(defs) != 1 {
		t.Fatalf("wrapped form: %v %v", defs, err)
	}
	if got := defs[0].IndexName(); got != "z_1_a_-1" {
		t.Fatalf("generated index name %q keeps key order? want z_1_a_-1", got)
	}
	if _, err := ParseDDLBytes([]byte(`[]`)); err == nil {
		t.Fatal("an empty file must fail")
	}
}

func TestLoadDDL(t *testing.T) {
	if _, err := LoadDDL(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a missing ddl_path must fail (no embedded fallback)")
	}
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("b.json", `[{"database":"a","collection":"c","operation":"collMod","options":{"validationLevel":"off"}}]`)
	write("a.json", `[{"database":"a","collection":"c","operation":"createIndex","keys":{"x":1}},{"database":"a","collection":"c","operation":"dropIndex","name":"x_1"}]`)
	write("notes.txt", `ignored`)
	defs, err := LoadDDL(dir)
	if err != nil {
		t.Fatalf("LoadDDL: %v", err)
	}
	if len(defs) != 3 || defs[0].SourceFile != "a.json" || defs[2].SourceFile != "b.json" || defs[1].Index != 1 {
		t.Fatalf("defs = %+v", defs)
	}
}

func TestSeqPattern(t *testing.T) {
	re := SeqPattern("flights.v_<seq>")
	for name, want := range map[string]bool{"flights.v_1": true, "flights.v_123": true, "flights.v_": false, "flightsXv_1": false, "flights.v_1x": false} {
		if re.MatchString(name) != want {
			t.Errorf("%s: match = %v, want %v", name, !want, want)
		}
	}
}

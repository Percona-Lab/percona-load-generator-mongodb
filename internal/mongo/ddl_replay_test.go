package mongo

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
)

const replayTestDDL = `[{"label":"gate","database":"airline","collection":"flights","operation":"createIndex","keys":{"gate":1,"day":-1},"options":{"sparse":true},"revert":{"after":"1m"}},
	{"label":"swap","database":"airline","collection":"flights","operation":"renameCollection","to":"flights_<seq>","weight":3}]`

func replayTestCfg(t *testing.T) (*config.AppConfig, []config.DDLDefinition) {
	t.Helper()
	defs, err := config.ParseDDLBytes([]byte(replayTestDDL))
	if err != nil {
		t.Fatal(err)
	}
	for i := range defs {
		defs[i].SourceFile = "schema.json"
	}
	off := false
	cfg := &config.AppConfig{Duration: "10m", DDLWorkload: &config.DDLWorkloadConfig{Enabled: true, RenameMode: config.DDLRenameLive, MaxConcurrent: 2, OnError: config.DDLOnErrorStop, Cleanup: &off}}
	config.ApplyDDLDefaults(cfg)
	return cfg, defs
}

func TestDDLRecordingBlockRoundTrips(t *testing.T) {
	cfg, defs := replayTestCfg(t)
	rec, err := ddlRecordingFor(defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Source != "schema.json" || rec.RenameMode != "live" || rec.MaxConcurrent != 2 || rec.OnError != "stop" || rec.Cleanup || rec.Timeout != "30m" {
		t.Fatalf("block = %+v", rec)
	}
	base := &config.AppConfig{Duration: "1m", Concurrency: 7}
	got, gotCfg, err := ddlFromRecording(rec, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Index != 0 || got[1].Index != 1 || got[0].SourceFile != "schema.json" {
		t.Fatalf("defs = %+v", got)
	}
	for i := range defs {
		defs[i].Index = i
	}
	if !reflect.DeepEqual(got, defs) {
		t.Fatalf("statements changed in the recording:\n got %+v\nwant %+v", got, defs)
	}
	d := gotCfg.DDLWorkload
	if gotCfg.Concurrency != 7 || base.DDLWorkload != nil || d.RenameMode != "live" || d.MaxConcurrent != 2 || d.CleanupEnabled() || d.OnError != "stop" || d.AtEnd != "wait" {
		t.Fatalf("replay config = %+v (base %+v)", d, base.DDLWorkload)
	}
}

func TestReplayDDLPlanByIteration(t *testing.T) {
	lines := []workloadrec.DDLLine{
		{OffsetUS: 1_000_000, Index: 1},
		{OffsetUS: 2_000_000, Index: 0, Iteration: 1},
		{OffsetUS: 9_000_000, Index: 1, Iteration: 2},
	}
	if got := replayDDLPlan(lines, 1); !reflect.DeepEqual(got, []ddlPlanned{{at: time.Second, index: 1}, {at: 2 * time.Second, index: 0}}) {
		t.Fatalf("iteration 1 = %+v", got)
	}
	if got := replayDDLPlan(lines, 2); !reflect.DeepEqual(got, []ddlPlanned{{at: 9 * time.Second, index: 1}}) {
		t.Fatalf("iteration 2 = %+v", got)
	}
}

// writeDDLRecording records two statements started by a runtime on a fixed
// plan, as a recorded run does, and returns the file.
func writeDDLRecording(t *testing.T) string {
	t.Helper()
	cfg, defs := replayTestCfg(t)
	block, err := ddlRecordingFor(defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rec.ndjson")
	h := workloadrec.Header{PLGMVersion: "test", Workers: 1, CollectionsHash: "a", QueriesHash: "b", DDL: block}
	rec, err := workloadrec.NewRecorder(path, workloadrec.Options{}, h)
	if err != nil {
		t.Fatal(err)
	}
	rec.SetStart(time.Now())
	d, _ := newTestDDLRuntime(t, replayTestDDL, nil)
	d.recorder = rec
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.runPlan(ctx, time.Now(), []ddlPlanned{{at: 0, index: 1}, {at: 30 * time.Millisecond, index: -1}}, cancel)
	<-d.schedDone
	d.finish()
	if res := rec.Close(); res.Status != workloadrec.StatusComplete {
		t.Fatalf("recording %+v", res)
	}
	return path
}

func TestDDLRuntimeRecordsStatementStarts(t *testing.T) {
	info, err := workloadrec.Scan(writeDDLRecording(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.DDL) != 2 {
		t.Fatalf("ddl lines = %+v", info.DDL)
	}
	first, second := info.DDL[0], info.DDL[1]
	if first.Index != 1 || first.Label != "swap" || first.Op != config.DDLRenameCollection || first.NS != "airline.flights" {
		t.Fatalf("first line = %+v", first)
	}
	// -1 picks in file order: the first statement.
	if second.Index != 0 || second.Label != "gate" || second.OffsetUS < 30_000 {
		t.Fatalf("second line = %+v", second)
	}
}

func TestCheckReplayDDLNeedsTimedMode(t *testing.T) {
	path := writeDDLRecording(t)
	cfg := &config.AppConfig{WorkloadReplayEnabled: true, WorkloadReplayPath: path, WorkloadReplayMode: config.WorkloadReplayModePerWorker}
	if _, err := CheckReplayDDL(cfg); err == nil || !strings.Contains(err.Error(), "workload_replay_mode: timed") {
		t.Fatalf("per_worker: err = %v", err)
	}
	// Several targets replay the DDL too, each on its own (PHASE 4).
	cfg.WorkloadReplayTargets = []config.ReplayTarget{{}, {}}
	cfg.WorkloadReplayMode = config.WorkloadReplayModeTimed
	if defs, err := CheckReplayDDL(cfg); err != nil || len(defs) != 2 {
		t.Fatalf("targets: defs %+v err %v", defs, err)
	}
	cfg.WorkloadReplayTargets = nil
	defs, err := CheckReplayDDL(cfg)
	if err != nil || len(defs) != 2 || defs[1].Label != "swap" {
		t.Fatalf("timed: defs %+v err %v", defs, err)
	}
	// The replay itself refuses too, before it touches the server.
	cfg.WorkloadReplayMode = ""
	if err := runWorkloadReplay(context.Background(), nil, nil, nil, cfg, nil); err == nil || !strings.Contains(err.Error(), "timed") {
		t.Fatalf("runWorkloadReplay per_worker: err = %v", err)
	}

	// Recordings without DDL and runs that are not replays need nothing.
	plain := filepath.Join(t.TempDir(), "plain.ndjson")
	rec, err := workloadrec.NewRecorder(plain, workloadrec.Options{}, workloadrec.Header{PLGMVersion: "test", Workers: 1, CollectionsHash: "a", QueriesHash: "b"})
	if err != nil {
		t.Fatal(err)
	}
	rec.Close()
	for name, c := range map[string]*config.AppConfig{
		"no ddl":     {WorkloadReplayEnabled: true, WorkloadReplayPath: plain},
		"not replay": {WorkloadReplayPath: path},
	} {
		if defs, err := CheckReplayDDL(c); err != nil || defs != nil {
			t.Errorf("%s: defs %v err %v", name, defs, err)
		}
	}
}

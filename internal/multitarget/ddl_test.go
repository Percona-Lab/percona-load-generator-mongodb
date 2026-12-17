package multitarget

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/mongo"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
	mongodrv "go.mongodb.org/mongo-driver/v2/mongo"
)

// ddlRecording writes a recording whose header holds one rename of
// app.users, so every target replays that DDL.
func ddlRecording(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "ddl.ndjson")
	r, err := workloadrec.NewRecorder(path, workloadrec.Options{}, workloadrec.Header{PLGMVersion: "test", Workers: 1, Namespaces: []string{"app.users"},
		DDL: &workloadrec.DDLRecording{Definitions: json.RawMessage(`{"ddl":[{"label":"swap","database":"app","collection":"users","operation":"renameCollection","to":"users_x"}]}`),
			RenameMode: "coordinated", MaxConcurrent: 1, Timeout: "30m", OnError: "continue", AtEnd: "wait", Cleanup: true}})
	if err != nil {
		t.Fatal(err)
	}
	r.RecordDDL(workloadrec.DDLLine{OffsetUS: 1000, Index: 0, Label: "swap", Op: "renameCollection", NS: "app.users"})
	if res := r.Close(); res.Status != workloadrec.StatusComplete {
		t.Fatalf("recording: %+v", res)
	}
	return path
}

func TestPlanChecksEveryTargetForDDLLeftoversBeforePrepare(t *testing.T) {
	dir := t.TempDir()
	cfg := baseConfig(dir, ddlRecording(t, dir))
	cfg.WorkloadReplayMode = config.WorkloadReplayModeTimed
	cfg.DDLWorkload = &config.DDLWorkloadConfig{RecoverRenames: true}
	p, err := NewPlan(cfg, "app", []config.CollectionDefinition{{Name: "users", DatabaseName: "app"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.DDL) != 1 || p.DDL[0].Label != "swap" || !p.RecoverRenames {
		t.Fatalf("plan DDL %+v recover %v", p.DDL, p.RecoverRenames)
	}
	f := &fakes{t: t}
	f.deps(p)
	p.Deps.Run = func(ctx context.Context, tg *Target, db *mongodrv.Database) error {
		f.event("run " + tg.Label)
		return errors.New("stop after the order is known")
	}
	p.Deps.CheckDDLLeftovers = func(ctx context.Context, db *mongodrv.Database, defs []config.DDLDefinition, recover bool) error {
		if len(defs) != 1 || !recover {
			t.Errorf("leftover check got %+v recover %v", defs, recover)
		}
		f.mu.Lock()
		n := len(f.uris)
		f.mu.Unlock()
		f.event("leftovers " + labels[n-1])
		if labels[n-1] == "m8" {
			return errors.New("ddl_workload: app.users_ddl_3 exists")
		}
		return nil
	}
	p.Run(context.Background())
	want := []string{"leftovers m7", "prepare m7", "run m7", "leftovers m8", "leftovers m9", "prepare m9", "run m9"}
	if !slices.Equal(f.events, want) {
		t.Fatalf("events %v, want %v", f.events, want)
	}
	st := p.States()
	if st[1].Status != StatusFailed || !strings.Contains(st[1].Error, "users_ddl_3") {
		t.Fatalf("m8 state %+v", st[1])
	}
}

func TestPlanRefusesPerWorkerReplayOfDDLRecording(t *testing.T) {
	dir := t.TempDir()
	cfg := baseConfig(dir, ddlRecording(t, dir))
	cfg.WorkloadReplayMode = config.WorkloadReplayModePerWorker
	if _, err := NewPlan(cfg, "app", nil, nil); err == nil || !strings.Contains(err.Error(), "workload_replay_mode: timed") {
		t.Fatalf("err = %v", err)
	}
	// A recording without DDL needs no check.
	p, _ := newPlan(t, "")
	if p.DDL != nil {
		t.Fatalf("plan DDL = %+v", p.DDL)
	}
}

func TestDeterministicPlanRunsTheDDLOfItsContextOnEveryTarget(t *testing.T) {
	cfg := &config.AppConfig{WorkloadDeterministic: true, OperationsPerWorker: 10, Duration: "1m", WorkloadRecordOutcomes: true, WorkloadDeterministicOutcomesPath: filepath.Join(t.TempDir(), "det.ndjson"),
		DDLWorkload: &config.DDLWorkloadConfig{Enabled: true, RecoverRenames: true}}
	for i, l := range labels[:2] {
		cfg.WorkloadReplayTargets = append(cfg.WorkloadReplayTargets, config.ReplayTarget{Label: l, URI: "mongodb://host" + string(rune('a'+i))})
	}
	p, err := NewPlan(cfg, "app", []config.CollectionDefinition{{Name: "users", DatabaseName: "app"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != KindDeterministic || p.DDL != nil || !p.RecoverRenames {
		t.Fatalf("plan %s ddl %v recover %v", p.Kind, p.DDL, p.RecoverRenames)
	}
	defs := []config.DDLDefinition{{Database: "app", Collection: "users", Operation: config.DDLRenameCollection, To: "users_x"}}
	f := &fakes{t: t}
	f.deps(p)
	var ran []int
	p.Deps.Run = func(ctx context.Context, tg *Target, db *mongodrv.Database) error {
		f.mu.Lock()
		ran = append(ran, len(mongo.DDLDefinitionsFrom(ctx)))
		f.mu.Unlock()
		return nil
	}
	checked := 0
	p.Deps.CheckDDLLeftovers = func(ctx context.Context, db *mongodrv.Database, got []config.DDLDefinition, recover bool) error {
		if len(got) != 1 || !recover {
			t.Errorf("leftover check got %+v recover %v", got, recover)
		}
		checked++
		return nil
	}
	p.Run(mongo.WithDDLWorkload(context.Background(), defs))
	if checked != 2 || !slices.Equal(ran, []int{1, 1}) {
		t.Fatalf("leftover checks %d, DDL per run %v", checked, ran)
	}
}

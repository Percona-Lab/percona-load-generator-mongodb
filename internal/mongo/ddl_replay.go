package mongo

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
)

// Recordings with DDL (ddl_workload during a recorded run) hold the DDL
// definitions and settings in the header and a ddl line for every statement
// the run started. A timed replay runs the same statements at the same
// offsets, among the same operations, with the same rename handling;
// reverts, renames back, and cleanup follow from the definitions. A
// per_worker replay sends operations as fast as the target allows, so it has
// no timeline to put the DDL on, and is refused.

// ReplayDDLNeedsTimed explains why a per_worker replay of a recording with
// DDL is refused, and what to do.
const ReplayDDLNeedsTimed = "this recording includes schema changes (DDL); they replay only with workload_replay_mode: timed, which sends every operation and DDL statement at the moment it ran in the recording. per_worker sends operations as fast as the target allows, so the DDL would land among different operations. Set workload_replay_mode: timed (Web UI: Replay Mode > Timed)"

// ddlRecordingFor is the header block of a recording made with DDL.
func ddlRecordingFor(defs []config.DDLDefinition, cfg *config.AppConfig) (*workloadrec.DDLRecording, error) {
	raw, err := json.Marshal(config.DDLFile{DDL: defs})
	if err != nil {
		return nil, fmt.Errorf("encode DDL definitions: %w", err)
	}
	d := cfg.DDLWorkload
	rec := &workloadrec.DDLRecording{
		Definitions: raw, RenameMode: d.RenameMode, MaxConcurrent: d.MaxConcurrent, Timeout: d.Timeout,
		OnError: d.OnError, AtEnd: d.AtEnd, Cleanup: d.CleanupEnabled(),
	}
	if len(defs) > 0 {
		rec.Source = defs[0].SourceFile
	}
	return rec, nil
}

// ddlFromRecording reads the statements and settings of a recording's DDL
// block. The returned configuration is a copy of base with ddl_workload set
// to the recorded settings.
func ddlFromRecording(h *workloadrec.DDLRecording, base *config.AppConfig) ([]config.DDLDefinition, *config.AppConfig, error) {
	defs, err := config.ParseDDLBytes(h.Definitions)
	if err != nil {
		return nil, nil, fmt.Errorf("the recording's DDL definitions: %w", err)
	}
	source := h.Source
	if source == "" {
		source = "recording"
	}
	for i := range defs {
		defs[i].SourceFile, defs[i].Index = source, i
	}
	cleanup := h.Cleanup
	cfg := *base
	cfg.DDLWorkload = &config.DDLWorkloadConfig{
		Enabled: true, DDLPath: source, RenameMode: h.RenameMode, MaxConcurrent: h.MaxConcurrent,
		Timeout: h.Timeout, OnError: h.OnError, AtEnd: h.AtEnd, Cleanup: &cleanup,
	}
	config.ApplyDDLDefaults(&cfg)
	return defs, &cfg, nil
}

// RecordingDDL returns the DDL statements of the recording at path, or nil
// when it has none. It reads only the header.
func RecordingDDL(path string) ([]config.DDLDefinition, error) {
	s, err := workloadrec.PeekRecording(path)
	if err != nil {
		return nil, err
	}
	if s.Header.DDL == nil {
		return nil, nil
	}
	defs, _, err := ddlFromRecording(s.Header.DDL, &config.AppConfig{})
	return defs, err
}

// CheckReplayDDL checks, before setup, whether a replay can repeat the DDL
// of its recording, and returns the statements (nil for a recording
// without DDL or a run that is not a replay).
func CheckReplayDDL(cfg *config.AppConfig) ([]config.DDLDefinition, error) {
	if !cfg.WorkloadReplayEnabled || strings.TrimSpace(cfg.WorkloadReplayPath) == "" {
		return nil, nil
	}
	defs, err := RecordingDDL(cfg.WorkloadReplayPath)
	if err != nil || len(defs) == 0 {
		return nil, nil // the replay reports unreadable files itself
	}
	if err := replayDDLAllowed(cfg); err != nil {
		return nil, err
	}
	return defs, nil
}

func replayDDLAllowed(cfg *config.AppConfig) error {
	if cfg.WorkloadReplayMode != config.WorkloadReplayModeTimed {
		return fmt.Errorf("workload replay: %s", ReplayDDLNeedsTimed)
	}
	return nil
}

// replayDDLPlan is the plan of one iteration's recorded statements.
func replayDDLPlan(lines []workloadrec.DDLLine, iteration int) []ddlPlanned {
	var plan []ddlPlanned
	for _, l := range lines {
		if l.DDLIteration() == iteration {
			plan = append(plan, ddlPlanned{at: time.Duration(l.OffsetUS) * time.Microsecond, index: l.Index})
		}
	}
	return plan
}

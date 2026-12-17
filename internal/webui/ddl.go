package webui

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/definitions"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/mongo"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/report"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	driverMongo "go.mongodb.org/mongo-driver/v2/mongo"
)

// checkDDLLeftoversFn is replaceable in tests (it needs a live server).
var checkDDLLeftoversFn = func(ctx context.Context, database *driverMongo.Database, defs []config.DDLDefinition, recover bool) error {
	return mongo.CheckDDLLeftovers(ctx, database.Client(), defs, recover)
}

func formOn(v string) bool { return v == "true" || v == "on" }

// applyDDLForm sets the run's ddl_workload from the start form. The form is
// the source of truth: without ddl_enabled=true the run has no DDL, also when
// config.yaml turns it on (the Schema Changes card shows that setting).
func applyDDLForm(cfg *config.AppConfig, r *http.Request) {
	if !formOn(r.FormValue("ddl_enabled")) {
		cfg.DDLWorkload = nil
		return
	}
	d := config.DDLWorkloadConfig{}
	if cfg.DDLWorkload != nil {
		d = *cfg.DDLWorkload // a copy: the server's config is shared
	}
	d.Enabled = true
	for field, dst := range map[string]*string{
		"ddl_schedule": &d.Schedule, "ddl_interval": &d.Interval, "ddl_jitter": &d.Jitter,
		"ddl_start_after": &d.StartAfter, "ddl_stop_before": &d.StopBefore, "ddl_order": &d.Order,
		"ddl_timeout": &d.Timeout, "ddl_on_error": &d.OnError, "ddl_at_end": &d.AtEnd, "ddl_rename_mode": &d.RenameMode,
	} {
		if v := strings.TrimSpace(r.FormValue(field)); v != "" {
			*dst = v
		}
	}
	for field, dst := range map[string]*int{"ddl_count": &d.Count, "ddl_max_concurrent": &d.MaxConcurrent} {
		if v := strings.TrimSpace(r.FormValue(field)); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	if _, ok := r.Form["ddl_cleanup"]; ok {
		on := formOn(r.FormValue("ddl_cleanup"))
		d.Cleanup = &on
	}
	if _, ok := r.Form["ddl_recover_renames"]; ok {
		d.RecoverRenames = formOn(r.FormValue("ddl_recover_renames"))
	}
	cfg.DDLWorkload = &d
	config.ApplyDDLDefaults(cfg)
}

// loadRunDDL reads the DDL definition the form picked and checks it against
// the run's collections. It returns the statements, the definition's name,
// and the warnings.
func (s *WebServer) loadRunDDL(r *http.Request, collections []config.CollectionDefinition) ([]config.DDLDefinition, string, []string, error) {
	id := strings.TrimSpace(r.FormValue("ddl_definition_id"))
	if id == "" {
		return nil, "", nil, fmt.Errorf("Schema Changes (DDL) is on: choose a DDL definition")
	}
	def, err := s.getDefinition(definitions.KindDDL, id)
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to load the selected DDL definition: %w", err)
	}
	defs, err := config.ParseDDLBytes([]byte(def.Content))
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to parse the selected DDL definition: %w", err)
	}
	name := def.Name
	for i := range defs {
		defs[i].SourceFile, defs[i].Index = name, i
	}
	warnings, err := config.ValidateDDLDefinitions(defs, collections)
	if err != nil {
		return nil, "", nil, err
	}
	return defs, name, warnings, nil
}

// DDLRunSummary is what a run reports of its DDL: the settings, the counts
// Completed Runs shows, the per-statement rows, and operation latency during
// DDL against the rest of the run.
type DDLRunSummary struct {
	Definition     string `json:"definition,omitempty"`
	Settings       string `json:"settings"`
	Statements     int    `json:"statements"`
	Errors         int    `json:"errors"`
	Skipped        int    `json:"skipped,omitempty"`
	Renames        int    `json:"renames"`
	Strays         int    `json:"strays,omitempty"`
	StrayDocuments int64  `json:"stray_documents,omitempty"`
	CleanupErrors  int    `json:"cleanup_errors,omitempty"`
	// BusySec is the time a statement or scheduled revert ran; SharePct is
	// that time as a share of the time workers ran.
	BusySec  float64                 `json:"busy_sec,omitempty"`
	SharePct float64                 `json:"share_pct,omitempty"`
	Latency  []stats.DDLLatencyRow   `json:"latency,omitempty"`
	Rows     []stats.DDLStatementRow `json:"rows,omitempty"`
}

// ddlSettingsLabel is a one-line description of the DDL settings.
func ddlSettingsLabel(d *config.DDLWorkloadConfig) string {
	if d == nil {
		return ""
	}
	when := "every " + d.Interval
	if d.Jitter != "" && d.Jitter != "0s" {
		when += " (+ up to " + d.Jitter + ")"
	}
	if d.Schedule == config.DDLScheduleCount {
		when = fmt.Sprintf("%d statements spread evenly", d.Count)
	}
	cleanup := "cleanup on"
	if !d.CleanupEnabled() {
		cleanup = "cleanup off"
	}
	return fmt.Sprintf("%s from +%s to %s before the end, %s, %s renames, %s", when, d.StartAfter, d.StopBefore, d.Order, d.RenameMode, cleanup)
}

// newDDLRunSummary summarizes the collector's DDL; nil when the run had none.
func newDDLRunSummary(cfg *config.AppConfig, definition string, collector *stats.Collector) *DDLRunSummary {
	if collector == nil {
		return nil
	}
	return ddlRunSummaryFrom(cfg, definition, collector.DDLEvents(), collector.DDLLatency(), collector.ActiveDuration().Seconds())
}

func ddlRunSummaryFrom(cfg *config.AppConfig, definition string, events []stats.DDLEvent, cmp *stats.DDLLatencyComparison, activeSec float64) *DDLRunSummary {
	if cfg == nil || !cfg.DDLEnabled() {
		return nil
	}
	sum := &DDLRunSummary{Definition: definition, Settings: ddlSettingsLabel(cfg.DDLWorkload), Rows: stats.DDLStatementRows(events)}
	if cmp != nil {
		sum.BusySec, sum.SharePct, sum.Latency = cmp.BusySec, cmp.DDLShare(activeSec), cmp.Rows
	}
	for _, e := range events {
		switch {
		case e.Operation == "dropStray":
			sum.Strays++
			sum.StrayDocuments += e.Documents
		case e.Kind == stats.DDLKindCleanup:
			if !e.OK && !e.Skipped {
				sum.CleanupErrors++
			}
		case e.Skipped:
			sum.Skipped++
		default:
			if e.Kind == stats.DDLKindStatement {
				sum.Statements++
			}
			if !e.OK {
				sum.Errors++
			}
			if e.OK && e.Kind == stats.DDLKindStatement && e.Operation == config.DDLRenameCollection {
				sum.Renames++
			}
		}
	}
	return sum
}

func fmtDDLDur(d time.Duration) string {
	switch {
	case d <= 0:
		return "-"
	case d >= time.Second:
		return d.Round(10 * time.Millisecond).String()
	case d >= time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	}
	return d.Round(time.Microsecond).String()
}

func fmtDDLMs(st stats.DDLLatencyStats, v float64) string {
	if st.Ops == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f", v)
}

// reportSection is the HTML report's Schema Changes (DDL) section.
func (sum *DDLRunSummary) reportSection() *report.DDLSection {
	if sum == nil {
		return nil
	}
	sec := &report.DDLSection{}
	add := func(k, v string) { sec.Items = append(sec.Items, report.KV{Key: k, Value: v}) }
	if sum.Definition != "" {
		add("DDL definition", sum.Definition)
	}
	add("Settings", sum.Settings)
	add("Statements", fmt.Sprintf("%d run, %d failed, %d skipped", sum.Statements, sum.Errors, sum.Skipped))
	add("Renames", fmt.Sprint(sum.Renames))
	if sum.BusySec > 0 {
		add("DDL running", fmt.Sprintf("%.1fs (%s of the workload time)", sum.BusySec, stats.FormatDDLShare(sum.SharePct)))
	}
	if sum.Strays > 0 {
		add("Stray collections", fmt.Sprintf("%d (%d documents written to old names)", sum.Strays, sum.StrayDocuments))
	}
	if sum.CleanupErrors > 0 {
		add("Cleanup errors", fmt.Sprint(sum.CleanupErrors))
	}
	for _, r := range sum.Rows {
		pause := "-"
		if r.MaxPause > 0 {
			pause = fmtDDLDur(r.MaxPause)
		}
		sec.Statements = append(sec.Statements, report.DDLStatementRow{
			Label: r.Label, Operation: r.Operation, Runs: r.Runs, Errors: r.Errors, Skipped: r.Skipped,
			P50: fmtDDLDur(r.P50), Max: fmtDDLDur(r.Max), MaxPause: pause, FirstError: r.FirstError,
		})
	}
	for _, r := range sum.Latency {
		sec.Latency = append(sec.Latency, report.DDLLatencyRow{
			Type: r.Op, DuringOps: r.During.Ops, DuringP95: fmtDDLMs(r.During, r.During.P95Ms), DuringP99: fmtDDLMs(r.During, r.During.P99Ms),
			OutsideOps: r.Outside.Ops, OutsideP95: fmtDDLMs(r.Outside, r.Outside.P95Ms), OutsideP99: fmtDDLMs(r.Outside, r.Outside.P99Ms),
			Change: stats.DDLLatencyChange(r),
		})
	}
	if len(sec.Latency) > 0 {
		sec.Notes = append(sec.Notes, "An operation counts as during DDL when it overlapped a running statement or scheduled revert. p95/p99 are whole milliseconds; the change compares p99.")
	}
	return sec
}

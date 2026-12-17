package stats

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/logger"
)

// DDL event kinds.
const (
	DDLKindStatement = "statement"
	DDLKindRevert    = "revert"
	DDLKindCleanup   = "cleanup"
)

// DDLEvent is one DDL statement run during the workload, a revert, or a
// cleanup step. Namespace is the logical name from the definitions; Target is
// the name the command was sent to (a rename's new name).
type DDLEvent struct {
	Kind      string        `json:"kind"`
	Label     string        `json:"label"`
	Operation string        `json:"operation"`
	Namespace string        `json:"namespace"`
	Target    string        `json:"target,omitempty"`
	Offset    time.Duration `json:"offset_ns"`
	Duration  time.Duration `json:"duration_ns"`
	OK        bool          `json:"ok"`
	Skipped   bool          `json:"skipped,omitempty"`
	Error     string        `json:"error,omitempty"`
	// Pause is how long traffic to a renamed collection waited (coordinated
	// renames): from closing its gate to opening it again.
	Pause time.Duration `json:"pause_ns,omitempty"`
	// Documents is how many documents a stray collection held: operations
	// wrote them to a name the collection no longer had (live renames).
	Documents int64 `json:"documents,omitempty"`
}

type ddlLog struct {
	mu     sync.Mutex
	events []DDLEvent
}

// RecordDDL stores one DDL event. DDL is kept apart from the operation
// counters: it is not part of throughput, latency, or the operation mix.
func (c *Collector) RecordDDL(e DDLEvent) {
	if c == nil {
		return
	}
	c.ddl.mu.Lock()
	c.ddl.events = append(c.ddl.events, e)
	c.ddl.mu.Unlock()
}

// DDLEvents returns a copy of the DDL events in the order they finished.
func (c *Collector) DDLEvents() []DDLEvent {
	if c == nil {
		return nil
	}
	c.ddl.mu.Lock()
	defer c.ddl.mu.Unlock()
	return append([]DDLEvent(nil), c.ddl.events...)
}

func (c *Collector) printDDLSummary(out io.Writer) {
	events := c.DDLEvents()
	if len(events) == 0 {
		return
	}
	fmt.Fprintln(out, logger.BoldString("  DDL DURING THE WORKLOAD"))
	fmt.Fprintln(out, logger.CyanString("  --------------------------------------------------"))
	WriteDDLSummary(out, events)
	fmt.Fprintln(out)
}

// DDLStatementRow aggregates the runs of one statement (or of its reverts,
// labeled "<label> (revert)") in the order they first finished.
type DDLStatementRow struct {
	Label      string        `json:"label"`
	Operation  string        `json:"operation"`
	Runs       int           `json:"runs"`
	OK         int           `json:"ok"`
	Errors     int           `json:"errors"`
	Skipped    int           `json:"skipped,omitempty"`
	P50        time.Duration `json:"p50_ns"`
	Max        time.Duration `json:"max_ns"`
	MaxPause   time.Duration `json:"max_pause_ns,omitempty"`
	FirstError string        `json:"first_error,omitempty"`
}

// DDLStatementRows aggregates statement and revert events per label;
// cleanup events are left out.
func DDLStatementRows(events []DDLEvent) []DDLStatementRow {
	rows := map[string]*DDLStatementRow{}
	durations := map[string][]time.Duration{}
	var order []string
	for _, e := range events {
		if e.Kind == DDLKindCleanup {
			continue
		}
		key := e.Label
		if e.Kind == DDLKindRevert {
			key = e.Label + " (revert)"
		}
		r := rows[key]
		if r == nil {
			r = &DDLStatementRow{Label: key, Operation: e.Operation}
			rows[key] = r
			order = append(order, key)
		}
		switch {
		case e.Skipped:
			r.Skipped++
			continue
		case e.OK:
			r.OK++
		default:
			r.Errors++
			if r.FirstError == "" {
				r.FirstError = e.Error
			}
		}
		r.Runs++
		durations[key] = append(durations[key], e.Duration)
		if e.Pause > r.MaxPause {
			r.MaxPause = e.Pause
		}
	}
	out := make([]DDLStatementRow, 0, len(order))
	for _, k := range order {
		r := rows[k]
		r.P50, r.Max = durationP50Max(durations[k])
		out = append(out, *r)
	}
	return out
}

// WriteDDLSummary writes the per-label table, the renames, and the cleanup
// steps of events.
func WriteDDLSummary(out io.Writer, events []DDLEvent) {
	var renames, cleanup []DDLEvent
	for _, e := range events {
		if e.Kind == DDLKindCleanup {
			cleanup = append(cleanup, e)
		} else if e.Operation == "renameCollection" && e.OK {
			renames = append(renames, e)
		}
	}
	rows := DDLStatementRows(events)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  STATEMENT\tOPERATION\tRUNS\tOK\tERRORS\tSKIPPED\tP50\tMAX\t")
	for _, r := range rows {
		p50, max := "-", "-"
		if r.Runs > 0 {
			p50, max = fmtDDLDuration(r.P50), fmtDDLDuration(r.Max)
		}
		fmt.Fprintf(w, "  %s\t%s\t%d\t%d\t%d\t%d\t%s\t%s\t\n", r.Label, r.Operation, r.Runs, r.OK, r.Errors, r.Skipped, p50, max)
	}
	w.Flush()
	for _, r := range rows {
		if r.FirstError != "" {
			fmt.Fprintf(out, "  First error of %s: %s\n", r.Label, r.FirstError)
		}
	}
	if len(renames) > 0 {
		fmt.Fprintln(out, "  Renames:")
		for _, e := range renames {
			from := e.Namespace
			if e.Kind == DDLKindRevert {
				from += " (revert)"
			}
			fmt.Fprintf(out, "    +%s  %s -> %s (traffic paused %s)\n", fmtDDLDuration(e.Offset), from, e.Target, fmtDDLDuration(e.Pause))
		}
	}
	if len(cleanup) > 0 {
		fmt.Fprintln(out, "  Cleanup:")
		for _, e := range cleanup {
			status := "ok"
			if e.Skipped {
				status = "skipped"
			} else if !e.OK {
				status = "FAILED: " + e.Error
			}
			docs := ""
			if e.Operation == "dropStray" {
				docs = fmt.Sprintf(" (%d documents written to the old name)", e.Documents)
			}
			fmt.Fprintf(out, "    %s %s%s: %s\n", e.Operation, strings.TrimSpace(e.Target), docs, status)
		}
	}
}

func durationP50Max(ds []time.Duration) (time.Duration, time.Duration) {
	if len(ds) == 0 {
		return 0, 0
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[(len(s)-1)/2], s[len(s)-1]
}

func fmtDDLDuration(d time.Duration) string {
	switch {
	case d >= time.Second:
		return d.Round(10 * time.Millisecond).String()
	case d >= time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	default:
		return d.Round(time.Microsecond).String()
	}
}

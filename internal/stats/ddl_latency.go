package stats

import (
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/logger"
)

// ddlLatencyOps are the rows of the during-vs-outside comparison, in order.
var ddlLatencyOps = []string{"total", "find", "insert", "update", "delete", "aggregate", "transaction"}

// ddlLatency splits operation latency into operations that overlapped a DDL
// statement (or a scheduled revert) and the rest. An operation overlapped DDL
// when one was running as it finished, or the last one ended after the
// operation started. Off until EnableDDLLatency: Track then only pays an
// atomic load.
type ddlLatency struct {
	on      atomic.Bool
	active  atomic.Int64
	lastEnd atomic.Int64 // unix ns of the last DDL end
	during  map[string]*LatencyHistogram
	outside map[string]*LatencyHistogram

	mu        sync.Mutex // EnableDDLLatency, BeginDDL, and the busy time
	busySince time.Time
	busy      time.Duration
	now       func() time.Time
}

// EnableDDLLatency starts the during-vs-outside DDL latency split. Call it
// before the workers start; later calls do nothing.
func (c *Collector) EnableDDLLatency() {
	if c == nil {
		return
	}
	l := &c.ddlLat
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.on.Load() {
		return
	}
	l.during, l.outside = map[string]*LatencyHistogram{}, map[string]*LatencyHistogram{}
	for _, op := range ddlLatencyOps {
		l.during[op] = &LatencyHistogram{Min: math.MaxFloat64}
		l.outside[op] = &LatencyHistogram{Min: math.MaxFloat64}
	}
	if l.now == nil {
		l.now = time.Now
	}
	l.on.Store(true) // after the maps: readers check on first
}

// BeginDDL marks a DDL statement as running; call the returned function when
// it ends. Cleanup after the workers stop is not marked.
func (c *Collector) BeginDDL() func() {
	if c == nil || !c.ddlLat.on.Load() {
		return func() {}
	}
	l := &c.ddlLat
	l.mu.Lock()
	if l.active.Add(1) == 1 {
		l.busySince = l.now()
	}
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			now := l.now()
			// lastEnd before active drops, so an operation always sees one.
			l.lastEnd.Store(now.UnixNano())
			if l.active.Add(-1) == 0 {
				l.busy += now.Sub(l.busySince)
			}
			l.mu.Unlock()
		})
	}
}

func ddlLatencyKey(opType string) string {
	switch opType {
	case "find", "insert", "aggregate", "transaction":
		return opType
	case "upsert", "update", "updateOne", "updateMany":
		return "update"
	case "delete", "deleteOne", "deleteMany":
		return "delete"
	}
	return ""
}

func (c *Collector) recordDDLLatency(opType string, ms float64, count int64, d time.Duration) {
	l := &c.ddlLat
	hists := l.outside
	if l.active.Load() > 0 || l.lastEnd.Load() >= l.now().Add(-d).UnixNano() {
		hists = l.during
	}
	hists["total"].RecordBatch(ms, count)
	if k := ddlLatencyKey(opType); k != "" {
		hists[k].RecordBatch(ms, count)
	}
}

// DDLLatencyStats is the latency of one operation type in milliseconds.
type DDLLatencyStats struct {
	Ops   int64   `json:"ops"`
	AvgMs float64 `json:"avg_ms"`
	P95Ms float64 `json:"p95_ms"`
	P99Ms float64 `json:"p99_ms"`
}

// DDLLatencyRow compares one operation type during DDL and outside it.
type DDLLatencyRow struct {
	Op      string          `json:"op"`
	During  DDLLatencyStats `json:"during"`
	Outside DDLLatencyStats `json:"outside"`
}

// DDLLatencyComparison is the latency of operations that overlapped DDL
// against the rest of the run. BusySec is the time at least one DDL
// statement or scheduled revert ran.
type DDLLatencyComparison struct {
	BusySec float64         `json:"busy_sec"`
	Rows    []DDLLatencyRow `json:"rows"`
}

func ddlLatencyStats(h *LatencyHistogram) DDLLatencyStats {
	st := h.GetStats()
	return DDLLatencyStats{Ops: int64(st["count"]), AvgMs: st["avg"], P95Ms: st["p95"], P99Ms: st["p99"]}
}

// DDLLatency returns the comparison, or nil when it was not enabled. Rows
// list operation types that ran.
func (c *Collector) DDLLatency() *DDLLatencyComparison {
	if c == nil || !c.ddlLat.on.Load() {
		return nil
	}
	l := &c.ddlLat
	l.mu.Lock()
	busy := l.busy
	if l.active.Load() > 0 {
		busy += l.now().Sub(l.busySince)
	}
	l.mu.Unlock()
	out := &DDLLatencyComparison{BusySec: busy.Seconds()}
	for _, op := range ddlLatencyOps {
		r := DDLLatencyRow{Op: op, During: ddlLatencyStats(l.during[op]), Outside: ddlLatencyStats(l.outside[op])}
		if r.During.Ops+r.Outside.Ops > 0 {
			out.Rows = append(out.Rows, r)
		}
	}
	return out
}

// DDLShare is BusySec as a percentage of activeSec, capped at 100 (a
// statement can run on after the workers stop).
func (cmp *DDLLatencyComparison) DDLShare(activeSec float64) float64 {
	if cmp == nil || activeSec <= 0 {
		return 0
	}
	return math.Min(100, cmp.BusySec/activeSec*100)
}

// FormatDDLShare formats a DDLShare percentage: "12%", or "<1%" for a share
// that rounds to zero.
func FormatDDLShare(pct float64) string {
	if pct > 0 && pct < 0.5 {
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", pct)
}

// WriteDDLLatency writes the comparison table.
func WriteDDLLatency(out io.Writer, cmp *DDLLatencyComparison, activeSec float64) {
	if cmp == nil || len(cmp.Rows) == 0 {
		return
	}
	fmt.Fprintf(out, "  Latency during DDL vs the rest of the run (DDL ran %.1fs, %s of the workload time):\n", cmp.BusySec, FormatDDLShare(cmp.DDLShare(activeSec)))
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  TYPE\tDURING OPS\tAVG\tP95\tP99\tOUTSIDE OPS\tAVG\tP95\tP99\tP99 CHANGE\t")
	for _, r := range cmp.Rows {
		fmt.Fprintf(w, "  %s\t%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t\n", r.Op,
			r.During.Ops, fmtMs(r.During, r.During.AvgMs), fmtMs(r.During, r.During.P95Ms), fmtMs(r.During, r.During.P99Ms),
			r.Outside.Ops, fmtMs(r.Outside, r.Outside.AvgMs), fmtMs(r.Outside, r.Outside.P95Ms), fmtMs(r.Outside, r.Outside.P99Ms),
			DDLLatencyChange(r))
	}
	w.Flush()
	fmt.Fprintln(out, "  An operation counts as during DDL when it overlapped a running statement or scheduled revert. p95/p99 are whole milliseconds.")
}

func fmtMs(st DDLLatencyStats, v float64) string {
	if st.Ops == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2fms", v)
}

// DDLLatencyChange is the p99 during DDL against outside it: "+35%", "-", or
// "n/a" when one side has no operations or a zero p99.
func DDLLatencyChange(r DDLLatencyRow) string {
	if r.During.Ops == 0 || r.Outside.Ops == 0 {
		return "n/a"
	}
	if r.Outside.P99Ms == 0 {
		if r.During.P99Ms == 0 {
			return "0%"
		}
		return "n/a"
	}
	return fmt.Sprintf("%+.0f%%", (r.During.P99Ms-r.Outside.P99Ms)/r.Outside.P99Ms*100)
}

func (c *Collector) printDDLLatency(out io.Writer) {
	cmp := c.DDLLatency()
	if cmp == nil || len(cmp.Rows) == 0 {
		return
	}
	fmt.Fprintln(out, logger.BoldString("  LATENCY DURING DDL"))
	fmt.Fprintln(out, logger.CyanString("  --------------------------------------------------"))
	WriteDDLLatency(out, cmp, c.ActiveDuration().Seconds())
	fmt.Fprintln(out)
}

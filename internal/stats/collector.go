package stats

import (
	"encoding/csv"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/logger"
)

const MaxLatencyBin = 10000

type LatencyHistogram struct {
	mu       sync.Mutex
	Buckets  [MaxLatencyBin]int64
	Overflow int64
	Count    int64
	Sum      float64
	Min      float64
	Max      float64
}

func (h *LatencyHistogram) GetAverage() float64 {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.Count == 0 {
		return 0.0
	}
	return h.Sum / float64(h.Count)
}

func (h *LatencyHistogram) Record(ms float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Count++
	h.Sum += ms
	if ms < h.Min {
		h.Min = ms
	}
	if ms > h.Max {
		h.Max = ms
	}
	bucket := int(math.Round(ms))
	if bucket < 0 {
		bucket = 0
	}
	if bucket >= MaxLatencyBin {
		h.Overflow++
	} else {
		h.Buckets[bucket]++
	}
}

func (h *LatencyHistogram) RecordBatch(ms float64, count int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Count += count
	h.Sum += ms * float64(count)
	if ms < h.Min {
		h.Min = ms
	}
	if ms > h.Max {
		h.Max = ms
	}
	bucket := int(math.Round(ms))
	if bucket < 0 {
		bucket = 0
	}
	if bucket >= MaxLatencyBin {
		h.Overflow += count
	} else {
		h.Buckets[bucket] += count
	}
}

func (h *LatencyHistogram) GetPercentile(p float64) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Count == 0 {
		return 0.0
	}
	targetCount := int64(math.Ceil((p / 100.0) * float64(h.Count)))
	var currentCount int64 = 0
	for i, count := range h.Buckets {
		currentCount += count
		if currentCount >= targetCount {
			return float64(i)
		}
	}
	return float64(MaxLatencyBin)
}

func (h *LatencyHistogram) GetStats() map[string]float64 {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.Count == 0 {
		return map[string]float64{"avg": 0, "min": 0, "max": 0, "p95": 0, "p99": 0, "sum": 0, "count": 0}
	}

	min := h.Min
	if min == math.MaxFloat64 {
		min = 0 // Sanity check to prevent rendering giant float limits
	}

	// Inline percentile calculation to avoid deadlocking
	getPerc := func(p float64) float64 {
		targetCount := int64(math.Ceil((p / 100.0) * float64(h.Count)))
		var currentCount int64 = 0
		for i, count := range h.Buckets {
			currentCount += count
			if currentCount >= targetCount {
				return float64(i)
			}
		}
		return float64(MaxLatencyBin)
	}

	return map[string]float64{
		"avg":   h.Sum / float64(h.Count),
		"min":   min,
		"max":   h.Max,
		"p95":   getPerc(95.0),
		"p99":   getPerc(99.0),
		"sum":   h.Sum,
		"count": float64(h.Count),
	}
}

func (h *LatencyHistogram) GetStatsAndReset() map[string]float64 {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.Count == 0 {
		return map[string]float64{"avg": 0, "min": 0, "max": 0, "p95": 0, "p99": 0, "sum": 0, "count": 0}
	}

	min := h.Min
	if min == math.MaxFloat64 {
		min = 0
	}

	getPerc := func(p float64) float64 {
		targetCount := int64(math.Ceil((p / 100.0) * float64(h.Count)))
		var currentCount int64 = 0
		for i, count := range h.Buckets {
			currentCount += count
			if currentCount >= targetCount {
				return float64(i)
			}
		}
		return float64(MaxLatencyBin)
	}

	stats := map[string]float64{
		"avg":   h.Sum / float64(h.Count),
		"min":   min,
		"max":   h.Max,
		"p95":   getPerc(95.0),
		"p99":   getPerc(99.0),
		"sum":   h.Sum,
		"count": float64(h.Count),
	}

	// Reset the histogram for the next interval
	h.Buckets = [MaxLatencyBin]int64{}
	h.Overflow = 0
	h.Count = 0
	h.Sum = 0
	h.Min = math.MaxFloat64
	h.Max = 0

	return stats
}

// SnapshotAndReset returns the count and p50/p95/p99/max for the current window
// and then clears the histogram, so callers can build a per-interval latency
// series (heatmap) without double-counting across windows.
func (h *LatencyHistogram) SnapshotAndReset() (count int64, p50, p95, p99, max float64) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.Count == 0 {
		return 0, 0, 0, 0, 0
	}

	getPerc := func(p float64) float64 {
		targetCount := int64(math.Ceil((p / 100.0) * float64(h.Count)))
		var currentCount int64 = 0
		for i, c := range h.Buckets {
			currentCount += c
			if currentCount >= targetCount {
				return float64(i)
			}
		}
		return float64(MaxLatencyBin)
	}

	count = h.Count
	p50 = getPerc(50.0)
	p95 = getPerc(95.0)
	p99 = getPerc(99.0)
	max = h.Max

	h.Buckets = [MaxLatencyBin]int64{}
	h.Overflow = 0
	h.Count = 0
	h.Sum = 0
	h.Min = math.MaxFloat64
	h.Max = 0

	return count, p50, p95, p99, max
}

type Collector struct {
	// ddl holds the DDL statements run during the workload (ddl_workload).
	ddl    ddlLog
	ddlLat ddlLatency

	FindOps   uint64
	InsertOps uint64
	UpsertOps uint64
	UpdateOps uint64
	DeleteOps uint64
	AggOps    uint64
	TransOps  uint64

	FindHist           *LatencyHistogram
	InsertHist         *LatencyHistogram
	UpsertHist         *LatencyHistogram
	UpdateHist         *LatencyHistogram
	DeleteHist         *LatencyHistogram
	AggHist            *LatencyHistogram
	TransHist          *LatencyHistogram
	TotalHist          *LatencyHistogram
	IntervalFindHist   *LatencyHistogram
	IntervalInsertHist *LatencyHistogram
	IntervalUpsertHist *LatencyHistogram
	IntervalUpdateHist *LatencyHistogram
	IntervalDeleteHist *LatencyHistogram
	IntervalAggHist    *LatencyHistogram
	IntervalTransHist  *LatencyHistogram
	IntervalTotalHist  *LatencyHistogram
	UIFindHist         *LatencyHistogram
	UIInsertHist       *LatencyHistogram
	UIUpsertHist       *LatencyHistogram
	UIUpdateHist       *LatencyHistogram
	UIDeleteHist       *LatencyHistogram
	UIAggHist          *LatencyHistogram
	UITransHist        *LatencyHistogram
	UITotalHist        *LatencyHistogram

	// HeatmapHist accumulates total latency for the current heatmap window and is
	// reset each time CaptureLatencyInterval snapshots it into the heatmap series.
	HeatmapHist *LatencyHistogram
	heatmap     *LatencyHeatmap
	// lastHeatmapCapUnix is the unix-nanosecond time of the last heatmap capture,
	// used by CaptureLatencyIntervalEvery to enforce a stable window size.
	lastHeatmapCapUnix int64

	// uiChart keeps live-dashboard samples so a reloaded page can redraw them.
	uiChart uiChartSeries

	CurrentIteration int
	// OutputLabel, when set before Monitor starts, prefixes the CLI interval
	// lines so concurrent multi-target tables can be told apart.
	OutputLabel string

	startTime  time.Time
	prevFind   uint64
	prevInsert uint64
	prevUpsert uint64
	prevUpdate uint64
	prevDelete uint64
	prevAgg    uint64
	prevTrans  uint64

	insightsMu        sync.Mutex
	insightsCfg       insightsSettings
	collectionIndexes map[string]collectionIndexInfo
	insightEvents     []OperationEvent
	insightWrite      int
	insightCount      int
	insightEligible   uint64
	insightSampledIn  uint64
	finalInsights     *InsightsReport
	impact            impactState
	capture           captureState
	explainCapture    atomic.Bool
	recording         *WorkloadRecordingInfo
	replay            *WorkloadReplayInfo
	generatedTraffic  *GeneratedTrafficInfo
	outcomeFile       *WorkloadOutcomeFileInfo
	keyAges           keyAgeCounters
	target            *WorkloadTargetInfo

	acc accuracyCounters

	// workloadStartUnix marks the start of the measured workload window (after
	// initialization/seeding/sharding), in unix nanoseconds. 0 means unset.
	workloadStartUnix int64
	// workloadEndUnix marks the end of the last iteration. 0 means unset.
	workloadEndUnix int64
	// active tracks the time workers ran: finished iterations plus the
	// running one. Waits between iterations and per-iteration preparation
	// are not counted, so average rates leave them out.
	active activeClock

	// concurrencyTarget/concurrencyActive expose the live load-profile state:
	// the worker count the schedule currently requests, and the number of
	// workers actually executing operations. They are written only by the
	// runner's profile controller and read by the monitor/web UI.
	concurrencyTarget int64
	concurrencyActive int64
}

// SetConcurrency records the live load-profile worker counts. target is what the
// schedule requests for the current elapsed time; active is how many workers are
// presently executing (un-parked) operations.
func (c *Collector) SetConcurrency(target, active int) {
	atomic.StoreInt64(&c.concurrencyTarget, int64(target))
	atomic.StoreInt64(&c.concurrencyActive, int64(active))
}

// ConcurrencySnapshot returns the most recent (target, active) worker counts.
func (c *Collector) ConcurrencySnapshot() (target, active int) {
	return int(atomic.LoadInt64(&c.concurrencyTarget)), int(atomic.LoadInt64(&c.concurrencyActive))
}

// activeClock adds up the time each iteration's workers ran, and when a
// wait between iterations started.
type activeClock struct {
	mu           sync.Mutex
	done         time.Duration
	since        time.Time
	waitingSince time.Time
}

// MarkWorkloadStart is called when an iteration's workers start. The first
// call sets the workload start, so the elapsed timer excludes preparation;
// every call starts counting active time.
func (c *Collector) MarkWorkloadStart() {
	now := time.Now()
	atomic.CompareAndSwapInt64(&c.workloadStartUnix, 0, now.UnixNano())
	c.active.mu.Lock()
	if c.active.since.IsZero() {
		c.active.since = now
	}
	c.active.waitingSince = time.Time{}
	c.active.mu.Unlock()
}

// MarkWorkloadEnd is called when an iteration's workers have all finished.
// It stops counting active time and records the end of the last iteration.
func (c *Collector) MarkWorkloadEnd() {
	now := time.Now()
	c.active.mu.Lock()
	if !c.active.since.IsZero() {
		c.active.done += now.Sub(c.active.since)
		c.active.since = time.Time{}
	}
	c.active.mu.Unlock()
	atomic.StoreInt64(&c.workloadEndUnix, now.UnixNano())
}

// ActiveDurationAt returns the time workers ran up to now, without the
// waits between iterations, and whether an iteration is running.
func (c *Collector) ActiveDurationAt(now time.Time) (time.Duration, bool) {
	c.active.mu.Lock()
	defer c.active.mu.Unlock()
	d := c.active.done
	running := !c.active.since.IsZero()
	if running && now.After(c.active.since) {
		d += now.Sub(c.active.since)
	}
	return d, running
}

// ActiveDuration returns the time workers ran so far.
func (c *Collector) ActiveDuration() time.Duration {
	d, _ := c.ActiveDurationAt(time.Now())
	return d
}

// SetWaiting marks the start (true) or end (false) of the wait between two
// iterations.
func (c *Collector) SetWaiting(waiting bool) {
	c.active.mu.Lock()
	defer c.active.mu.Unlock()
	if !waiting {
		c.active.waitingSince = time.Time{}
	} else if c.active.waitingSince.IsZero() {
		c.active.waitingSince = time.Now()
	}
}

// WaitingSince returns when the current wait between iterations started.
func (c *Collector) WaitingSince() (time.Time, bool) {
	c.active.mu.Lock()
	defer c.active.mu.Unlock()
	return c.active.waitingSince, !c.active.waitingSince.IsZero()
}

// WorkloadDuration returns the time workers ran over every iteration so
// far (waits between iterations excluded) and whether an iteration ended.
func (c *Collector) WorkloadDuration() (time.Duration, bool) {
	if atomic.LoadInt64(&c.workloadStartUnix) == 0 || atomic.LoadInt64(&c.workloadEndUnix) == 0 {
		return 0, false
	}
	d := c.ActiveDuration()
	return d, d > 0
}

// WorkloadEnd returns the end of the last finished iteration.
func (c *Collector) WorkloadEnd() (time.Time, bool) {
	v := atomic.LoadInt64(&c.workloadEndUnix)
	if v == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, v), true
}

// WorkloadStart returns the recorded workload start time and whether it is set.
func (c *Collector) WorkloadStart() (time.Time, bool) {
	v := atomic.LoadInt64(&c.workloadStartUnix)
	if v == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, v), true
}

// accuracyCounters track how well the workload actually exercises existing data.
// A benchmark that mostly misses records can look fast but is not representative,
// so these counters surface match/miss quality independent of latency.
type accuracyCounters struct {
	findOps        uint64
	findReturned   uint64
	findZero       uint64
	updateOps      uint64
	updateMatched  uint64
	updateModified uint64
	deleteOps      uint64
	deleteDeleted  uint64
	targetExisting uint64
	targetRandom   uint64
}

// RecordFindResult records the number of documents returned by a find operation.
func (c *Collector) RecordFindResult(returned int64) {
	atomic.AddUint64(&c.acc.findOps, 1)
	if returned <= 0 {
		atomic.AddUint64(&c.acc.findZero, 1)
		return
	}
	atomic.AddUint64(&c.acc.findReturned, uint64(returned))
}

// RecordUpdateResult records matched/modified counts for an update operation.
func (c *Collector) RecordUpdateResult(matched, modified int64) {
	atomic.AddUint64(&c.acc.updateOps, 1)
	if matched > 0 {
		atomic.AddUint64(&c.acc.updateMatched, uint64(matched))
	}
	if modified > 0 {
		atomic.AddUint64(&c.acc.updateModified, uint64(modified))
	}
}

// RecordDeleteResult records the number of documents removed by a delete op.
func (c *Collector) RecordDeleteResult(deleted int64) {
	atomic.AddUint64(&c.acc.deleteOps, 1)
	if deleted > 0 {
		atomic.AddUint64(&c.acc.deleteDeleted, uint64(deleted))
	}
}

// RecordTargeting records whether an operation's filter was resolved from a
// known existing record (true) or from a random value (false).
func (c *Collector) RecordTargeting(usedExisting bool) {
	if usedExisting {
		atomic.AddUint64(&c.acc.targetExisting, 1)
		return
	}
	atomic.AddUint64(&c.acc.targetRandom, 1)
}

// AccuracySnapshot exposes the accuracy counters for reporting/tests.
type AccuracySnapshot struct {
	FindOps        uint64
	FindReturned   uint64
	FindZero       uint64
	UpdateOps      uint64
	UpdateMatched  uint64
	UpdateModified uint64
	DeleteOps      uint64
	DeleteDeleted  uint64
	TargetExisting uint64
	TargetRandom   uint64
}

// AccuracyStats returns a snapshot of the current accuracy counters.
func (c *Collector) AccuracyStats() AccuracySnapshot {
	return AccuracySnapshot{
		FindOps:        atomic.LoadUint64(&c.acc.findOps),
		FindReturned:   atomic.LoadUint64(&c.acc.findReturned),
		FindZero:       atomic.LoadUint64(&c.acc.findZero),
		UpdateOps:      atomic.LoadUint64(&c.acc.updateOps),
		UpdateMatched:  atomic.LoadUint64(&c.acc.updateMatched),
		UpdateModified: atomic.LoadUint64(&c.acc.updateModified),
		DeleteOps:      atomic.LoadUint64(&c.acc.deleteOps),
		DeleteDeleted:  atomic.LoadUint64(&c.acc.deleteDeleted),
		TargetExisting: atomic.LoadUint64(&c.acc.targetExisting),
		TargetRandom:   atomic.LoadUint64(&c.acc.targetRandom),
	}
}

func NewCollector() *Collector {
	c := &Collector{
		FindHist:           &LatencyHistogram{Min: math.MaxFloat64},
		InsertHist:         &LatencyHistogram{Min: math.MaxFloat64},
		UpsertHist:         &LatencyHistogram{Min: math.MaxFloat64},
		UpdateHist:         &LatencyHistogram{Min: math.MaxFloat64},
		DeleteHist:         &LatencyHistogram{Min: math.MaxFloat64},
		AggHist:            &LatencyHistogram{Min: math.MaxFloat64},
		TransHist:          &LatencyHistogram{Min: math.MaxFloat64},
		TotalHist:          &LatencyHistogram{Min: math.MaxFloat64},
		IntervalFindHist:   &LatencyHistogram{Min: math.MaxFloat64},
		IntervalInsertHist: &LatencyHistogram{Min: math.MaxFloat64},
		IntervalUpsertHist: &LatencyHistogram{Min: math.MaxFloat64},
		IntervalUpdateHist: &LatencyHistogram{Min: math.MaxFloat64},
		IntervalDeleteHist: &LatencyHistogram{Min: math.MaxFloat64},
		IntervalAggHist:    &LatencyHistogram{Min: math.MaxFloat64},
		IntervalTransHist:  &LatencyHistogram{Min: math.MaxFloat64},
		IntervalTotalHist:  &LatencyHistogram{Min: math.MaxFloat64},
		UIFindHist:         &LatencyHistogram{Min: math.MaxFloat64},
		UIInsertHist:       &LatencyHistogram{Min: math.MaxFloat64},
		UIUpsertHist:       &LatencyHistogram{Min: math.MaxFloat64},
		UIUpdateHist:       &LatencyHistogram{Min: math.MaxFloat64},
		UIDeleteHist:       &LatencyHistogram{Min: math.MaxFloat64},
		UIAggHist:          &LatencyHistogram{Min: math.MaxFloat64},
		UITransHist:        &LatencyHistogram{Min: math.MaxFloat64},
		UITotalHist:        &LatencyHistogram{Min: math.MaxFloat64},
		HeatmapHist:        &LatencyHistogram{Min: math.MaxFloat64},
		heatmap:            NewLatencyHeatmap(0),
		startTime:          time.Now(),
	}
	c.configureInsights(nil)
	return c
}

// CaptureLatencyInterval snapshots the latency accumulated since the last call
// into a new heatmap bucket. Empty windows are skipped so the series only
// contains intervals where work happened. Callers invoke this on their polling
// cadence (e.g. the web UI stats poll), which defines the heatmap resolution.
func (c *Collector) CaptureLatencyInterval() {
	if c == nil || c.HeatmapHist == nil || c.heatmap == nil {
		return
	}
	count, p50, p95, p99, max := c.HeatmapHist.SnapshotAndReset()
	if count == 0 {
		return
	}
	elapsed := time.Since(c.startTime).Seconds()
	if start, ok := c.WorkloadStart(); ok {
		elapsed = time.Since(start).Seconds()
	}
	c.heatmap.Append(LatencyBucket{
		ElapsedSec:      elapsed,
		TimestampUnixMs: time.Now().UnixMilli(),
		Count:           count,
		P50:             p50,
		P95:             p95,
		P99:             p99,
		Max:             max,
	})
}

// CaptureLatencyIntervalEvery snapshots a heatmap bucket only when at least
// minWindow has elapsed since the previous capture. This decouples the heatmap
// window size from the UI polling cadence.
//
// Without this gate the window equals the poll interval (500ms by default), so
// each window holds very few samples; with fewer than ~100 samples the 99th
// percentile collapses onto the single slowest operation in that window, which
// makes the heatmap look far worse than the cumulative p99 (a stray slow
// aggregate dominates a tiny window). A stable ~1s window gives each bucket a
// statistically meaningful sample count.
func (c *Collector) CaptureLatencyIntervalEvery(minWindow time.Duration) {
	if c == nil || c.HeatmapHist == nil || c.heatmap == nil {
		return
	}
	if minWindow <= 0 {
		c.CaptureLatencyInterval()
		return
	}
	now := time.Now().UnixNano()
	last := atomic.LoadInt64(&c.lastHeatmapCapUnix)
	if last != 0 && time.Duration(now-last) < minWindow {
		return
	}
	// CAS guards against two concurrent pollers both snapshotting the window.
	if !atomic.CompareAndSwapInt64(&c.lastHeatmapCapUnix, last, now) {
		return
	}
	c.CaptureLatencyInterval()
}

// LatencyHeatmap returns a copy of the captured latency-over-time series.
func (c *Collector) LatencyHeatmap() []LatencyBucket {
	if c == nil || c.heatmap == nil {
		return nil
	}
	return c.heatmap.Snapshot()
}

func (c *Collector) Track(opType string, duration time.Duration) {
	ms := float64(duration.Nanoseconds()) / 1e6
	if c.ddlLat.on.Load() {
		c.recordDDLLatency(opType, ms, 1, duration)
	}
	c.TotalHist.Record(ms)
	c.IntervalTotalHist.Record(ms)
	c.UITotalHist.Record(ms)
	if c.HeatmapHist != nil {
		c.HeatmapHist.Record(ms)
	}
	switch opType {
	case "find":
		atomic.AddUint64(&c.FindOps, 1)
		c.FindHist.Record(ms)
		c.IntervalFindHist.Record(ms)
		c.UIFindHist.Record(ms)
	case "insert":
		atomic.AddUint64(&c.InsertOps, 1)
		c.InsertHist.Record(ms)
		c.IntervalInsertHist.Record(ms)
		c.UIInsertHist.Record(ms)
	case "upsert":
		atomic.AddUint64(&c.UpsertOps, 1)
		c.UpsertHist.Record(ms)
		c.IntervalUpsertHist.Record(ms)
		c.UIUpsertHist.Record(ms)
	case "update", "updateOne", "updateMany":
		atomic.AddUint64(&c.UpdateOps, 1)
		c.UpdateHist.Record(ms)
		c.IntervalUpdateHist.Record(ms)
		c.UIUpdateHist.Record(ms)
	case "delete", "deleteOne", "deleteMany":
		atomic.AddUint64(&c.DeleteOps, 1)
		c.DeleteHist.Record(ms)
		c.IntervalDeleteHist.Record(ms)
		c.UIDeleteHist.Record(ms)
	case "aggregate":
		atomic.AddUint64(&c.AggOps, 1)
		c.AggHist.Record(ms)
		c.IntervalAggHist.Record(ms)
		c.UIAggHist.Record(ms)
	case "transaction":
		atomic.AddUint64(&c.TransOps, 1)
		c.TransHist.Record(ms)
		c.IntervalTransHist.Record(ms)
		c.UITransHist.Record(ms)
	}
}

func (c *Collector) Add(opType string, count int64, duration time.Duration) {
	ms := float64(duration.Nanoseconds()) / 1e6
	if c.ddlLat.on.Load() {
		c.recordDDLLatency(opType, ms, count, duration)
	}
	c.TotalHist.RecordBatch(ms, count)
	c.IntervalTotalHist.RecordBatch(ms, count)
	c.UITotalHist.RecordBatch(ms, count)
	if c.HeatmapHist != nil {
		c.HeatmapHist.RecordBatch(ms, count)
	}
	switch opType {
	case "find":
		atomic.AddUint64(&c.FindOps, uint64(count))
		c.FindHist.RecordBatch(ms, count)
		c.IntervalFindHist.RecordBatch(ms, count)
		c.UIFindHist.RecordBatch(ms, count)
	case "insert":
		atomic.AddUint64(&c.InsertOps, uint64(count))
		c.InsertHist.RecordBatch(ms, count)
		c.IntervalInsertHist.RecordBatch(ms, count)
		c.UIInsertHist.RecordBatch(ms, count)
	case "upsert":
		atomic.AddUint64(&c.UpsertOps, uint64(count))
		c.UpsertHist.RecordBatch(ms, count)
		c.IntervalUpsertHist.RecordBatch(ms, count)
		c.UIUpsertHist.RecordBatch(ms, count)
	case "update", "updateOne", "updateMany":
		atomic.AddUint64(&c.UpdateOps, uint64(count))
		c.UpdateHist.RecordBatch(ms, count)
		c.IntervalUpdateHist.RecordBatch(ms, count)
		c.UIUpdateHist.RecordBatch(ms, count)
	case "delete", "deleteOne", "deleteMany":
		atomic.AddUint64(&c.DeleteOps, uint64(count))
		c.DeleteHist.RecordBatch(ms, count)
		c.IntervalDeleteHist.RecordBatch(ms, count)
		c.UIDeleteHist.RecordBatch(ms, count)
	case "aggregate":
		atomic.AddUint64(&c.AggOps, uint64(count))
		c.AggHist.RecordBatch(ms, count)
		c.IntervalAggHist.RecordBatch(ms, count)
		c.UIAggHist.RecordBatch(ms, count)
	case "transaction":
		atomic.AddUint64(&c.TransOps, uint64(count))
		c.TransHist.RecordBatch(ms, count)
		c.IntervalTransHist.RecordBatch(ms, count)
		c.UITransHist.RecordBatch(ms, count)
	}
}

func (c *Collector) GetUILatencyTimelineAndReset() map[string]map[string]float64 {
	return map[string]map[string]float64{
		"total":       c.UITotalHist.GetStatsAndReset(),
		"find":        c.UIFindHist.GetStatsAndReset(),
		"insert":      c.UIInsertHist.GetStatsAndReset(),
		"upsert":      c.UIUpsertHist.GetStatsAndReset(),
		"update":      c.UIUpdateHist.GetStatsAndReset(),
		"delete":      c.UIDeleteHist.GetStatsAndReset(),
		"aggregate":   c.UIAggHist.GetStatsAndReset(),
		"transaction": c.UITransHist.GetStatsAndReset(),
	}
}

func (c *Collector) ConfigureInsights(cfg *config.AppConfig) {
	c.configureInsights(cfg)
}

const monitorLayout = " %-7s | %9s | %7s | %7s | %7s | %7s | %7s | %6s | %5s\n"

var monitorTickerFactory = func(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

func (c *Collector) Monitor(done <-chan struct{}, refreshRateSec int, concurrency int, csvEnabled bool, csvAppend bool, csvPath string, silent ...bool) {
	isSilent := false
	if len(silent) > 0 {
		isSilent = silent[0]
	}

	if refreshRateSec <= 0 {
		refreshRateSec = 1 // a zero interval would panic the ticker
	}
	tickerC, stopTicker := monitorTickerFactory(time.Duration(refreshRateSec) * time.Second)
	defer stopTicker()

	// --- CSV EXPORT SETUP ---
	var csvFile *os.File
	var csvWriter *csv.Writer
	if csvEnabled {
		var err error
		needsHeader := true

		if csvAppend {
			// Smart Header Check: If the file exists and has data, skip the header
			if info, e := os.Stat(csvPath); e == nil && info.Size() > 0 {
				needsHeader = false
			}
			// Open in Append mode
			csvFile, err = os.OpenFile(csvPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		} else {
			// Standard overwrite mode
			csvFile, err = os.Create(csvPath)
		}

		if err != nil {
			fmt.Println(logger.RedString("> Warning: Failed to open CSV export file: %v", err))
		} else {
			defer csvFile.Close()
			csvWriter = csv.NewWriter(csvFile)

			if needsHeader {
				csvWriter.Write([]string{
					"Timestamp", "ElapsedSec", "Total_OpsSec",
					"Select_OpsSec", "Insert_OpsSec", "Upsert_OpsSec", "Update_OpsSec", "Delete_OpsSec", "Agg_OpsSec", "Trans_OpsSec",
					"Total_Lat_P99", "Select_Lat_P99", "Insert_Lat_P99", "Upsert_Lat_P99", "Update_Lat_P99", "Delete_Lat_P99", "Agg_Lat_P99", "Trans_Lat_P99",
					"Iteration",
				})
				csvWriter.Flush()
			}

		}
	}

	if !isSilent {
		fmt.Println()
		fmt.Println(logger.GreenString("> Starting Workload..."))
		header := fmt.Sprintf(monitorLayout, "TIME", "TOTAL OPS", "SELECT", "INSERT", "UPSERT", "UPDATE", "DELETE", "AGG", "TRANS")
		fmt.Print(c.outputPrefix(), logger.BoldString("%s", header))
		fmt.Println(c.outputPrefix() + logger.CyanString(" -----------------------------------------------------------------------------------------"))
	} else {
		fmt.Println()
		fmt.Println(logger.CyanString("[Web UI Active] Workload started. CLI output is disabled. Please view live progress in the browser dashboard."))
	}

	startTime := time.Now()

	// Initialize trackers with CURRENT values so we don't carry over previous iterations as a massive spike
	lastFind := atomic.LoadUint64(&c.FindOps)
	lastInsert := atomic.LoadUint64(&c.InsertOps)
	lastUpsert := atomic.LoadUint64(&c.UpsertOps)
	lastUpdate := atomic.LoadUint64(&c.UpdateOps)
	lastDelete := atomic.LoadUint64(&c.DeleteOps)
	lastAgg := atomic.LoadUint64(&c.AggOps)
	lastTrans := atomic.LoadUint64(&c.TransOps)

	for {
		select {
		case <-done:
			return
		case <-tickerC:
			if !isSilent {
				c.printInterval()
			}

			// --- CSV ROW WRITER ---
			if csvWriter != nil {
				elapsed := time.Since(startTime).Seconds()

				// Load current totals safely using the correct struct field names
				currentFind := atomic.LoadUint64(&c.FindOps)
				currentInsert := atomic.LoadUint64(&c.InsertOps)
				currentUpsert := atomic.LoadUint64(&c.UpsertOps)
				currentUpdate := atomic.LoadUint64(&c.UpdateOps)
				currentDelete := atomic.LoadUint64(&c.DeleteOps)
				currentAgg := atomic.LoadUint64(&c.AggOps)
				currentTrans := atomic.LoadUint64(&c.TransOps)

				// Calculate Ops/Sec for this specific window
				rateFind := float64(currentFind-lastFind) / float64(refreshRateSec)
				rateInsert := float64(currentInsert-lastInsert) / float64(refreshRateSec)
				rateUpsert := float64(currentUpsert-lastUpsert) / float64(refreshRateSec)
				rateUpdate := float64(currentUpdate-lastUpdate) / float64(refreshRateSec)
				rateDelete := float64(currentDelete-lastDelete) / float64(refreshRateSec)
				rateAgg := float64(currentAgg-lastAgg) / float64(refreshRateSec)
				rateTrans := float64(currentTrans-lastTrans) / float64(refreshRateSec)
				rateTotal := rateFind + rateInsert + rateUpsert + rateUpdate + rateDelete + rateAgg + rateTrans

				// Fetch cumulative latency stats at this exact point in time
				totLat := c.IntervalTotalHist.GetStatsAndReset()
				fndLat := c.IntervalFindHist.GetStatsAndReset()
				insLat := c.IntervalInsertHist.GetStatsAndReset()
				upsLat := c.IntervalUpsertHist.GetStatsAndReset()
				updLat := c.IntervalUpdateHist.GetStatsAndReset()
				delLat := c.IntervalDeleteHist.GetStatsAndReset()
				aggLat := c.IntervalAggHist.GetStatsAndReset()
				trnLat := c.IntervalTransHist.GetStatsAndReset()

				iter := c.CurrentIteration
				if iter < 1 {
					iter = 1
				}

				csvWriter.Write([]string{
					time.Now().Format(time.RFC3339),
					fmt.Sprintf("%.0f", elapsed),
					fmt.Sprintf("%.2f", rateTotal),
					fmt.Sprintf("%.2f", rateFind),
					fmt.Sprintf("%.2f", rateInsert),
					fmt.Sprintf("%.2f", rateUpsert),
					fmt.Sprintf("%.2f", rateUpdate),
					fmt.Sprintf("%.2f", rateDelete),
					fmt.Sprintf("%.2f", rateAgg),
					fmt.Sprintf("%.2f", rateTrans),
					fmt.Sprintf("%.2f", totLat["p99"]),
					fmt.Sprintf("%.2f", fndLat["p99"]),
					fmt.Sprintf("%.2f", insLat["p99"]),
					fmt.Sprintf("%.2f", upsLat["p99"]),
					fmt.Sprintf("%.2f", updLat["p99"]),
					fmt.Sprintf("%.2f", delLat["p99"]),
					fmt.Sprintf("%.2f", aggLat["p99"]),
					fmt.Sprintf("%.2f", trnLat["p99"]),
					strconv.Itoa(iter),
				})
				csvWriter.Flush()

				// Update 'last' trackers for the next tick
				lastFind = currentFind
				lastInsert = currentInsert
				lastUpsert = currentUpsert
				lastUpdate = currentUpdate
				lastDelete = currentDelete
				lastAgg = currentAgg
				lastTrans = currentTrans
			}
		}
	}
}

func (c *Collector) outputPrefix() string {
	if c.OutputLabel == "" {
		return ""
	}
	return "[" + c.OutputLabel + "]"
}

func (c *Collector) printInterval() {
	cF := atomic.LoadUint64(&c.FindOps)
	cI := atomic.LoadUint64(&c.InsertOps)
	cUP := atomic.LoadUint64(&c.UpsertOps)
	cU := atomic.LoadUint64(&c.UpdateOps)
	cD := atomic.LoadUint64(&c.DeleteOps)
	cA := atomic.LoadUint64(&c.AggOps)
	cT := atomic.LoadUint64(&c.TransOps)

	dF := cF - c.prevFind
	dI := cI - c.prevInsert
	dUP := cUP - c.prevUpsert
	dU := cU - c.prevUpdate
	dD := cD - c.prevDelete
	dA := cA - c.prevAgg
	dT := cT - c.prevTrans

	c.prevFind, c.prevInsert, c.prevUpsert, c.prevUpdate = cF, cI, cUP, cU
	c.prevDelete, c.prevAgg, c.prevTrans = cD, cA, cT

	totalDelta := dF + dI + dUP + dU + dD + dA + dT

	elapsed := time.Since(c.startTime).Truncate(time.Second)
	elapsedStr := fmt.Sprintf("%02d:%02d", int(elapsed.Minutes()), int(elapsed.Seconds())%60)

	totalOpsFormatted := logger.BoldString("%9s", formatInt(int64(totalDelta)))

	fmt.Print(c.outputPrefix())
	fmt.Printf(monitorLayout,
		elapsedStr,
		totalOpsFormatted,
		formatInt(int64(dF)),
		formatInt(int64(dI)),
		formatInt(int64(dUP)),
		formatInt(int64(dU)),
		formatInt(int64(dD)),
		formatInt(int64(dA)),
		formatInt(int64(dT)),
	)
}

func (c *Collector) PrintFinalSummary(duration time.Duration, silent ...bool) {
	isSilent := false
	if len(silent) > 0 {
		isSilent = silent[0]
	}
	// If silent is true, return immediately without printing to CLI
	if isSilent {
		fmt.Printf("\n%s\n\n", logger.CyanString("[Web UI Active] Workload finished (Duration: %.2fs). Final summary is available in the browser dashboard.", duration.Seconds()))
		return
	}
	fO, iO, upO, uO, dO, aO, tO := atomic.LoadUint64(&c.FindOps), atomic.LoadUint64(&c.InsertOps), atomic.LoadUint64(&c.UpsertOps), atomic.LoadUint64(&c.UpdateOps), atomic.LoadUint64(&c.DeleteOps), atomic.LoadUint64(&c.AggOps), atomic.LoadUint64(&c.TransOps)
	totalOps := fO + iO + upO + uO + dO + aO + tO
	seconds := duration.Seconds()

	fmt.Println()
	fmt.Println(logger.GreenString("> Workload Finished."))
	fmt.Println()
	fmt.Println(logger.BoldString("  SUMMARY"))
	fmt.Println(logger.CyanString("  --------------------------------------------------"))
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  Runtime:\t%.2fs\n", seconds)
	fmt.Fprintf(w, "  Total Ops:\t%s\n", formatInt(int64(totalOps)))
	avgRate := 0.0
	if seconds > 0 {
		avgRate = float64(totalOps) / seconds
	}
	fmt.Fprintf(w, "  Avg Rate:\t%s ops/sec\n", logger.BoldString("%s", formatInt(int64(avgRate))))
	w.Flush()

	fmt.Println()
	fmt.Println(logger.BoldString("  LATENCY DISTRIBUTION (ms)"))
	fmt.Println(logger.CyanString("  --------------------------------------------------"))
	const layout = "  %-7s   %10s   %10s   %10s   %10s   %10s"
	fmt.Println(logger.BoldString("%s", fmt.Sprintf(layout, "TYPE", "AVG", "MIN", "MAX", "P95", "P99")))
	printLatencyRow(layout, "SELECT", c.FindHist)
	printLatencyRow(layout, "INSERT", c.InsertHist)
	printLatencyRow(layout, "UPSERT", c.UpsertHist)
	printLatencyRow(layout, "UPDATE", c.UpdateHist)
	printLatencyRow(layout, "DELETE", c.DeleteHist)
	printLatencyRow(layout, "AGG", c.AggHist)
	printLatencyRow(layout, "TRANS", c.TransHist)
	fmt.Println()

	c.printAccuracySummary()
	c.printKeyAgeSummary()
	c.printDDLSummary(os.Stdout)
	c.printDDLLatency(os.Stdout)
}

// printAccuracySummary reports how well the workload targeted existing records.
func (c *Collector) printAccuracySummary() {
	acc := c.AccuracyStats()
	if acc.FindOps == 0 && acc.UpdateOps == 0 && acc.DeleteOps == 0 && acc.TargetExisting == 0 && acc.TargetRandom == 0 {
		return
	}

	fmt.Println(logger.BoldString("  WORKLOAD ACCURACY"))
	fmt.Println(logger.CyanString("  --------------------------------------------------"))
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)

	pct := func(num, den uint64) string {
		if den == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.1f%%", 100*float64(num)/float64(den))
	}

	if acc.TargetExisting+acc.TargetRandom > 0 {
		total := acc.TargetExisting + acc.TargetRandom
		fmt.Fprintf(w, "  Existing-record targeting:\t%s (%s of %s filters)\n",
			pct(acc.TargetExisting, total), formatInt(int64(acc.TargetExisting)), formatInt(int64(total)))
	}
	if acc.FindOps > 0 {
		matched := acc.FindOps - acc.FindZero
		fmt.Fprintf(w, "  Find match rate:\t%s (%s/%s ops returned docs)\n",
			pct(matched, acc.FindOps), formatInt(int64(matched)), formatInt(int64(acc.FindOps)))
		fmt.Fprintf(w, "  Find miss rate:\t%s\n", pct(acc.FindZero, acc.FindOps))
		fmt.Fprintf(w, "  Docs returned (find):\t%s\n", formatInt(int64(acc.FindReturned)))
	}
	if acc.UpdateOps > 0 {
		fmt.Fprintf(w, "  Update match rate:\t%s (%s matched, %s modified, %s ops)\n",
			pct(acc.UpdateMatched, acc.UpdateOps), formatInt(int64(acc.UpdateMatched)),
			formatInt(int64(acc.UpdateModified)), formatInt(int64(acc.UpdateOps)))
	}
	if acc.DeleteOps > 0 {
		fmt.Fprintf(w, "  Delete hit rate:\t%s (%s deleted, %s ops)\n",
			pct(acc.deleteHits(), acc.DeleteOps), formatInt(int64(acc.DeleteDeleted)), formatInt(int64(acc.DeleteOps)))
	}
	w.Flush()
	fmt.Println()
}

// deleteHits caps deleted docs at op count to express a per-op hit rate.
func (a AccuracySnapshot) deleteHits() uint64 {
	if a.DeleteDeleted > a.DeleteOps {
		return a.DeleteOps
	}
	return a.DeleteDeleted
}

func printLatencyRow(layout string, label string, h *LatencyHistogram) {
	if h.Count == 0 {
		fmt.Printf(layout+"\n", label, "-", "-", "-", "-", "-")
		return
	}
	avgMs := h.Sum / float64(h.Count)
	fmt.Printf(layout+"\n", label, formatLatency(avgMs), formatLatency(h.Min), formatLatency(h.Max), formatLatency(h.GetPercentile(95.0)), formatLatency(h.GetPercentile(99.0)))
}

func formatLatency(ms float64) string {
	if ms < 1000.0 {
		return fmt.Sprintf("%.2f ms", ms)
	}
	if ms < 60000.0 {
		return fmt.Sprintf("%.4f s", ms/1000.0)
	}
	return fmt.Sprintf("%.2f m", ms/60000.0)
}

func formatInt(n int64) string {
	in := strconv.FormatInt(n, 10)
	numOfDigits := len(in)
	if n < 0 {
		numOfDigits--
	}
	numOfCommas := (numOfDigits - 1) / 3
	out := make([]byte, len(in)+numOfCommas)
	if n < 0 {
		in, out[0] = in[1:], '-'
	}
	for i, j, k := len(in)-1, len(out)-1, 0; ; i, j = i-1, j-1 {
		out[j] = in[i]
		if i == 0 {
			return string(out)
		}
		if k++; k == 3 {
			j, k = j-1, 0
			out[j] = ','
		}
	}
}

// Helper to get active env vars dynamically
func getOverriddenEnvVars() []string {
	var overrides []string

	// Dynamic: Iterate over all environment variables
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "PLGM_") {
			parts := strings.SplitN(env, "=", 2)
			key := parts[0]

			// Filter out Password entirely
			if key == "PLGM_PASSWORD" {
				continue
			}

			overrides = append(overrides, env)
		}
	}
	sort.Strings(overrides)
	return overrides
}

func PrintConfiguration(appCfg *config.AppConfig, collections []config.CollectionDefinition, version string) {
	fmt.Println()
	fmt.Printf("  %s\n", logger.CyanString("plgm %s", version))
	fmt.Println(logger.CyanString("  --------------------------------------------------"))
	safeURI := appCfg.URI
	u, err := url.Parse(appCfg.URI)
	if err == nil && u.User != nil {
		if p, hasPassword := u.User.Password(); hasPassword {
			safeURI = strings.Replace(appCfg.URI, p, "xxxxxx", 1)
		}
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  Target URI:\t%s\n", safeURI)

	var namespaces []string
	for _, col := range collections {
		namespaces = append(namespaces, fmt.Sprintf("%s.%s", col.DatabaseName, col.Name))
	}
	fmt.Fprintf(w, "  Namespaces:\t%s\n", strings.Join(namespaces, ", "))
	fmt.Fprintf(w, "  Workers:\t%d active\n", appCfg.Concurrency)
	fmt.Fprintf(w, "  Duration:\t%s\n", appCfg.Duration)

	isSingleFile := false
	if appCfg.CollectionsPath != "" {
		info, err := os.Stat(appCfg.CollectionsPath)
		if err == nil && !info.IsDir() {
			isSingleFile = true
		}
	}

	mode := "Custom (default.json excluded)"

	if isSingleFile {
		mode = "Explicit File (Default filtering ignored)"
	} else {
		// Directory or Empty Path Logic
		if appCfg.DefaultWorkload {
			mode = "Default (Only default.json)"
			// Warning: Only show if user explicitly set PLGM_COLLECTIONS_PATH in env
			// This avoids warning users who just run with default config.yaml
			if os.Getenv("PLGM_COLLECTIONS_PATH") != "" {
				mode += " [Warning: Ignoring other files in custom path!]"
			}
		} else {
			if appCfg.CollectionsPath == "" {
				mode = "Custom (No path provided?)"
			}
		}
	}
	fmt.Fprintf(w, "  Workload Mode:\t%s\n", mode)
	if appCfg.DDLEnabled() {
		d := appCfg.DDLWorkload
		every := "every " + d.Interval
		if d.Schedule == config.DDLScheduleCount {
			every = fmt.Sprintf("%d times", d.Count)
		}
		fmt.Fprintf(w, "  DDL Workload:\t%s, %s from +%s to %s before the end (%s, cleanup %v)\n", d.DDLPath, every, d.StartAfter, d.StopBefore, d.Order, d.CleanupEnabled())
	}

	w.Flush()

	overrides := getOverriddenEnvVars()
	if len(overrides) > 0 {
		fmt.Println()
		fmt.Println(logger.BoldString("  ACTIVE OVERRIDES (Env)"))
		for _, o := range overrides {
			fmt.Printf("   -> %s\n", o)
		}
	}

	fmt.Println()
	fmt.Println(logger.BoldString("  WORKLOAD DEFINITION"))
	fmt.Println(logger.CyanString("  --------------------------------------------------"))
	w = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  Distribution:\tSelect (%d%%)\tUpdate (%d%%)\n", appCfg.FindPercent, appCfg.UpdatePercent)
	fmt.Fprintf(w, "  \tInsert (%d%%)\tDelete (%d%%)\n", appCfg.InsertPercent, appCfg.DeletePercent)
	fmt.Fprintf(w, "  \tAgg    (%d%%)\tTrans  (%d%%)\n", appCfg.AggregatePercent, appCfg.TransactionPercent)
	w.Flush()
	fmt.Println()
}

package stats

import (
	"fmt"
	"os"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/logger"
)

// KeyAgeThresholds are the document ages the key-age report counts picks
// above: 30, 90 and 365 days.
var KeyAgeThresholds = [3]time.Duration{30 * 24 * time.Hour, 90 * 24 * time.Hour, 365 * 24 * time.Hour}

// keyAgeCounters counts the sequence keys that finds, updates and deletes
// picked, by the age of their document.
type keyAgeCounters struct {
	total uint64
	over  [len(KeyAgeThresholds)]uint64
}

// KeyAgeSnapshot is how many sequence keys were picked and how many of them
// belonged to documents older than each of KeyAgeThresholds.
type KeyAgeSnapshot struct {
	Total uint64
	Over  [len(KeyAgeThresholds)]uint64
}

// Share is the fraction of picks older than KeyAgeThresholds[i].
func (s KeyAgeSnapshot) Share(i int) float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Over[i]) / float64(s.Total)
}

// ThresholdLabel is KeyAgeThresholds[i] in days, as "30 days".
func ThresholdLabel(i int) string {
	return fmt.Sprintf("%d days", int(KeyAgeThresholds[i].Hours()/24))
}

// RecordKeyAge counts one picked sequence key whose document is age old.
func (c *Collector) RecordKeyAge(age time.Duration) {
	if c == nil {
		return
	}
	atomic.AddUint64(&c.keyAges.total, 1)
	for i, t := range KeyAgeThresholds {
		if age > t {
			atomic.AddUint64(&c.keyAges.over[i], 1)
		}
	}
}

// KeyAges returns the key-age counts so far.
func (c *Collector) KeyAges() KeyAgeSnapshot {
	if c == nil {
		return KeyAgeSnapshot{}
	}
	s := KeyAgeSnapshot{Total: atomic.LoadUint64(&c.keyAges.total)}
	for i := range s.Over {
		s.Over[i] = atomic.LoadUint64(&c.keyAges.over[i])
	}
	return s
}

func (c *Collector) printKeyAgeSummary() {
	s := c.KeyAges()
	if s.Total == 0 {
		return
	}
	fmt.Println(logger.BoldString("  KEY AGE (sequence keys picked by finds, updates, deletes)"))
	fmt.Println(logger.CyanString("  --------------------------------------------------"))
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  Keys picked:\t%s\n", formatInt(int64(s.Total)))
	for i := range KeyAgeThresholds {
		fmt.Fprintf(w, "  Older than %s:\t%.1f%% (%s)\n", ThresholdLabel(i), 100*s.Share(i), formatInt(int64(s.Over[i])))
	}
	w.Flush()
	fmt.Println()
}

// KeyAgeView is the JSON form of the key-age counts, for the dashboard and
// stored runs.
type KeyAgeView struct {
	Picked uint64         `json:"picked"`
	Older  []KeyAgeBucket `json:"older"`
}

// KeyAgeBucket is how many picked keys were older than Days days.
type KeyAgeBucket struct {
	Days  int     `json:"days"`
	Count uint64  `json:"count"`
	Share float64 `json:"share"`
}

// View returns the snapshot as a KeyAgeView, nil when no key was picked.
func (s KeyAgeSnapshot) View() *KeyAgeView {
	if s.Total == 0 {
		return nil
	}
	v := &KeyAgeView{Picked: s.Total}
	for i, t := range KeyAgeThresholds {
		v.Older = append(v.Older, KeyAgeBucket{Days: int(t.Hours() / 24), Count: s.Over[i], Share: s.Share(i)})
	}
	return v
}

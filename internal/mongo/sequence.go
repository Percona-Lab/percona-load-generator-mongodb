package mongo

import (
	"context"
	"fmt"
	"log"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/accesspattern"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// keySequence is a collection's insertion-ordered integer key
// (config.SequenceConfig). Inserts take the next key, shared across
// workers; finds, updates and deletes pick a key in [lo, highest
// acknowledged key] by the access pattern, so they reach every document
// without holding any of them in memory.
type keySequence struct {
	field     string
	dateField string
	lo        int64        // lowest key at run start (1 for an empty collection)
	next      atomic.Int64 // last allocated key
	acked     atomic.Int64 // highest key whose insert was acknowledged
	// ages estimates the age of a key for the key-age report; nil when the
	// collection has no dateField or its dates could not be read.
	ages  *keyAgeModel
	onAge func(time.Duration)
	// noDates warns once when a duration recent window meets a sequence
	// whose dates are unknown.
	noDates sync.Once
	ns      string
}

// newKeySequence starts a sequence whose existing keys are lo..hi (hi 0:
// none).
func newKeySequence(cfg config.SequenceConfig, lo, hi int64) *keySequence {
	if hi <= 0 || lo <= 0 || lo > hi {
		lo, hi = 1, max(hi, 0)
	}
	s := &keySequence{field: cfg.Field, dateField: cfg.DateField, lo: lo}
	s.next.Store(hi)
	s.acked.Store(hi)
	return s
}

// stamp gives doc the next key and, with a dateField, the insert time.
func (s *keySequence) stamp(doc map[string]interface{}, now time.Time) {
	if s == nil || doc == nil {
		return
	}
	doc[s.field] = s.next.Add(1)
	if s.dateField != "" {
		doc[s.dateField] = now
	}
}

// ack records that doc's insert was acknowledged. Keys below the highest
// acknowledged one may still be in flight or have failed: a pick of one of
// them misses, as a pick of a deleted key does.
func (s *keySequence) ack(doc map[string]interface{}) {
	if s == nil || doc == nil {
		return
	}
	k, ok := integerKey(doc[s.field])
	if !ok {
		return
	}
	for {
		cur := s.acked.Load()
		if k <= cur || s.acked.CompareAndSwap(cur, k) {
			return
		}
	}
}

// pick returns a key in [lo, highest acknowledged key] chosen by sel, whose
// index 0 is the oldest key.
func (s *keySequence) pick(sel accesspattern.Selector, rng *rand.Rand) (int64, bool) {
	if s == nil || rng == nil {
		return 0, false
	}
	hi := s.acked.Load()
	if hi < s.lo {
		return 0, false
	}
	n := int(hi - s.lo + 1)
	var now time.Time
	if s.ages != nil {
		now = time.Now()
	}
	var idx int
	if rs, ok := sel.(accesspattern.RecentSelector); ok && rs.Window() > 0 {
		if s.ages != nil {
			idx = rs.IndexRecent(n, s.ages.recentKeys(s.lo, hi, now, rs.Window()), rng)
		} else {
			s.noDates.Do(func() {
				log.Printf("[AccessPattern] %s: the recent window is a duration but the dates of the keys are unknown (no sequence dateField, or its dates could not be read); keys are picked uniformly", s.ns)
			})
			idx = rng.Intn(n)
		}
	} else if sel != nil {
		idx = sel.Index(n, rng)
	}
	if sel == nil || idx < 0 || idx >= n {
		idx = rng.Intn(n)
	}
	k := s.lo + int64(idx)
	if s.ages != nil && s.onAge != nil {
		s.onAge(s.ages.age(k, now))
	}
	return k, true
}

// recentKeys is how many of the keys lo..hi are at most window old at now:
// the keys from the first one dated after now-window. Keys above the
// model's hi were inserted during the run and are recent. At least 1.
func (m *keyAgeModel) recentKeys(lo, hi int64, now time.Time, window time.Duration) int {
	n := int(hi - lo + 1)
	cutoff := now.Add(-window)
	first := m.hi + 1
	switch {
	case !cutoff.After(m.loDate):
		first = lo
	case cutoff.After(m.hiDate):
	default:
		span := m.hiDate.Sub(m.loDate)
		frac := float64(cutoff.Sub(m.loDate)) / float64(span)
		first = m.lo + int64(math.Ceil(frac*float64(m.hi-m.lo)))
	}
	if first < lo {
		first = lo
	}
	return min(max(int(hi-first+1), 1), n)
}

// keyAgeModel maps a key to the age of its document: keys lo..hi existed at
// run start with dates interpolated linearly between the dates of lo and hi
// (seeding spreads them evenly), and later keys were inserted during the run.
type keyAgeModel struct {
	lo, hi         int64
	loDate, hiDate time.Time
}

func (m *keyAgeModel) age(k int64, now time.Time) time.Duration {
	if k > m.hi {
		return 0
	}
	d := m.hiDate
	if m.hi > m.lo && k < m.hi {
		frac := float64(k-m.lo) / float64(m.hi-m.lo)
		d = m.loDate.Add(time.Duration(frac * float64(m.hiDate.Sub(m.loDate))))
	}
	if a := now.Sub(d); a > 0 {
		return a
	}
	return 0
}

func integerKey(v interface{}) (int64, bool) {
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int32:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		if t == float64(int64(t)) {
			return int64(t), true
		}
	}
	return 0, false
}

func dateValue(v interface{}) (time.Time, bool) {
	switch t := v.(type) {
	case bson.DateTime:
		return t.Time(), true
	case time.Time:
		return t, true
	}
	return time.Time{}, false
}

// sequenceFieldPath is fieldPath without its operator segments, so a
// placeholder under {"seq": {"$gte": ...}} is recognized as the seq field.
func sequenceFieldPath(fieldPath string) string {
	parts := strings.Split(fieldPath, ".")
	kept := parts[:0]
	for _, p := range parts {
		if !strings.HasPrefix(p, "$") {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ".")
}

// isSequencePlaceholder reports whether placeholder asks for a key value.
func isSequencePlaceholder(placeholder string) bool {
	switch placeholder {
	case "<int>", "<long>", config.GeneratedValue:
		return true
	}
	return false
}

// boundaryKeyDoc returns the document with the lowest (dir 1) or highest
// (dir -1) key, with only the key and date fields.
func boundaryKeyDoc(ctx context.Context, coll *mongo.Collection, seq config.SequenceConfig, dir int) (bson.M, error) {
	proj := bson.M{seq.Field: 1}
	if seq.DateField != "" {
		proj[seq.DateField] = 1
	}
	opts := options.FindOne().SetSort(bson.D{{Key: seq.Field, Value: dir}}).SetProjection(proj)
	var doc bson.M
	err := coll.FindOne(ctx, bson.M{seq.Field: bson.M{"$type": "number"}}, opts).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	return doc, err
}

// highestKey is the highest key of seq in coll, 0 when it has none.
func highestKey(ctx context.Context, coll *mongo.Collection, seq config.SequenceConfig) (int64, error) {
	doc, err := boundaryKeyDoc(ctx, coll, seq, -1)
	if err != nil || doc == nil {
		return 0, err
	}
	k, _ := integerKey(doc[seq.Field])
	return k, nil
}

// keyRangeReadTimeout bounds the reads of a sequence's lowest and highest
// key at run start; with the key index they take milliseconds.
var keyRangeReadTimeout = 2 * time.Minute

// initKeySequences reads the key range (and its dates) of every collection
// with a sequence and registers it in pool. onAge receives the age of each
// picked key. It fails when a range cannot be read: starting from key 1
// instead would send finds to the oldest documents only and give inserts
// keys that already exist.
func initKeySequences(ctx context.Context, db *mongo.Database, cols []config.CollectionDefinition, pool *RecordPool, onAge func(time.Duration)) error {
	if pool == nil || db == nil {
		return nil
	}
	for _, col := range cols {
		if col.Sequence == nil {
			continue
		}
		ns := collectionNamespace(db, col)
		coll := getCollectionHandle(db, col)
		readCtx, cancel := context.WithTimeout(ctx, keyRangeReadTimeout)
		loDoc, err := boundaryKeyDoc(readCtx, coll, *col.Sequence, 1)
		var hiDoc bson.M
		if err == nil {
			hiDoc, err = boundaryKeyDoc(readCtx, coll, *col.Sequence, -1)
		}
		cancel()
		if err != nil {
			return fmt.Errorf("read the key range of %s: %w (the run sorts on the %q field; make sure it has an index)", ns, err, col.Sequence.Field)
		}
		lo, hi, err := keyRange(loDoc, hiDoc, col.Sequence.Field)
		if err != nil {
			return fmt.Errorf("key range of %s: %w", ns, err)
		}
		seq := newKeySequence(*col.Sequence, lo, hi)
		seq.ns = ns
		if col.Sequence.DateField != "" && hi > 0 {
			loDate, okLo := dateValue(loDoc[col.Sequence.DateField])
			hiDate, okHi := dateValue(hiDoc[col.Sequence.DateField])
			if okLo && okHi {
				seq.ages = &keyAgeModel{lo: seq.lo, hi: hi, loDate: loDate, hiDate: hiDate}
				seq.onAge = onAge
			}
		}
		pool.SetSequence(ns, seq)
		log.Printf("[Sequence] %s: key %q, existing keys %d..%d; inserts continue at %d", ns, col.Sequence.Field, seq.lo, hi, hi+1)
	}
	return nil
}

// warnRecentWindowWithoutDates logs each collection whose records the
// recent pattern's duration window cannot date (no sequence dateField):
// those are picked uniformly.
func warnRecentWindowWithoutDates(sel accesspattern.Selector, db *mongo.Database, cols []config.CollectionDefinition) {
	rs, ok := sel.(accesspattern.RecentSelector)
	if !ok || rs.Window() <= 0 {
		return
	}
	for _, col := range cols {
		if col.Sequence == nil || col.Sequence.DateField == "" {
			log.Printf("[AccessPattern] %s has no sequence with a dateField: the recent window is a duration and cannot be dated there, so its finds, updates and deletes pick records uniformly (give the window as a key count or a percent instead)", collectionNamespace(db, col))
		}
	}
}

// keyRange is the lowest and highest key of the boundary documents (both nil
// for a collection without keys). A key that is not a positive integer
// fails: the range would be wrong.
func keyRange(loDoc, hiDoc bson.M, field string) (int64, int64, error) {
	if loDoc == nil && hiDoc == nil {
		return 0, 0, nil
	}
	lo, okLo := integerKey(loDoc[field])
	hi, okHi := integerKey(hiDoc[field])
	if !okLo || !okHi || lo < 1 || hi < lo {
		return 0, 0, fmt.Errorf("the %q values range from %v to %v; a sequence key must be a positive integer", field, loDoc[field], hiDoc[field])
	}
	return lo, hi, nil
}

// seededKeyDate is the date of the index-th of count seeded documents:
// evenly spread over window, ending at start.
func seededKeyDate(start time.Time, window time.Duration, index, count int) time.Time {
	if count <= 1 || index >= count-1 {
		return start.Truncate(time.Millisecond)
	}
	back := time.Duration(float64(window) * float64(count-1-index) / float64(count-1))
	return start.Add(-back).Truncate(time.Millisecond)
}

// parseRelativeNow parses "<now>", "<now-7d>", "<now+1h>"...: the wall-clock
// time shifted by a number of s, m, h, d (days), w (weeks) or y (365 days),
// or by a Go duration such as "1h30m".
func parseRelativeNow(placeholder string) (time.Time, bool) {
	if !strings.HasPrefix(placeholder, "<now") || !strings.HasSuffix(placeholder, ">") {
		return time.Time{}, false
	}
	expr := strings.TrimSpace(placeholder[len("<now") : len(placeholder)-1])
	now := time.Now()
	if expr == "" {
		return now, true
	}
	sign := time.Duration(1)
	switch expr[0] {
	case '-':
		sign = -1
	case '+':
	default:
		return time.Time{}, false
	}
	d, ok := parseRelativeDuration(strings.TrimSpace(expr[1:]))
	if !ok {
		return time.Time{}, false
	}
	return now.Add(sign * d), true
}

func parseRelativeDuration(s string) (time.Duration, bool) {
	if s == "" {
		return 0, false
	}
	unit := map[byte]time.Duration{'d': 24 * time.Hour, 'w': 7 * 24 * time.Hour, 'y': 365 * 24 * time.Hour}[s[len(s)-1]]
	if unit > 0 {
		num := s[:len(s)-1]
		if num == "" || strings.IndexFunc(num, func(r rune) bool { return !unicode.IsDigit(r) && r != '.' }) >= 0 {
			return 0, false
		}
		n, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return 0, false
		}
		return time.Duration(n * float64(unit)), true
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

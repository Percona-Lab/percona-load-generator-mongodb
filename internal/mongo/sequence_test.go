package mongo

import (
	"context"
	"math"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/accesspattern"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func sequenceCollection() config.CollectionDefinition {
	return config.CollectionDefinition{
		DatabaseName: "db", Name: "events",
		Fields: map[string]config.CollectionField{
			"seq":        {Type: "long"},
			"created_at": {Type: "date"},
			"name":       {Type: "string"},
		},
		Sequence: &config.SequenceConfig{Field: "seq", DateField: "created_at", DateWindowSeconds: 3 * 365 * 86400},
	}
}

func mustSelector(t *testing.T, kind string) accesspattern.Selector {
	t.Helper()
	sel, err := accesspattern.Compile(accesspattern.Config{Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	return sel
}

func TestKeySequenceStampAckPick(t *testing.T) {
	seq := newKeySequence(*sequenceCollection().Sequence, 1, 100)
	now := time.Now()
	doc := map[string]interface{}{"name": "x"}
	seq.stamp(doc, now)
	if doc["seq"] != int64(101) || doc["created_at"] != now {
		t.Fatalf("stamped doc = %v, want seq 101 and created_at now", doc)
	}
	rng := rand.New(rand.NewSource(1))
	sel := mustSelector(t, "uniform")
	// Not acknowledged yet: picks stay within the existing keys.
	for i := 0; i < 1000; i++ {
		if k, ok := seq.pick(sel, rng); !ok || k < 1 || k > 100 {
			t.Fatalf("pick = %d, %v; want 1..100", k, ok)
		}
	}
	seq.ack(doc)
	seq.ack(map[string]interface{}{"seq": int64(50)}) // a late, lower ack keeps the max
	if got := seq.acked.Load(); got != 101 {
		t.Fatalf("acked = %d, want 101", got)
	}
}

func TestKeySequenceConcurrentStampsAreUnique(t *testing.T) {
	seq := newKeySequence(config.SequenceConfig{Field: "k"}, 0, 0)
	const workers, each = 8, 500
	var mu sync.Mutex
	seen := make(map[int64]bool)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				doc := map[string]interface{}{}
				seq.stamp(doc, time.Now())
				seq.ack(doc)
				mu.Lock()
				seen[doc["k"].(int64)] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != workers*each || seq.acked.Load() != workers*each {
		t.Fatalf("unique keys = %d, acked = %d, want %d", len(seen), seq.acked.Load(), workers*each)
	}
	for k := int64(1); k <= workers*each; k++ {
		if !seen[k] {
			t.Fatalf("key %d never allocated", k)
		}
	}
}

func TestKeySequenceEmptyCollectionNoPick(t *testing.T) {
	seq := newKeySequence(config.SequenceConfig{Field: "k"}, 0, 0)
	if _, ok := seq.pick(mustSelector(t, "latest"), rand.New(rand.NewSource(1))); ok {
		t.Fatal("pick on an empty sequence succeeded")
	}
	doc := map[string]interface{}{}
	seq.stamp(doc, time.Now())
	if doc["k"] != int64(1) {
		t.Fatalf("first key of an empty collection = %v, want 1", doc["k"])
	}
}

// The latest pattern puts most picks on the newest keys and keeps a tail
// on the history; uniform spreads them over the whole range.
func TestKeySequencePickLatestVersusUniform(t *testing.T) {
	const n, draws = 1_000_000, 100_000
	seq := newKeySequence(config.SequenceConfig{Field: "k"}, 1, n)
	rng := rand.New(rand.NewSource(3))
	newestShare := func(sel accesspattern.Selector) (float64, float64) {
		newest, oldestHalf := 0, 0
		for i := 0; i < draws; i++ {
			k, _ := seq.pick(sel, rng)
			if k > n-n/100 {
				newest++
			}
			if k <= n/2 {
				oldestHalf++
			}
		}
		return float64(newest) / draws, float64(oldestHalf) / draws
	}
	if newest, old := newestShare(mustSelector(t, "latest")); newest < 0.5 || old <= 0 || old > 0.1 {
		t.Fatalf("latest: newest 1%% share %.3f, oldest half %.3f", newest, old)
	}
	if newest, old := newestShare(mustSelector(t, "uniform")); newest > 0.02 || old < 0.47 || old > 0.53 {
		t.Fatalf("uniform: newest 1%% share %.3f, oldest half %.3f", newest, old)
	}
}

func TestKeyAgeModelAndReport(t *testing.T) {
	now := time.Now()
	m := &keyAgeModel{lo: 1, hi: 1001, loDate: now.Add(-1000 * time.Hour), hiDate: now}
	cases := map[int64]time.Duration{1: 1000 * time.Hour, 501: 500 * time.Hour, 1001: 0, 5000: 0}
	for k, want := range cases {
		if got := m.age(k, now); (got - want).Abs() > time.Second {
			t.Fatalf("age(%d) = %v, want %v", k, got, want)
		}
	}
	seq := newKeySequence(config.SequenceConfig{Field: "k"}, 1, 1001)
	seq.ages = m
	var ages []time.Duration
	seq.onAge = func(a time.Duration) { ages = append(ages, a) }
	seq.pick(mustSelector(t, "uniform"), rand.New(rand.NewSource(1)))
	if len(ages) != 1 {
		t.Fatalf("onAge called %d times, want 1", len(ages))
	}
}

func TestSequencePlaceholdersPickKeys(t *testing.T) {
	col := sequenceCollection()
	ns := "db.events"
	pool := NewRecordPool(10)
	pool.SetSelector(mustSelector(t, "uniform"))
	pool.SetSequence(ns, newKeySequence(*col.Sequence, 1, 1000))
	rng := rand.New(rand.NewSource(5))

	filter := map[string]interface{}{"seq": "<int>", "name": "<string>"}
	if !processRecursiveForCollection(filter, rng, pool, col, ns, 0) {
		t.Fatal("a picked key does not count as targeting an existing record")
	}
	if k, ok := filter["seq"].(int64); !ok || k < 1 || k > 1000 {
		t.Fatalf("seq = %#v, want an int64 key in 1..1000", filter["seq"])
	}
	if _, ok := filter["name"].(string); !ok {
		t.Fatalf("name = %#v, want a random string", filter["name"])
	}

	ranged := map[string]interface{}{"seq": map[string]interface{}{"$gte": "<generated>"}}
	processRecursiveForCollection(ranged, rng, pool, col, ns, 0)
	if k, ok := ranged["seq"].(map[string]interface{})["$gte"].(int64); !ok || k < 1 || k > 1000 {
		t.Fatalf("seq.$gte = %#v, want a key", ranged["seq"])
	}

	// Another namespace has no sequence: <int> stays a random int.
	other := map[string]interface{}{"seq": "<int>"}
	processRecursiveForCollection(other, rng, pool, col, "db.other", 0)
	if _, ok := other["seq"].(int); !ok {
		t.Fatalf("seq without a sequence = %#v, want a random int", other["seq"])
	}
}

func TestPoolStampsAndAcksSequence(t *testing.T) {
	col := sequenceCollection()
	ns := collectionNamespace(nil, col)
	pool := NewRecordPool(10)
	pool.SetSequence(ns, newKeySequence(*col.Sequence, 1, 10))
	docs := []interface{}{map[string]interface{}{}, map[string]interface{}{}}
	pool.stampSequence(ns, docs...)
	if docs[0].(map[string]interface{})["seq"] != int64(11) || docs[1].(map[string]interface{})["seq"] != int64(12) {
		t.Fatalf("stamped = %v", docs)
	}
	if _, ok := docs[1].(map[string]interface{})["created_at"].(time.Time); !ok {
		t.Fatalf("created_at not stamped: %v", docs[1])
	}
	registerInsertedDocuments(pool, nil, col, docs)
	if seq, _ := pool.sequence(ns); seq.acked.Load() != 12 {
		t.Fatalf("acked = %d after the insert, want 12", seq.acked.Load())
	}
	// A pool without a sequence leaves documents alone.
	plain := map[string]interface{}{}
	pool.stampSequence("db.other", plain)
	if len(plain) != 0 {
		t.Fatalf("doc stamped without a sequence: %v", plain)
	}
}

func TestSeedingWritesSequenceKeysAndDates(t *testing.T) {
	col := sequenceCollection()
	var docs []map[string]interface{}
	var mu sync.Mutex
	before := time.Now()
	err := insertRandomDocumentsFrom(context.Background(), col, 101, &config.AppConfig{SeedBatchSize: 10, SeedConcurrency: 3}, 0, func(ctx context.Context, batch []interface{}) error {
		mu.Lock()
		defer mu.Unlock()
		for _, d := range batch {
			docs = append(docs, d.(map[string]interface{}))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	window := col.Sequence.DateWindow()
	byKey := make(map[int64]time.Time, len(docs))
	for _, d := range docs {
		byKey[d["seq"].(int64)] = d["created_at"].(time.Time)
	}
	if len(byKey) != 101 {
		t.Fatalf("distinct keys = %d, want 101", len(byKey))
	}
	for k := int64(1); k <= 101; k++ {
		if _, ok := byKey[k]; !ok {
			t.Fatalf("key %d missing", k)
		}
		if k > 1 && !byKey[k].After(byKey[k-1]) {
			t.Fatalf("date of key %d (%v) not after key %d (%v)", k, byKey[k], k-1, byKey[k-1])
		}
	}
	if first := byKey[1]; first.Before(before.Add(-window-time.Second)) || first.After(after.Add(-window)) {
		t.Fatalf("key 1 date %v, want about %v before now", first, window)
	}
	if last := byKey[101]; last.Before(before.Add(-time.Second)) || last.After(after) {
		t.Fatalf("key 101 date %v, want the seed start", last)
	}
	if mid := byKey[51]; (before.Sub(mid) - window/2).Abs() > time.Minute {
		t.Fatalf("key 51 date %v, want half the window back", mid)
	}

	// Seeding a collection that already has keys continues after them.
	var cont []int64
	err = insertRandomDocumentsFrom(context.Background(), col, 3, &config.AppConfig{}, 500, func(ctx context.Context, batch []interface{}) error {
		for _, d := range batch {
			cont = append(cont, d.(map[string]interface{})["seq"].(int64))
		}
		return nil
	})
	if err != nil || len(cont) != 3 || cont[0] != 501 || cont[2] != 503 {
		t.Fatalf("continued keys = %v, %v; want 501..503", cont, err)
	}
}

func TestFallbackQueriesUseSequenceKey(t *testing.T) {
	col := sequenceCollection()
	rng := rand.New(rand.NewSource(1))
	noUpdate := func(config.CollectionDefinition, *config.AppConfig, *rand.Rand) map[string]interface{} {
		return map[string]interface{}{"$set": map[string]interface{}{"name": "x"}}
	}
	for _, op := range []string{"find", "updateOne", "deleteOne"} {
		q, ok := generateFallbackQueryWith(op, col, rng, "_id", &config.AppConfig{}, noUpdate)
		if !ok || q.Filter["seq"] != "<int>" || len(q.Filter) != 1 {
			t.Fatalf("%s fallback = %v, %v; want a filter on the sequence key", op, q.Filter, ok)
		}
	}
	plain := col
	plain.Sequence = nil
	if _, ok := generateFallbackQueryWith("find", plain, rng, "_id", &config.AppConfig{}, noUpdate); ok {
		t.Fatal("find fallback without a sequence")
	}
	if fastPathAllowed(col) {
		t.Fatal("fast path allowed on a sequence collection")
	}
}

func TestParseRelativeNow(t *testing.T) {
	now := time.Now()
	cases := map[string]time.Duration{
		"<now>":       0,
		"<now-7d>":    -7 * 24 * time.Hour,
		"<now+1h>":    time.Hour,
		"<now-30m>":   -30 * time.Minute,
		"<now-2w>":    -14 * 24 * time.Hour,
		"<now-1y>":    -365 * 24 * time.Hour,
		"<now-1.5d>":  -36 * time.Hour,
		"<now-1h30m>": -90 * time.Minute,
	}
	for in, want := range cases {
		got, ok := parseRelativeNow(in)
		if !ok || (got.Sub(now)-want).Abs() > 5*time.Second {
			t.Fatalf("parseRelativeNow(%q) = %v, %v; want now%+v", in, got, ok, want)
		}
	}
	for _, bad := range []string{"<int>", "<now7d>", "<now-d>", "<now-7x>", "<now-->", "<nowish>", "now-7d"} {
		if _, ok := parseRelativeNow(bad); ok {
			t.Fatalf("parseRelativeNow(%q) accepted", bad)
		}
	}
	filter := map[string]interface{}{"created_at": map[string]interface{}{"$gte": "<now-7d>"}}
	processRecursive(filter, rand.New(rand.NewSource(1)))
	got, ok := filter["created_at"].(map[string]interface{})["$gte"].(time.Time)
	if !ok || (now.Add(-7*24*time.Hour).Sub(got)).Abs() > 5*time.Second {
		t.Fatalf("filter = %v, want $gte about 7 days ago", filter)
	}
}

func TestSeededKeyDate(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := 100 * time.Hour
	if got := seededKeyDate(start, w, 0, 101); !got.Equal(start.Add(-w)) {
		t.Fatalf("first = %v", got)
	}
	if got := seededKeyDate(start, w, 100, 101); !got.Equal(start) {
		t.Fatalf("last = %v", got)
	}
	if got := seededKeyDate(start, w, 0, 1); !got.Equal(start) {
		t.Fatalf("single = %v", got)
	}
}

func TestKeyRangeRejectsBadKeys(t *testing.T) {
	if lo, hi, err := keyRange(nil, nil, "k"); err != nil || lo != 0 || hi != 0 {
		t.Fatalf("empty collection = %d..%d, %v", lo, hi, err)
	}
	if lo, hi, err := keyRange(bson.M{"k": int32(3)}, bson.M{"k": int64(9)}, "k"); err != nil || lo != 3 || hi != 9 {
		t.Fatalf("range = %d..%d, %v; want 3..9", lo, hi, err)
	}
	for name, docs := range map[string][2]bson.M{
		"fraction": {{"k": 1.5}, {"k": int64(9)}},
		"zero":     {{"k": int64(0)}, {"k": int64(9)}},
		"negative": {{"k": int64(-4)}, {"k": int64(9)}},
		"missing":  {{"k": int64(1)}, nil},
	} {
		if _, _, err := keyRange(docs[0], docs[1], "k"); err == nil {
			t.Fatalf("%s: accepted %v", name, docs)
		}
	}
}

func TestWithSequenceIndex(t *testing.T) {
	col := sequenceCollection()
	got := withSequenceIndex(col)
	if len(got) != 1 || got[0].Keys[0].Field != "seq" || got[0].Keys[0].Value != int32(1) {
		t.Fatalf("indexes = %+v, want an added {seq: 1}", got)
	}
	if len(col.Indexes) != 0 {
		t.Fatal("the collection's own indexes were changed")
	}
	// A declared index that starts with the key is enough (compound, descending).
	col.Indexes = []config.IndexDefinition{{Keys: config.IndexKeys{{Field: "seq", Value: int32(-1)}, {Field: "name", Value: int32(1)}}}}
	if got := withSequenceIndex(col); len(got) != 1 {
		t.Fatalf("indexes = %+v, want the declared one only", got)
	}
	// Hashed, sparse, or partial indexes cannot serve the sort on every key.
	for _, idx := range []config.IndexDefinition{
		{Keys: config.IndexKeys{{Field: "seq", Value: "hashed"}}},
		{Keys: config.IndexKeys{{Field: "seq", Value: int32(1)}}, Sparse: true},
	} {
		col.Indexes = []config.IndexDefinition{idx}
		if got := withSequenceIndex(col); len(got) != 2 {
			t.Fatalf("indexes = %+v, want {seq: 1} added next to %+v", got, idx)
		}
	}
	plain := sequenceCollection()
	plain.Sequence = nil
	if got := withSequenceIndex(plain); len(got) != 0 {
		t.Fatalf("indexes without a sequence = %+v", got)
	}
}

// Issue #6 acceptance: keys spread over 3 years, a 30-day window with 95%
// (or 80%) of the traffic and uniform history gives about 5% (20%) of picks
// older than 30 days and 5% × 67% older than 365 days.
func TestKeySequencePickRecentWindowShares(t *testing.T) {
	const n, draws = 4_000_000, 200_000
	now := time.Now()
	window := 94608000 * time.Second
	for _, tc := range []struct {
		traffic              float64
		over30, over365, tol float64
	}{{95, 0.05, 0.05 * 2 / 3, 0.006}, {80, 0.20, 0.20 * 2 / 3, 0.01}, {99, 0.01, 0.01 * 2 / 3, 0.003}} {
		seq := newKeySequence(config.SequenceConfig{Field: "k", DateField: "d"}, 1, n)
		seq.ages = &keyAgeModel{lo: 1, hi: n, loDate: now.Add(-window), hiDate: now}
		var over30, over365 int
		seq.onAge = func(a time.Duration) {
			if a > 30*24*time.Hour {
				over30++
			}
			if a > 365*24*time.Hour {
				over365++
			}
		}
		sel, err := accesspattern.Compile(accesspattern.Config{Kind: "recent", RecentWindow: "30d", RecentTrafficPercent: tc.traffic})
		if err != nil {
			t.Fatal(err)
		}
		rng := rand.New(rand.NewSource(5))
		for i := 0; i < draws; i++ {
			seq.pick(sel, rng)
		}
		s30, s365 := float64(over30)/draws, float64(over365)/draws
		if math.Abs(s30-tc.over30) > tc.tol || math.Abs(s365-tc.over365) > tc.tol {
			t.Fatalf("recent %g%%: older than 30 days %.4f (want %.4f), older than 365 days %.4f (want %.4f)", tc.traffic, s30, tc.over30, s365, tc.over365)
		}
	}
}

func TestKeyAgeModelRecentKeys(t *testing.T) {
	now := time.Now()
	m := &keyAgeModel{lo: 1, hi: 1001, loDate: now.Add(-1000 * time.Hour), hiDate: now.Add(-100 * time.Hour)}
	cases := []struct {
		hi     int64
		window time.Duration
		want   int
	}{
		{1001, 2000 * time.Hour, 1001}, // the whole range
		{1001, 550 * time.Hour, 501},   // keys 501..1001 (dated 550..100 h ago)
		{1001, 50 * time.Hour, 1},      // nothing that recent: the newest key
		{1101, 50 * time.Hour, 100},    // keys inserted during the run are recent
	}
	for _, c := range cases {
		if got := m.recentKeys(1, c.hi, now, c.window); got != c.want {
			t.Fatalf("recentKeys(hi %d, %v) = %d, want %d", c.hi, c.window, got, c.want)
		}
	}
}

// Without dates a duration window cannot be placed: picks stay in range
// and are uniform.
func TestKeySequenceRecentWindowWithoutDates(t *testing.T) {
	seq := newKeySequence(config.SequenceConfig{Field: "k"}, 1, 1000)
	sel, _ := accesspattern.Compile(accesspattern.Config{Kind: "recent", RecentWindow: "30d"})
	rng := rand.New(rand.NewSource(1))
	oldHalf := 0
	for i := 0; i < 20000; i++ {
		k, ok := seq.pick(sel, rng)
		if !ok || k < 1 || k > 1000 {
			t.Fatalf("pick = %d, %v", k, ok)
		}
		if k <= 500 {
			oldHalf++
		}
	}
	if oldHalf < 9000 || oldHalf > 11000 {
		t.Fatalf("oldest half got %d of 20000 picks, want about half", oldHalf)
	}
}

// Seed batches are unordered so mongos sends one write per shard.
func TestSeedInsertOptionsUnordered(t *testing.T) {
	var got options.InsertManyOptions
	for _, set := range seedInsertOptions().Opts {
		if err := set(&got); err != nil {
			t.Fatal(err)
		}
	}
	if got.Ordered == nil || *got.Ordered {
		t.Fatalf("seed inserts ordered = %v, want false", got.Ordered)
	}
}

// Index setup builds the declared indexes that do not exist yet, whatever
// the collection's sharding or size: a fresh hashed-sharded collection is
// split into several chunks while empty and still needs its indexes.
func TestMissingIndexNames(t *testing.T) {
	col := config.CollectionDefinition{Sequence: &config.SequenceConfig{Field: "seq"}}
	idx := withSequenceIndex(col)
	if got := missingIndexNames(idx, map[string]bool{"_id_": true, "seq_hashed": true}); len(got) != 1 || got[0] != "seq_1" {
		t.Fatalf("missing on a fresh hashed collection = %v, want [seq_1]", got)
	}
	if got := missingIndexNames(idx, map[string]bool{"_id_": true, "seq_1": true}); len(got) != 0 {
		t.Fatalf("missing with seq_1 present = %v, want none", got)
	}
}

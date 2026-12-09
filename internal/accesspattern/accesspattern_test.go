package accesspattern

import (
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func TestCompileDefaultsToUniform(t *testing.T) {
	sel, err := Compile(Config{})
	if err != nil {
		t.Fatalf("Compile(empty) error = %v", err)
	}
	if sel.Kind() != KindUniform {
		t.Fatalf("expected uniform, got %q", sel.Kind())
	}
}

func TestUniformBoundsAndDistribution(t *testing.T) {
	sel, _ := Compile(Config{Kind: "uniform"})
	rng := rand.New(rand.NewSource(1))
	n := 50
	counts := make([]int, n)
	for i := 0; i < 50000; i++ {
		idx := sel.Index(n, rng)
		if idx < 0 || idx >= n {
			t.Fatalf("uniform index %d out of range [0,%d)", idx, n)
		}
		counts[idx]++
	}
	// Every bucket should get a non-trivial share for uniform.
	for i, c := range counts {
		if c == 0 {
			t.Fatalf("uniform bucket %d never selected", i)
		}
	}
}

func TestUniformEdgeCases(t *testing.T) {
	sel, _ := Compile(Config{Kind: "uniform"})
	rng := rand.New(rand.NewSource(1))
	if sel.Index(0, rng) != 0 {
		t.Fatalf("expected 0 for empty pool")
	}
	if sel.Index(1, rng) != 0 {
		t.Fatalf("expected 0 for single-element pool")
	}
	if sel.Index(5, nil) != 0 {
		t.Fatalf("expected 0 for nil rng")
	}
}

func TestZipfianSkewsTowardLowIndices(t *testing.T) {
	sel, err := Compile(Config{Kind: "zipfian", ZipfianExponent: 2.0})
	if err != nil {
		t.Fatalf("Compile zipfian error = %v", err)
	}
	rng := rand.New(rand.NewSource(7))
	n := 100
	firstDecile, lastDecile := 0, 0
	total := 200000
	for i := 0; i < total; i++ {
		idx := sel.Index(n, rng)
		if idx < 0 || idx >= n {
			t.Fatalf("zipfian index %d out of range", idx)
		}
		if idx < 10 {
			firstDecile++
		} else if idx >= 90 {
			lastDecile++
		}
	}
	if firstDecile <= lastDecile*5 {
		t.Fatalf("expected strong zipfian skew: firstDecile=%d lastDecile=%d", firstDecile, lastDecile)
	}
}

func TestZipfianDefaultExponentAndValidation(t *testing.T) {
	if _, err := Compile(Config{Kind: "zipfian"}); err != nil {
		t.Fatalf("expected default exponent to compile, got %v", err)
	}
	if _, err := Compile(Config{Kind: "zipfian", ZipfianExponent: 0.5}); err == nil {
		t.Fatalf("expected exponent < 1.0 to fail validation")
	}
}

func TestHotspotConcentratesTraffic(t *testing.T) {
	sel, err := Compile(Config{Kind: "hotspot", HotspotPercent: 10, HotspotTrafficPercent: 90})
	if err != nil {
		t.Fatalf("Compile hotspot error = %v", err)
	}
	rng := rand.New(rand.NewSource(3))
	n := 100
	hot := 0
	total := 100000
	for i := 0; i < total; i++ {
		idx := sel.Index(n, rng)
		if idx < 0 || idx >= n {
			t.Fatalf("hotspot index %d out of range", idx)
		}
		if idx < 10 {
			hot++
		}
	}
	share := float64(hot) / float64(total)
	if share < 0.80 || share > 0.97 {
		t.Fatalf("expected ~90%% of traffic in hot set, got %.2f", share)
	}
}

func TestHotspotDefaultsAndValidation(t *testing.T) {
	if _, err := Compile(Config{Kind: "hotspot"}); err != nil {
		t.Fatalf("expected hotspot defaults to compile, got %v", err)
	}
	bad := []Config{
		{Kind: "hotspot", HotspotPercent: 0, HotspotTrafficPercent: 80},   // 0 -> default ok, so use 100
		{Kind: "hotspot", HotspotPercent: 100, HotspotTrafficPercent: 80}, // out of range
		{Kind: "hotspot", HotspotPercent: 20, HotspotTrafficPercent: 150}, // out of range
	}
	// First case (0) actually defaults; only the explicit out-of-range cases fail.
	if _, err := Compile(bad[1]); err == nil {
		t.Fatalf("expected hotspot_percent=100 to fail")
	}
	if _, err := Compile(bad[2]); err == nil {
		t.Fatalf("expected hotspot_traffic_percent=150 to fail")
	}
}

func TestHotspotEdgeCases(t *testing.T) {
	sel, _ := Compile(Config{Kind: "hotspot", HotspotPercent: 20, HotspotTrafficPercent: 80})
	rng := rand.New(rand.NewSource(1))
	if sel.Index(0, rng) != 0 {
		t.Fatalf("expected 0 for empty pool")
	}
	if sel.Index(1, rng) != 0 {
		t.Fatalf("expected 0 for single pool")
	}
	// Small pool where hotN would round to 0 must still stay in-range.
	for i := 0; i < 1000; i++ {
		idx := sel.Index(3, rng)
		if idx < 0 || idx >= 3 {
			t.Fatalf("index %d out of range for n=3", idx)
		}
	}
}

func TestUnknownKindFails(t *testing.T) {
	if _, err := Compile(Config{Kind: "bogus"}); err == nil {
		t.Fatalf("expected unknown kind to fail")
	}
}

func TestLatestFavorsNewestIndices(t *testing.T) {
	sel, err := Compile(Config{Kind: "latest"})
	if err != nil {
		t.Fatalf("Compile latest error = %v", err)
	}
	if sel.Kind() != KindLatest {
		t.Fatalf("Kind = %q, want latest", sel.Kind())
	}
	rng := rand.New(rand.NewSource(7))
	const n, draws = 100000, 200000
	newest, top1pct, bottomHalf := 0, 0, 0
	for i := 0; i < draws; i++ {
		idx := sel.Index(n, rng)
		if idx < 0 || idx >= n {
			t.Fatalf("latest index %d out of range", idx)
		}
		if idx == n-1 {
			newest++
		}
		if idx >= n-n/100 {
			top1pct++
		}
		if idx < n/2 {
			bottomHalf++
		}
	}
	// zipfian theta 0.99 over 1e5: P(rank 0) ~ 1/zeta(n) ~ 0.08, the newest
	// 1% ~ 0.6, and the older half still gets a tail of a few percent.
	if share := float64(newest) / draws; share < 0.05 || share > 0.12 {
		t.Fatalf("newest index share = %.3f, want ~0.08", share)
	}
	if share := float64(top1pct) / draws; share < 0.5 || share > 0.75 {
		t.Fatalf("newest 1%% share = %.3f, want ~0.6", share)
	}
	if bottomHalf == 0 || float64(bottomHalf)/draws > 0.1 {
		t.Fatalf("older half share = %d/%d, want a small non-zero tail", bottomHalf, draws)
	}
}

func TestLatestSmallRangesAndValidation(t *testing.T) {
	sel, _ := Compile(Config{Kind: "latest", LatestTheta: 0.5})
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 2, 3, 5} {
		for i := 0; i < 1000; i++ {
			idx := sel.Index(n, rng)
			if n <= 1 && idx != 0 || n > 1 && (idx < 0 || idx >= n) {
				t.Fatalf("Index(%d) = %d out of range", n, idx)
			}
		}
	}
	for _, theta := range []float64{-0.1, 1, 1.5} {
		if _, err := Compile(Config{Kind: "latest", LatestTheta: theta}); err == nil {
			t.Fatalf("latest_theta %g accepted", theta)
		}
	}
}

func TestLatestZetaApproximation(t *testing.T) {
	l := newLatestSelector(0.99)
	for _, n := range []int{1025, 5000, 200000} {
		exact := 0.0
		for i := 1; i <= n; i++ {
			exact += math.Pow(float64(i), -0.99)
		}
		if got := l.zeta(n); math.Abs(got-exact) > 1e-9*exact {
			t.Fatalf("zeta(%d) = %.12f, want %.12f", n, got, exact)
		}
	}
}

func TestRecentCompileAndValidation(t *testing.T) {
	good := []Config{
		{Kind: "recent"},
		{Kind: "recent", RecentWindow: "30d", RecentTrafficPercent: 95, RecentKind: "latest", HistoryKind: "uniform"},
		{Kind: "recent", RecentWindow: "500000"},
		{Kind: "recent", RecentWindow: "2.7%", RecentTrafficPercent: 99.5},
		{Kind: "recent", RecentWindow: "12h", RecentTrafficPercent: 100},
	}
	for _, c := range good {
		if _, err := Compile(c); err != nil {
			t.Fatalf("Compile(%+v) error = %v", c, err)
		}
	}
	bad := []Config{
		{Kind: "recent", RecentWindow: "0"},
		{Kind: "recent", RecentWindow: "100%"},
		{Kind: "recent", RecentWindow: "0%"},
		{Kind: "recent", RecentWindow: "soon"},
		{Kind: "recent", RecentWindow: "0d"},
		{Kind: "recent", RecentTrafficPercent: 101},
		{Kind: "recent", RecentTrafficPercent: -1},
		{Kind: "recent", RecentKind: "zipfian"},
		{Kind: "recent", HistoryKind: "hotspot"},
		{Kind: "recent", HistoryKind: "latest", LatestTheta: 1.5},
	}
	for _, c := range bad {
		if _, err := Compile(c); err == nil {
			t.Fatalf("Compile(%+v) accepted an invalid config", c)
		}
	}
}

func TestRecentDurationWindow(t *testing.T) {
	sel, _ := Compile(Config{Kind: "recent", RecentWindow: "30d"})
	rs, ok := sel.(RecentSelector)
	if !ok || rs.Window() != 30*24*time.Hour {
		t.Fatalf("recent selector window = %v (ok %v), want 720h", rs.Window(), ok)
	}
	for _, w := range []string{"500000", "2.7%"} {
		s, _ := Compile(Config{Kind: "recent", RecentWindow: w})
		if s.(RecentSelector).Window() != 0 {
			t.Fatalf("window %q reported as a duration", w)
		}
	}
}

// The configured share lands in the window and the rest in the history,
// uniformly or newest-first as asked.
func TestRecentShares(t *testing.T) {
	const n, draws = 100_000, 200_000
	for _, c := range []struct {
		cfg     Config
		recentN int // window size in indices
	}{
		{Config{Kind: "recent", RecentWindow: "1000", RecentTrafficPercent: 95}, 1000},
		{Config{Kind: "recent", RecentWindow: "2.5%", RecentTrafficPercent: 80}, 2500},
	} {
		sel, err := Compile(c.cfg)
		if err != nil {
			t.Fatal(err)
		}
		rng := rand.New(rand.NewSource(11))
		inWindow, oldestHalf := 0, 0
		for i := 0; i < draws; i++ {
			idx := sel.Index(n, rng)
			if idx < 0 || idx >= n {
				t.Fatalf("index %d out of range", idx)
			}
			if idx >= n-c.recentN {
				inWindow++
			}
			if idx < (n-c.recentN)/2 {
				oldestHalf++
			}
		}
		want := c.cfg.RecentTrafficPercent / 100
		if got := float64(inWindow) / draws; math.Abs(got-want) > 0.005 {
			t.Fatalf("%+v: window share %.4f, want %.2f", c.cfg, got, want)
		}
		if got := float64(oldestHalf) / draws; math.Abs(got-(1-want)/2) > 0.005 {
			t.Fatalf("%+v: oldest half of history share %.4f, want %.4f", c.cfg, got, (1-want)/2)
		}
	}
	// Latest inside the window: the newest tenth of the window is hottest.
	sel, _ := Compile(Config{Kind: "recent", RecentWindow: "1000", RecentTrafficPercent: 90, RecentKind: "latest", HistoryKind: "latest"})
	rng := rand.New(rand.NewSource(2))
	newest, histNewest, hist := 0, 0, 0
	for i := 0; i < draws; i++ {
		idx := sel.(RecentSelector).IndexRecent(n, 1000, rng)
		switch {
		case idx >= n-100:
			newest++
		case idx < n-1000:
			hist++
			if idx >= n-1000-(n-1000)/10 {
				histNewest++
			}
		}
	}
	if float64(newest)/draws < 0.5 || hist == 0 || float64(histNewest)/float64(hist) < 0.5 {
		t.Fatalf("latest/latest: newest tenth of window %d, history %d (newest tenth %d)", newest, hist, histNewest)
	}
}

func TestRecentEdgeCases(t *testing.T) {
	sel, _ := Compile(Config{Kind: "recent", RecentWindow: "5000"})
	rng := rand.New(rand.NewSource(1))
	if sel.Index(0, rng) != 0 || sel.Index(1, rng) != 0 || sel.Index(5, nil) != 0 {
		t.Fatalf("edge cases must return 0")
	}
	// A window larger than the range covers it all; a window of 0 keeps the newest.
	for i := 0; i < 1000; i++ {
		if idx := sel.Index(10, rng); idx < 0 || idx >= 10 {
			t.Fatalf("index %d out of [0,10)", idx)
		}
	}
	full, _ := Compile(Config{Kind: "recent", RecentWindow: "1", RecentTrafficPercent: 100})
	for i := 0; i < 100; i++ {
		if idx := full.(RecentSelector).IndexRecent(50, 0, rng); idx != 49 {
			t.Fatalf("100%% to a 1-key window picked %d, want 49", idx)
		}
	}
	// A duration window without dates falls back to uniform over the pool.
	dur, _ := Compile(Config{Kind: "recent", RecentWindow: "30d"})
	low := 0
	for i := 0; i < 10000; i++ {
		if dur.Index(100, rng) < 50 {
			low++
		}
	}
	if low < 4500 || low > 5500 {
		t.Fatalf("duration window without dates: %d of 10000 in the oldest half", low)
	}
}

func TestRecentLabelAndSummary(t *testing.T) {
	cases := map[string]Config{
		"recent 95% in 30d":                  {Kind: "recent"},
		"recent 99.5% in 2.7%":               {Kind: "recent", RecentWindow: "2.7%", RecentTrafficPercent: 99.5},
		"recent 80% in 30d (latest/uniform)": {Kind: "recent", RecentWindow: "30d", RecentTrafficPercent: 80, RecentKind: "latest"},
		"latest":                             {Kind: "latest"},
		"uniform":                            {},
	}
	for want, c := range cases {
		if got := c.Label(); got != want {
			t.Fatalf("Label(%+v) = %q, want %q", c, got, want)
		}
	}
	sel, _ := Compile(Config{Kind: "recent", RecentWindow: "30d", RecentTrafficPercent: 95})
	if s := sel.Summary(); !strings.Contains(s, "95% of operations to the newest 30d") {
		t.Fatalf("summary %q", s)
	}
}

func TestParseWindowDuration(t *testing.T) {
	cases := map[string]time.Duration{"30d": 720 * time.Hour, "2w": 336 * time.Hour, "1y": 8760 * time.Hour, "12h": 12 * time.Hour, "1.5d": 36 * time.Hour}
	for in, want := range cases {
		if got, ok := ParseWindowDuration(in); !ok || got != want {
			t.Fatalf("ParseWindowDuration(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "d", "-3d", "abc", "-1h"} {
		if _, ok := ParseWindowDuration(in); ok {
			t.Fatalf("ParseWindowDuration(%q) accepted", in)
		}
	}
}

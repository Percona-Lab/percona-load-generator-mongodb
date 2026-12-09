// Package accesspattern models how a workload selects which existing record to
// target, so benchmarks can emulate realistic, skewed access instead of always
// hitting documents uniformly at random. Skewed access (a small "hot" subset of
// documents receiving most traffic) is what exposes cache pressure, lock
// contention, and hot-shard behavior that uniform access hides.
//
// The package is dependency-free and deterministic given an *math/rand.Rand, so
// the selection math is trivially unit-testable. A Config compiles into a
// stateless Selector that maps a pool size to an index per call.
package accesspattern

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"time"
)

// Kind enumerates the supported access distributions.
type Kind string

const (
	// KindUniform selects any record with equal probability (historical default).
	KindUniform Kind = "uniform"
	// KindZipfian skews selection toward a few records via a power-law.
	KindZipfian Kind = "zipfian"
	// KindHotspot sends a configurable share of traffic to a small subset.
	KindHotspot Kind = "hotspot"
	// KindLatest is YCSB's "latest" distribution: zipfian from the top, so the
	// highest index (the most recently inserted record or key) is the hottest
	// and the hot set moves forward as new records arrive.
	KindLatest Kind = "latest"
	// KindRecent sends a fixed share of traffic to a recent window, measured
	// from the newest record (a duration, a key count or a percent of the
	// records), and the rest to the older records.
	KindRecent Kind = "recent"
)

const (
	defaultZipfianExponent     = 1.2
	defaultHotspotPercent      = 20
	defaultHotspotTrafficShare = 80
	// defaultLatestTheta is YCSB's zipfian constant.
	defaultLatestTheta = 0.99
	// defaultRecentWindow and defaultRecentTraffic: 95% of the operations
	// reach the last 30 days.
	defaultRecentWindow  = "30d"
	defaultRecentTraffic = 95
)

// Config is the user-facing, serializable access-pattern description embedded in
// the application config. An empty Kind means uniform, preserving prior behavior.
type Config struct {
	Kind string `yaml:"kind" json:"kind"`

	// ZipfianExponent controls zipfian skew; higher concentrates more traffic on
	// the hottest records. Must be >= 1.0 (1.0 is effectively uniform).
	ZipfianExponent float64 `yaml:"zipfian_exponent" json:"zipfian_exponent"`

	// HotspotPercent is the share of records considered "hot" (1..99).
	// HotspotTrafficPercent is the share of operations directed at the hot set
	// (1..100). For example 20/80 means 20% of records receive 80% of traffic.
	HotspotPercent        int `yaml:"hotspot_percent" json:"hotspot_percent"`
	HotspotTrafficPercent int `yaml:"hotspot_traffic_percent" json:"hotspot_traffic_percent"`

	// LatestTheta is the zipfian constant of the latest distribution, in
	// (0, 1); higher concentrates more traffic on the newest records.
	// 0 means YCSB's 0.99.
	LatestTheta float64 `yaml:"latest_theta,omitempty" json:"latest_theta,omitempty"`

	// RecentWindow is the recent window of the recent pattern, measured from
	// the newest record: a duration ("30d", "2w", "1y", "12h"), which needs a
	// collection sequence with a dateField, a key count ("500000"), or a
	// percent of the records ("2.7%"). Empty means "30d".
	RecentWindow string `yaml:"recent_window,omitempty" json:"recent_window,omitempty"`
	// RecentTrafficPercent is the share of operations that go to the recent
	// window, in (0, 100]. 0 means 95.
	RecentTrafficPercent float64 `yaml:"recent_traffic_percent,omitempty" json:"recent_traffic_percent,omitempty"`
	// RecentKind is how keys are picked inside the window and HistoryKind
	// outside it: uniform (default) or latest (newest hottest, LatestTheta).
	RecentKind  string `yaml:"recent_kind,omitempty" json:"recent_kind,omitempty"`
	HistoryKind string `yaml:"history_kind,omitempty" json:"history_kind,omitempty"`
}

// NormalizedKind returns the lower-cased kind, defaulting to uniform.
func (c Config) NormalizedKind() Kind {
	k := Kind(strings.ToLower(strings.TrimSpace(c.Kind)))
	if k == "" {
		return KindUniform
	}
	return k
}

// Selector maps a pool size to a selected index using the configured
// distribution. Implementations are stateless and safe for concurrent use; the
// caller supplies a per-goroutine *rand.Rand.
type Selector interface {
	// Index returns an index in [0, n). For n <= 0 it returns 0.
	Index(n int, rng *rand.Rand) int
	// Kind reports the distribution kind for reporting/UI.
	Kind() Kind
	// Summary returns a short human-readable description.
	Summary() string
}

// Compile validates a Config and returns a stateless Selector.
func Compile(cfg Config) (Selector, error) {
	switch cfg.NormalizedKind() {
	case KindUniform:
		return uniformSelector{}, nil
	case KindZipfian:
		exp := cfg.ZipfianExponent
		if exp == 0 {
			exp = defaultZipfianExponent
		}
		if exp < 1.0 {
			return nil, fmt.Errorf("zipfian access pattern requires zipfian_exponent >= 1.0, got %g", exp)
		}
		return zipfianSelector{exponent: exp}, nil
	case KindHotspot:
		hot := cfg.HotspotPercent
		if hot == 0 {
			hot = defaultHotspotPercent
		}
		traffic := cfg.HotspotTrafficPercent
		if traffic == 0 {
			traffic = defaultHotspotTrafficShare
		}
		if hot < 1 || hot > 99 {
			return nil, fmt.Errorf("hotspot access pattern requires hotspot_percent in 1..99, got %d", hot)
		}
		if traffic < 1 || traffic > 100 {
			return nil, fmt.Errorf("hotspot access pattern requires hotspot_traffic_percent in 1..100, got %d", traffic)
		}
		return hotspotSelector{hotPercent: hot, trafficPercent: traffic}, nil
	case KindLatest:
		theta := cfg.LatestTheta
		if theta == 0 {
			theta = defaultLatestTheta
		}
		if !(theta > 0 && theta < 1) {
			return nil, fmt.Errorf("latest access pattern requires latest_theta in (0, 1), got %g", theta)
		}
		return newLatestSelector(theta), nil
	case KindRecent:
		return compileRecent(cfg)
	default:
		return nil, fmt.Errorf("unknown access pattern kind %q (expected one of uniform, zipfian, hotspot, latest, recent)", cfg.Kind)
	}
}

type uniformSelector struct{}

func (uniformSelector) Index(n int, rng *rand.Rand) int {
	if n <= 0 {
		return 0
	}
	if rng == nil {
		return 0
	}
	return rng.Intn(n)
}
func (uniformSelector) Kind() Kind      { return KindUniform }
func (uniformSelector) Summary() string { return "uniform access" }

type zipfianSelector struct{ exponent float64 }

// Index maps a uniform sample u in [0,1) to idx = floor(n * u^exponent). For
// exponent > 1 this concentrates probability mass on low indices (the hottest
// records), giving an n-independent power-law skew without per-call setup.
func (z zipfianSelector) Index(n int, rng *rand.Rand) int {
	if n <= 0 || rng == nil {
		return 0
	}
	if n == 1 {
		return 0
	}
	u := rng.Float64()
	idx := int(float64(n) * math.Pow(u, z.exponent))
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return idx
}
func (z zipfianSelector) Kind() Kind      { return KindZipfian }
func (z zipfianSelector) Summary() string { return fmt.Sprintf("zipfian (exponent %.2f)", z.exponent) }

type hotspotSelector struct {
	hotPercent     int
	trafficPercent int
}

// Index sends trafficPercent of selections into the hot set (the first
// hotPercent of indices) and the remainder into the cold set.
func (h hotspotSelector) Index(n int, rng *rand.Rand) int {
	if n <= 0 || rng == nil {
		return 0
	}
	if n == 1 {
		return 0
	}
	hotN := (n * h.hotPercent) / 100
	if hotN < 1 {
		hotN = 1
	}
	if hotN >= n {
		hotN = n - 1
	}
	if rng.Intn(100) < h.trafficPercent {
		return rng.Intn(hotN)
	}
	coldN := n - hotN
	if coldN <= 0 {
		return rng.Intn(hotN)
	}
	return hotN + rng.Intn(coldN)
}
func (h hotspotSelector) Kind() Kind { return KindHotspot }
func (h hotspotSelector) Summary() string {
	return fmt.Sprintf("hotspot (%d%% of records take %d%% of traffic)", h.hotPercent, h.trafficPercent)
}

// Label is a short description of the pattern for run history and Compare
// Runs: the kind, and for recent the share and window ("recent 95% in 30d").
func (c Config) Label() string {
	k := c.NormalizedKind()
	if k != KindRecent {
		return string(k)
	}
	sel, err := compileRecent(c)
	if err != nil {
		return string(k)
	}
	out := fmt.Sprintf("recent %s%% in %s", formatPercent(sel.traffic*100), sel.windowText)
	if sel.recent != KindUniform || sel.history != KindUniform {
		out += fmt.Sprintf(" (%s/%s)", sel.recent, sel.history)
	}
	return out
}

// RecentSelector is a selector whose recent window may be a duration. A
// caller that knows the dates of its records (a collection sequence with a
// dateField) counts the records inside Window and calls IndexRecent; Index
// picks uniformly when the window is a duration, since the pool has no dates.
type RecentSelector interface {
	Selector
	// Window is the recent window as a duration, 0 when it is a key count
	// or a percent.
	Window() time.Duration
	// IndexRecent returns an index in [0, n) whose newest recentN indices
	// form the recent window.
	IndexRecent(n, recentN int, rng *rand.Rand) int
}

type recentSelector struct {
	window     time.Duration // duration window; 0 for keys or percent
	keys       int           // key-count window
	percent    float64       // percent-of-records window
	windowText string
	traffic    float64 // share of operations in the window, (0, 1]
	recent     Kind    // uniform or latest
	history    Kind
	latest     latestSelector
}

func compileRecent(cfg Config) (recentSelector, error) {
	r := recentSelector{recent: KindUniform, history: KindUniform}
	w := strings.TrimSpace(cfg.RecentWindow)
	if w == "" {
		w = defaultRecentWindow
	}
	r.windowText = w
	switch {
	case strings.HasSuffix(w, "%"):
		p, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(w, "%")), 64)
		if err != nil || !(p > 0 && p < 100) {
			return r, fmt.Errorf("recent access pattern: recent_window %q must be a percent in (0, 100)", w)
		}
		r.percent = p
	case isDigits(w):
		n, err := strconv.Atoi(w)
		if err != nil || n < 1 {
			return r, fmt.Errorf("recent access pattern: recent_window %q must be a key count of at least 1", w)
		}
		r.keys = n
	default:
		d, ok := ParseWindowDuration(w)
		if !ok || d <= 0 {
			return r, fmt.Errorf("recent access pattern: recent_window %q must be a duration (30d, 2w, 1y, 12h), a key count (500000) or a percent (2.7%%)", w)
		}
		r.window = d
	}
	t := cfg.RecentTrafficPercent
	if t == 0 {
		t = defaultRecentTraffic
	}
	if !(t > 0 && t <= 100) {
		return r, fmt.Errorf("recent access pattern requires recent_traffic_percent in (0, 100], got %g", t)
	}
	r.traffic = t / 100
	var err error
	if r.recent, err = recentSubKind("recent_kind", cfg.RecentKind); err != nil {
		return r, err
	}
	if r.history, err = recentSubKind("history_kind", cfg.HistoryKind); err != nil {
		return r, err
	}
	theta := cfg.LatestTheta
	if theta == 0 {
		theta = defaultLatestTheta
	}
	if r.recent == KindLatest || r.history == KindLatest {
		if !(theta > 0 && theta < 1) {
			return r, fmt.Errorf("recent access pattern requires latest_theta in (0, 1), got %g", theta)
		}
		r.latest = newLatestSelector(theta)
	}
	return r, nil
}

func recentSubKind(name, v string) (Kind, error) {
	switch k := Kind(strings.ToLower(strings.TrimSpace(v))); k {
	case "", KindUniform:
		return KindUniform, nil
	case KindLatest:
		return KindLatest, nil
	default:
		return "", fmt.Errorf("recent access pattern: %s %q must be uniform or latest", name, v)
	}
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// ParseWindowDuration parses a number of d (days), w (weeks) or y (365
// days), or a Go duration such as "12h".
func ParseWindowDuration(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	unit := map[byte]time.Duration{'d': 24 * time.Hour, 'w': 7 * 24 * time.Hour, 'y': 365 * 24 * time.Hour}[s[len(s)-1]]
	if unit > 0 {
		n, err := strconv.ParseFloat(s[:len(s)-1], 64)
		if err != nil || n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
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

func formatPercent(p float64) string {
	return strconv.FormatFloat(p, 'f', -1, 64)
}

func (r recentSelector) Window() time.Duration { return r.window }

// recentKeys is the window size in records for a pool of n, or -1 when
// the window is a duration.
func (r recentSelector) recentKeys(n int) int {
	switch {
	case r.keys > 0:
		return r.keys
	case r.percent > 0:
		return int(math.Ceil(float64(n) * r.percent / 100))
	}
	return -1
}

// Index picks within the key-count or percent window; with a duration
// window (no dates known here) it picks uniformly.
func (r recentSelector) Index(n int, rng *rand.Rand) int {
	if n <= 1 || rng == nil {
		return 0
	}
	m := r.recentKeys(n)
	if m < 0 {
		return rng.Intn(n)
	}
	return r.IndexRecent(n, m, rng)
}

func (r recentSelector) IndexRecent(n, recentN int, rng *rand.Rand) int {
	if n <= 1 || rng == nil {
		return 0
	}
	recentN = min(max(recentN, 1), n)
	histN := n - recentN
	if histN == 0 || r.traffic >= 1 || rng.Float64() < r.traffic {
		return histN + r.pick(r.recent, recentN, rng)
	}
	return r.pick(r.history, histN, rng)
}

func (r recentSelector) pick(k Kind, n int, rng *rand.Rand) int {
	if k == KindLatest {
		return r.latest.Index(n, rng)
	}
	return rng.Intn(n)
}

func (r recentSelector) Kind() Kind { return KindRecent }
func (r recentSelector) Summary() string {
	return fmt.Sprintf("recent (%s%% of operations to the newest %s, %s inside; the rest %s over older records)",
		formatPercent(r.traffic*100), r.windowText, r.recent, r.history)
}

// zetaExactTerms is how many terms of the generalized harmonic number are
// summed exactly; the rest uses the Euler-Maclaurin approximation.
const zetaExactTerms = 1024

// latestSelector draws a zipfian rank r (0 = hottest) with Gray et al.'s
// algorithm (as YCSB's ZipfianGenerator) and returns n-1-r. The harmonic
// number zeta(n) is computed in O(1) per call, so n can grow without setup
// and reach any index of a range of hundreds of millions of keys.
type latestSelector struct {
	theta  float64
	alpha  float64
	zeta2  float64
	prefix []float64 // prefix[i] = sum_{k=1..i} k^-theta, i <= zetaExactTerms
}

func newLatestSelector(theta float64) latestSelector {
	prefix := make([]float64, zetaExactTerms+1)
	for i := 1; i <= zetaExactTerms; i++ {
		prefix[i] = prefix[i-1] + math.Pow(float64(i), -theta)
	}
	return latestSelector{theta: theta, alpha: 1 / (1 - theta), zeta2: prefix[2], prefix: prefix}
}

// zeta returns sum_{k=1..n} k^-theta.
func (l latestSelector) zeta(n int) float64 {
	if n <= zetaExactTerms {
		return l.prefix[n]
	}
	a, b := float64(zetaExactTerms), float64(n)
	f := func(x float64) float64 { return math.Pow(x, -l.theta) }
	df := func(x float64) float64 { return -l.theta * math.Pow(x, -l.theta-1) }
	// sum_{k=a+1..b} f(k) ~ integral_a^b f + (f(b)-f(a))/2 + (f'(b)-f'(a))/12
	integral := (math.Pow(b, 1-l.theta) - math.Pow(a, 1-l.theta)) / (1 - l.theta)
	return l.prefix[zetaExactTerms] + integral + (f(b)-f(a))/2 + (df(b)-df(a))/12
}

// rank returns a zipfian rank in [0, n), 0 being the most likely.
func (l latestSelector) rank(n int, rng *rand.Rand) int {
	zetan := l.zeta(n)
	uz := rng.Float64() * zetan
	if uz < 1 {
		return 0
	}
	if n == 2 || uz < 1+math.Pow(0.5, l.theta) {
		return 1
	}
	u := uz / zetan
	eta := (1 - math.Pow(2/float64(n), 1-l.theta)) / (1 - l.zeta2/zetan)
	r := int(float64(n) * math.Pow(eta*u-eta+1, l.alpha))
	if r < 0 {
		r = 0
	}
	if r >= n {
		r = n - 1
	}
	return r
}

func (l latestSelector) Index(n int, rng *rand.Rand) int {
	if n <= 1 || rng == nil {
		return 0
	}
	return n - 1 - l.rank(n, rng)
}
func (l latestSelector) Kind() Kind { return KindLatest }
func (l latestSelector) Summary() string {
	return fmt.Sprintf("latest (newest records hottest, theta %.2f)", l.theta)
}

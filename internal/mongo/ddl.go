package mongo

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
)

// DDL during the workload (ddl_workload). One ddlRuntime serves one
// RunWorkload call (one iteration): it runs the statements on their own
// schedule while the workers run, keeps the logical -> current collection
// name map that renames change, and at the end of the iteration runs the
// pending reverts, renames every collection back, and removes what it
// created. With ddl_workload off, wCfg.ddl is nil and nothing here runs.

type ddlContextKey struct{}

// WithDDLWorkload makes RunWorkload run defs during the workload when the
// config enables ddl_workload. Only the CLI sets it for now.
func WithDDLWorkload(ctx context.Context, defs []config.DDLDefinition) context.Context {
	return context.WithValue(ctx, ddlContextKey{}, defs)
}

// DDLDefinitionsFrom returns the statements WithDDLWorkload attached.
func DDLDefinitionsFrom(ctx context.Context) []config.DDLDefinition { return ddlDefinitionsFrom(ctx) }

func ddlDefinitionsFrom(ctx context.Context) []config.DDLDefinition {
	defs, _ := ctx.Value(ddlContextKey{}).([]config.DDLDefinition)
	return defs
}

// ddlSeq numbers <seq> names for the whole process, so names stay unique
// across iterations.
var ddlSeq atomic.Int64

func expandSeq(pattern string) string {
	if !config.HasSeq(pattern) {
		return pattern
	}
	return strings.ReplaceAll(pattern, config.DDLSeqPlaceholder, strconv.FormatInt(ddlSeq.Add(1), 10))
}

type createdCollection struct {
	db, name, pattern string
	dropped           bool
}

type createdIndex struct {
	db, coll string // coll: logical name of a workload collection, or a created collection's name
	name     string
	dropped  bool
}

type pendingRevert struct {
	label string
	once  sync.Once
	run   func()
}

type ddlRuntime struct {
	defs      []config.DDLDefinition
	cfg       config.DDLWorkloadConfig
	timing    config.DDLTiming
	client    *mongo.Client
	collector *stats.Collector
	debug     bool
	// recorder gets a ddl line for every statement started (workload
	// recording with DDL); nil otherwise.
	recorder *workloadrec.Recorder

	// Server access, replaceable in tests: send a command to a database,
	// check for an index, and check whether a rename happened.
	command   func(ctx context.Context, db string, cmd bson.D) (time.Duration, error)
	hasIndex  func(ctx context.Context, db, coll, name string) bool
	renamed   func(db, from, to string) bool
	listNames func(ctx context.Context, db string) ([]string, error)
	countDocs func(ctx context.Context, db, coll string) (int64, error)

	// names maps a renamed workload collection's logical "db.coll" to its
	// current name; gates serialize its renames with the traffic to it.
	// Both are built once and only read afterwards.
	names     map[string]*atomic.Pointer[string]
	gates     map[string]*sync.RWMutex
	gateOrder []string // every renamed namespace, sorted (gated or not)
	// live: rename_mode live, no gates. oldNames are the names a
	// collection had before a rename (not its original one); operations
	// that still use them can create stray collections there.
	live     bool
	oldNames map[string][]string

	start   time.Time
	rngMu   sync.Mutex
	rng     *rand.Rand
	nextIdx int

	mu      sync.Mutex
	colls   []*createdCollection
	indexes []*createdIndex
	reverts []*pendingRevert
	errOnce sync.Once
	err     error

	stmtCtx     context.Context
	stmtCancel  context.CancelFunc
	stmtWG      sync.WaitGroup
	revertWG    sync.WaitGroup
	stopReverts chan struct{}
	// sem holds max_concurrent slots, shared by statements and reverts so
	// a revert does not overlap a statement (MongoDB refuses a rename
	// during an index build on the collection).
	sem          chan struct{}
	schedDone    chan struct{}
	cancelRun    context.CancelFunc
	started      bool
	finishedOnce sync.Once
}

func noRelease() {}

// newDDLRuntime prepares the DDL of one iteration and checks that every
// collection the file renames can be renamed on this server.
func newDDLRuntime(ctx context.Context, client *mongo.Client, defs []config.DDLDefinition, cfg *config.AppConfig, collections []config.CollectionDefinition, collector *stats.Collector) (*ddlRuntime, error) {
	if !cfg.DDLEnabled() || len(defs) == 0 {
		return nil, nil
	}
	defs = append([]config.DDLDefinition(nil), defs...)
	if _, err := config.ValidateDDLDefinitions(defs, collections); err != nil {
		return nil, err
	}
	timing, err := cfg.DDLWorkload.Timing()
	if err != nil {
		return nil, err
	}
	seed := time.Now().UnixNano()
	if cfg.RandomSeed != 0 {
		seed = cfg.RandomSeed ^ 0x5DD1
	}
	d := &ddlRuntime{
		defs:      defs,
		cfg:       *cfg.DDLWorkload,
		timing:    timing,
		client:    client,
		collector: collector,
		debug:     cfg.DebugMode,
		names:     map[string]*atomic.Pointer[string]{},
		gates:     map[string]*sync.RWMutex{},
		rng:       rand.New(rand.NewSource(seed)),
		live:      cfg.DDLWorkload.RenameMode == config.DDLRenameLive,
		oldNames:  map[string][]string{},
	}
	d.useClient(client)
	for _, def := range defs {
		if def.Operation != config.DDLRenameCollection {
			continue
		}
		ns := def.Namespace()
		if _, ok := d.names[ns]; ok {
			continue
		}
		p := &atomic.Pointer[string]{}
		name := def.Collection
		p.Store(&name)
		d.names[ns] = p
		if !d.live {
			d.gates[ns] = &sync.RWMutex{}
		}
		d.gateOrder = append(d.gateOrder, ns)
		if err := checkRenamable(ctx, client, def.Database, def.Collection); err != nil {
			return nil, err
		}
	}
	sort.Strings(d.gateOrder)
	// Before the workers start, so every operation is in the comparison.
	collector.EnableDDLLatency()
	return d, nil
}

// useClient points the server hooks at client.
func (d *ddlRuntime) useClient(client *mongo.Client) {
	d.client = client
	d.command = func(ctx context.Context, db string, cmd bson.D) (time.Duration, error) {
		return executeDDLCommand(ctx, client.Database(db), cmd)
	}
	d.hasIndex = func(ctx context.Context, db, coll, name string) bool {
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return existingIndexNames(lctx, client.Database(db).Collection(coll))[name]
	}
	d.renamed = func(db, from, to string) bool { return renameHappened(client, db, from, to) }
	d.listNames = func(ctx context.Context, db string) ([]string, error) {
		return client.Database(db).ListCollectionNames(ctx, bson.D{})
	}
	d.countDocs = func(ctx context.Context, db, coll string) (int64, error) {
		return client.Database(db).Collection(coll).CountDocuments(ctx, bson.D{})
	}
}

// checkRenamable refuses a rename MongoDB would refuse mid-run: time-series
// collections, and sharded collections before 5.0.
func checkRenamable(ctx context.Context, client *mongo.Client, db, coll string) error {
	specs, err := client.Database(db).ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: coll}})
	if err != nil {
		return fmt.Errorf("ddl_workload: list %s.%s: %w", db, coll, err)
	}
	if len(specs) == 0 {
		return fmt.Errorf("ddl_workload: %s.%s, which the DDL file renames, does not exist", db, coll)
	}
	if specs[0].Type == "timeseries" {
		return fmt.Errorf("ddl_workload: %s.%s is a time-series collection, which MongoDB cannot rename", db, coll)
	}
	n, err := client.Database("config").Collection("collections").CountDocuments(ctx, bson.D{{Key: "_id", Value: db + "." + coll}, {Key: "dropped", Value: bson.D{{Key: "$ne", Value: true}}}})
	if err != nil || n == 0 {
		return nil // not sharded, or not a sharded cluster
	}
	var info struct {
		Version string `bson:"version"`
	}
	if err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		return nil
	}
	if major, _ := strconv.Atoi(strings.SplitN(info.Version, ".", 2)[0]); major > 0 && major < 5 {
		return fmt.Errorf("ddl_workload: %s.%s is sharded and MongoDB %s cannot rename sharded collections (needs 5.0 or later)", db, coll, info.Version)
	}
	return nil
}

// current is the name the collection has now.
func (d *ddlRuntime) current(db, coll string) string {
	if d == nil {
		return coll
	}
	if p := d.names[db+"."+coll]; p != nil {
		return *p.Load()
	}
	return coll
}

// renames reports whether the DDL file renames col.
func (d *ddlRuntime) renames(col config.CollectionDefinition) bool {
	if d == nil {
		return false
	}
	_, ok := d.names[col.DatabaseName+"."+col.Name]
	return ok
}

// collection is the handle for col under its current name.
func (d *ddlRuntime) collection(db *mongo.Database, col config.CollectionDefinition) *mongo.Collection {
	if d == nil || len(d.names) == 0 {
		return getCollectionHandle(db, col)
	}
	return db.Client().Database(col.DatabaseName).Collection(d.current(col.DatabaseName, col.Name))
}

// enter holds col's gate for one operation; a coordinated rename waits for
// it. The returned func releases it.
func (d *ddlRuntime) enter(col config.CollectionDefinition) func() {
	if d == nil || len(d.gates) == 0 {
		return noRelease
	}
	g := d.gates[col.DatabaseName+"."+col.Name]
	if g == nil {
		return noRelease
	}
	g.RLock()
	return g.RUnlock
}

// enterAll holds every gate, in a fixed order, for operations that can touch
// any collection: transactions and aggregations.
func (d *ddlRuntime) enterAll() func() {
	if d == nil || len(d.gates) == 0 {
		return noRelease
	}
	for _, ns := range d.gateOrder {
		d.gates[ns].RLock()
	}
	return func() {
		for i := len(d.gateOrder) - 1; i >= 0; i-- {
			d.gates[d.gateOrder[i]].RUnlock()
		}
	}
}

// anyRenamed reports whether a collection has a name other than its logical one.
func (d *ddlRuntime) anyRenamed() bool {
	if d == nil {
		return false
	}
	for ns, p := range d.names {
		if *p.Load() != ns[strings.Index(ns, ".")+1:] {
			return true
		}
	}
	return false
}

// rewritePipeline returns pipeline with the collections its stages name
// ($lookup, $graphLookup, $unionWith, $out, $merge) under their current
// names. The original is left alone: shapes and stats keep logical names.
func (d *ddlRuntime) rewritePipeline(db string, pipeline interface{}) interface{} {
	if !d.anyRenamed() || pipeline == nil {
		return pipeline
	}
	out := deepClone(pipeline)
	d.rewriteNames(db, out)
	return out
}

func (d *ddlRuntime) rewriteNames(db string, v interface{}) {
	rename := func(s string) string { return d.current(db, s) }
	fixColl := func(m interface{}, key string) {
		switch t := m.(type) {
		case map[string]interface{}:
			if s, ok := t[key].(string); ok {
				if dbv, ok := t["db"].(string); !ok || dbv == db {
					t[key] = rename(s)
				}
			}
		case bson.D:
			var dbv string
			hasDB := false
			for _, e := range t {
				if e.Key == "db" {
					dbv, _ = e.Value.(string)
					hasDB = true
				}
			}
			for i, e := range t {
				if s, ok := e.Value.(string); ok && e.Key == key && (!hasDB || dbv == db) {
					t[i].Value = rename(s)
				}
			}
		}
	}
	stage := func(key string, val interface{}) (interface{}, bool) {
		switch key {
		case "$lookup", "$graphLookup":
			fixColl(val, "from")
		case "$unionWith", "$out":
			if s, ok := val.(string); ok {
				return rename(s), true
			}
			fixColl(val, "coll")
		case "$merge":
			if s, ok := val.(string); ok {
				return rename(s), true
			}
			switch t := val.(type) {
			case map[string]interface{}:
				if s, ok := t["into"].(string); ok {
					t["into"] = rename(s)
				} else {
					fixColl(t["into"], "coll")
				}
			case bson.D:
				for i, e := range t {
					if e.Key == "into" {
						if s, ok := e.Value.(string); ok {
							t[i].Value = rename(s)
						} else {
							fixColl(e.Value, "coll")
						}
					}
				}
			}
		}
		return nil, false
	}
	switch t := v.(type) {
	case []interface{}:
		for _, e := range t {
			d.rewriteNames(db, e)
		}
	case bson.A:
		for _, e := range t {
			d.rewriteNames(db, e)
		}
	case map[string]interface{}:
		for k, val := range t {
			if nv, ok := stage(k, val); ok {
				t[k] = nv
				continue
			}
			d.rewriteNames(db, val)
		}
	case bson.D:
		for i, e := range t {
			if nv, ok := stage(e.Key, e.Value); ok {
				t[i].Value = nv
				continue
			}
			d.rewriteNames(db, e.Value)
		}
	}
}

// planDDLStarts returns when each statement starts, as offsets from the
// workload start: from start_after to duration - stop_before, every
// interval (+ up to jitter), or count starts spread evenly.
func planDDLStarts(cfg config.DDLWorkloadConfig, t config.DDLTiming, duration time.Duration, rng *rand.Rand) []time.Duration {
	end := duration - t.StopBefore
	if end <= t.StartAfter {
		return nil
	}
	const maxStarts = 100000
	var out []time.Duration
	switch cfg.Schedule {
	case config.DDLScheduleCount:
		window := end - t.StartAfter
		for i := 0; i < cfg.Count && i < maxStarts; i++ {
			out = append(out, t.StartAfter+time.Duration(int64(window)*int64(i)/int64(cfg.Count)))
		}
	default:
		if t.Interval <= 0 {
			return nil
		}
		for at := t.StartAfter; at < end && len(out) < maxStarts; {
			out = append(out, at)
			step := t.Interval
			if t.Jitter > 0 {
				step += time.Duration(rng.Int63n(int64(t.Jitter) + 1))
			}
			at += step
		}
	}
	return out
}

// pick returns the next statement: in file order, or weighted at random.
func (d *ddlRuntime) pick() config.DDLDefinition { return d.defs[d.pickIndex()] }

// pickIndex is the position in defs of the next statement to run.
func (d *ddlRuntime) pickIndex() int {
	d.rngMu.Lock()
	defer d.rngMu.Unlock()
	if d.cfg.Order != config.DDLOrderRandom {
		i := d.nextIdx % len(d.defs)
		d.nextIdx++
		return i
	}
	return pickDDLWeighted(d.defs, d.rng)
}

func pickDDLWeighted(defs []config.DDLDefinition, rng *rand.Rand) int {
	total := 0
	for _, def := range defs {
		w := def.Weight
		if w == 0 {
			w = 1
		}
		total += w
	}
	n := rng.Intn(total)
	for i, def := range defs {
		w := def.Weight
		if w == 0 {
			w = 1
		}
		if n < w {
			return i
		}
		n -= w
	}
	return len(defs) - 1
}

// ddlPlanned is one scheduled statement: when, from the start of the run,
// and which statement (-1: pick when it is due).
type ddlPlanned struct {
	at    time.Duration
	index int
}

// run starts the scheduler. workloadCtx ends the schedule; cancel ends the
// run when a statement fails with on_error: stop.
func (d *ddlRuntime) run(workloadCtx context.Context, duration time.Duration, cancel context.CancelFunc) {
	d.rngMu.Lock()
	starts := planDDLStarts(d.cfg, d.timing, duration, d.rng)
	d.rngMu.Unlock()
	log.Printf("[DDL] %d statement(s) scheduled between +%s and +%s (%s, max %d at a time)", len(starts), d.timing.StartAfter, duration-d.timing.StopBefore, d.cfg.Schedule, d.cfg.MaxConcurrent)
	plan := make([]ddlPlanned, len(starts))
	for i, at := range starts {
		plan[i] = ddlPlanned{at: at, index: -1}
	}
	d.runPlan(workloadCtx, time.Now(), plan, cancel)
}

// runPlan starts the scheduler on a plan measured from start: run's, or
// the statements a recording holds (replay).
func (d *ddlRuntime) runPlan(workloadCtx context.Context, start time.Time, plan []ddlPlanned, cancel context.CancelFunc) {
	d.start = start
	d.cancelRun = cancel
	d.stmtCtx, d.stmtCancel = context.WithCancel(context.Background())
	d.stopReverts = make(chan struct{})
	d.schedDone = make(chan struct{})
	d.started = true
	d.sem = make(chan struct{}, d.cfg.MaxConcurrent)
	sem := d.sem
	go func() {
		defer close(d.schedDone)
		for _, p := range plan {
			at := p.at
			wait := time.Until(d.start.Add(at))
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-workloadCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			select {
			case <-workloadCtx.Done():
				return
			case sem <- struct{}{}:
			}
			if workloadCtx.Err() != nil {
				<-sem
				return
			}
			idx := p.index
			if idx < 0 {
				idx = d.pickIndex()
			}
			def := d.defs[idx]
			d.recordStart(idx, def)
			d.stmtWG.Add(1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						d.fail(fmt.Errorf("panic in DDL statement %s: %v", def.DisplayLabel(), r))
					}
					<-sem
					d.stmtWG.Done()
				}()
				d.runStatement(def)
			}()
		}
	}()
}

// recordStart writes a ddl line for a statement that starts now.
func (d *ddlRuntime) recordStart(idx int, def config.DDLDefinition) {
	if !d.recorder.Active() {
		return
	}
	d.recorder.RecordDDL(workloadrec.DDLLine{
		OffsetUS: d.recorder.Offset(time.Now()).Microseconds(), Index: idx,
		Label: def.DisplayLabel(), Op: def.Operation, NS: def.Namespace(),
	})
}

func (d *ddlRuntime) fail(err error) {
	d.errOnce.Do(func() {
		d.mu.Lock()
		d.err = err
		d.mu.Unlock()
		log.Printf("[DDL] stopping the run: %v", err)
		if d.cancelRun != nil {
			d.cancelRun()
		}
	})
}

// Err is the error that stopped the run (on_error: stop), if any.
func (d *ddlRuntime) Err() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

func (d *ddlRuntime) record(e stats.DDLEvent) {
	if !d.start.IsZero() {
		e.Offset = time.Since(d.start) - e.Duration
		if e.Offset < 0 {
			e.Offset = 0
		}
	}
	status := "ok"
	switch {
	case e.Skipped:
		status = "skipped (" + e.Error + ")"
	case !e.OK:
		status = "error: " + e.Error
	}
	target := e.Namespace
	if e.Target != "" && e.Target != e.Namespace {
		target = e.Namespace + " -> " + e.Target
	}
	kind := ""
	if e.Kind != stats.DDLKindStatement {
		kind = " (" + e.Kind + ")"
	}
	label := ""
	if e.Label != "" && e.Label != e.Operation+" "+e.Namespace {
		label = " " + e.Label + ":"
	}
	log.Printf("[DDL] %s%s%s %s: %s in %s", e.Operation, kind, label, target, status, e.Duration.Round(time.Millisecond))
	d.collector.RecordDDL(e)
}

// ddlLongStatement is how long a statement runs before the dashboard also
// marks its end.
const ddlLongStatement = 2 * time.Second

// noteEnd marks a failed or long statement's end on the dashboard.
func (d *ddlRuntime) noteEnd(e stats.DDLEvent) {
	switch {
	case e.Skipped:
	case !e.OK:
		d.collector.NoteChartEvent("DDL failed: " + e.Label)
	case e.Duration >= ddlLongStatement:
		d.collector.NoteChartEvent(fmt.Sprintf("DDL done: %s (%s)", e.Label, e.Duration.Round(100*time.Millisecond)))
	}
}

// runStatement runs one scheduled statement and records it.
func (d *ddlRuntime) runStatement(def config.DDLDefinition) {
	d.collector.NoteChartEvent("DDL " + def.DisplayLabel())
	end := d.collector.BeginDDL()
	e, revert := d.execute(d.stmtCtx, def, stats.DDLKindStatement)
	end()
	d.record(e)
	d.noteEnd(e)
	if !e.OK && !e.Skipped && d.cfg.OnError == config.DDLOnErrorStop {
		d.fail(fmt.Errorf("DDL statement %s failed: %s", def.DisplayLabel(), e.Error))
		return
	}
	if e.OK && revert != nil && def.Revert != nil {
		d.scheduleRevert(def, revert)
	}
}

func (d *ddlRuntime) scheduleRevert(def config.DDLDefinition, revert func() stats.DDLEvent) {
	pr := &pendingRevert{label: def.DisplayLabel()}
	pr.run = func() {
		e := revert()
		e.Kind, e.Label = stats.DDLKindRevert, def.DisplayLabel()
		d.record(e)
	}
	d.mu.Lock()
	d.reverts = append(d.reverts, pr)
	d.mu.Unlock()
	d.revertWG.Add(1)
	go func() {
		defer d.revertWG.Done()
		timer := time.NewTimer(def.Revert.AfterDuration())
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-d.stopReverts:
			return // finish runs it
		}
		select {
		case d.sem <- struct{}{}:
			pr.once.Do(func() {
				// Scheduled reverts count as DDL; the ones finish runs after
				// the workers stopped do not.
				d.collector.NoteChartEvent("DDL revert " + pr.label)
				end := d.collector.BeginDDL()
				pr.run()
				end()
			})
			<-d.sem
		case <-d.stopReverts:
		}
	}()
}

func (d *ddlRuntime) cmdCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, d.timing.Timeout)
}

// target is the name a statement on def's collection goes to now: the
// current name of a workload collection, or the newest collection the
// runtime created from def's pattern ("" when there is none).
func (d *ddlRuntime) target(def config.DDLDefinition) string {
	if c := d.latestCreated(def.Database, def.Collection); c != nil {
		return c.name
	}
	if config.HasSeq(def.Collection) || d.createsPattern(def) {
		return ""
	}
	return d.current(def.Database, def.Collection)
}

func (d *ddlRuntime) createsPattern(def config.DDLDefinition) bool {
	for _, o := range d.defs {
		if (o.Operation == config.DDLCreateCollection || o.Operation == config.DDLCreateView) && o.Database == def.Database && o.Collection == def.Collection {
			return true
		}
	}
	return false
}

func (d *ddlRuntime) latestCreated(db, pattern string) *createdCollection {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := len(d.colls) - 1; i >= 0; i-- {
		if c := d.colls[i]; !c.dropped && c.db == db && c.pattern == pattern {
			return c
		}
	}
	return nil
}

func skipped(def config.DDLDefinition, kind, why string) stats.DDLEvent {
	return stats.DDLEvent{Kind: kind, Label: def.DisplayLabel(), Operation: def.Operation, Namespace: def.Namespace(), Skipped: true, Error: why}
}

// execute runs def and returns its event and, when it can be undone, the
// revert.
func (d *ddlRuntime) execute(parent context.Context, def config.DDLDefinition, kind string) (stats.DDLEvent, func() stats.DDLEvent) {
	e := stats.DDLEvent{Kind: kind, Label: def.DisplayLabel(), Operation: def.Operation, Namespace: def.Namespace()}
	opts, err := def.OptionsDoc()
	if err != nil {
		e.Error = err.Error()
		return e, nil
	}
	db := def.Database
	switch def.Operation {
	case config.DDLCreateIndex:
		coll := d.target(def)
		if coll == "" {
			return skipped(def, kind, "no collection created from this pattern yet"), nil
		}
		name := def.IndexName()
		spec := bson.D{{Key: "key", Value: def.Keys.BSON()}, {Key: "name", Value: name}}
		for _, o := range opts {
			if o.Key != "name" {
				spec = append(spec, o)
			}
		}
		existed := d.hasIndex(parent, db, coll, name)
		var ci *createdIndex
		if !existed {
			// Registered before it is sent: an abandoned build is still dropped at cleanup.
			logical := def.Collection
			if config.HasSeq(def.Collection) || d.createsPattern(def) {
				logical = coll
			}
			ci = &createdIndex{db: def.Database, coll: logical, name: name}
			d.mu.Lock()
			d.indexes = append(d.indexes, ci)
			d.mu.Unlock()
		}
		e.Target = def.Database + "." + coll
		ctx, cancel := d.cmdCtx(parent)
		e.Duration, err = d.command(ctx, db, bson.D{{Key: "createIndexes", Value: coll}, {Key: "indexes", Value: bson.A{spec}}})
		cancel()
		if err != nil {
			e.Error = err.Error()
			if ci != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				d.mu.Lock()
				ci.dropped = true
				d.mu.Unlock()
			}
			return e, nil
		}
		e.OK = true
		if ci == nil {
			return e, nil
		}
		return e, func() stats.DDLEvent { return d.dropCreatedIndex(ci, kind) }
	case config.DDLDropIndex:
		coll := d.target(def)
		if coll == "" {
			return skipped(def, kind, "no collection created from this pattern yet"), nil
		}
		name := def.IndexName()
		e.Target = def.Database + "." + coll
		ctx, cancel := d.cmdCtx(parent)
		e.Duration, err = d.command(ctx, db, bson.D{{Key: "dropIndexes", Value: coll}, {Key: "index", Value: name}})
		cancel()
		if err != nil {
			e.Error = err.Error()
			return e, nil
		}
		e.OK = true
		d.mu.Lock()
		for _, ci := range d.indexes {
			if ci.db == def.Database && ci.name == name && (ci.coll == coll || d.current(ci.db, ci.coll) == coll) {
				ci.dropped = true
			}
		}
		d.mu.Unlock()
		return e, nil
	case config.DDLCreateCollection, config.DDLCreateView:
		name := expandSeq(def.Collection)
		cmd := bson.D{{Key: "create", Value: name}}
		for _, o := range opts {
			if o.Key == "viewOn" {
				if s, ok := o.Value.(string); ok {
					o.Value = d.current(def.Database, s)
				}
			}
			cmd = append(cmd, o)
		}
		e.Target = def.Database + "." + name
		ctx, cancel := d.cmdCtx(parent)
		e.Duration, err = d.command(ctx, db, cmd)
		cancel()
		if err != nil {
			e.Error = err.Error()
			return e, nil
		}
		e.OK = true
		c := &createdCollection{db: def.Database, name: name, pattern: def.Collection}
		d.mu.Lock()
		d.colls = append(d.colls, c)
		d.mu.Unlock()
		return e, func() stats.DDLEvent { return d.dropCreatedCollection(c, kind) }
	case config.DDLCollMod:
		coll := d.target(def)
		if coll == "" {
			return skipped(def, kind, "no collection created from this pattern yet"), nil
		}
		e.Target = def.Database + "." + coll
		ctx, cancel := d.cmdCtx(parent)
		e.Duration, err = d.command(ctx, db, append(bson.D{{Key: "collMod", Value: coll}}, opts...))
		cancel()
		if err != nil {
			e.Error = err.Error()
			return e, nil
		}
		e.OK = true
		return e, nil
	case config.DDLDropCollection:
		c := d.latestCreated(def.Database, def.Collection)
		if c == nil {
			return skipped(def, kind, "no collection created from this pattern to drop"), nil
		}
		ev := d.dropCreatedCollection(c, kind)
		ev.Label = def.DisplayLabel()
		return ev, nil
	case config.DDLRenameCollection:
		ns := def.Namespace()
		to := expandSeq(strings.TrimSpace(def.To))
		ev := d.renameTo(ns, def.Database, to, kind, def.DisplayLabel())
		if !ev.OK {
			return ev, nil
		}
		return ev, func() stats.DDLEvent { return d.renameBack(ns, kind) }
	}
	e.Error = "unsupported operation"
	return e, nil
}

// renameTo renames the workload collection ns to "to" while its gate is
// closed: in-flight operations on it finish first, new ones wait, so none
// reaches the old name after the rename (an insert would recreate it).
func (d *ddlRuntime) renameTo(ns, db, to, kind, label string) stats.DDLEvent {
	e := stats.DDLEvent{Kind: kind, Label: label, Operation: config.DDLRenameCollection, Namespace: ns, Target: db + "." + to}
	gate, p := d.gates[ns], d.names[ns]
	if p == nil || (gate == nil && !d.live) {
		e.Error = "not a renamed workload collection"
		return e
	}
	if d.live {
		// No pause: operations keep going to the name they read.
		d.renameLocked(&e, p, db, to)
		return e
	}
	pauseStart := time.Now()
	gate.Lock()
	d.renameLocked(&e, p, db, to)
	gate.Unlock()
	e.Pause = time.Since(pauseStart)
	return e
}

// renameLocked sends the rename while the gate is closed and updates the
// name map when it happened.
func (d *ddlRuntime) renameLocked(e *stats.DDLEvent, p *atomic.Pointer[string], db, to string) {
	from := *p.Load()
	if from == to {
		e.Skipped, e.Error = true, "already named "+to
		return
	}
	// Never cancelled by at_end: abandon, so the name map always matches the server.
	ctx, cancel := d.cmdCtx(context.Background())
	defer cancel()
	cmd := bson.D{{Key: "renameCollection", Value: db + "." + from}, {Key: "to", Value: db + "." + to}, {Key: "dropTarget", Value: false}}
	var err error
	e.Duration, err = d.command(ctx, "admin", cmd)
	_, logical, _ := strings.Cut(e.Namespace, ".")
	if err != nil && d.live && to == logical && isNamespaceExists(err) {
		// Live renames: operations that still used the original name
		// re-created it. Drop that stray collection and rename back.
		stray := d.dropStray(db, to, e.Namespace, e.Kind)
		d.record(stray)
		if stray.OK {
			var dur time.Duration
			dur, err = d.command(ctx, "admin", cmd)
			e.Duration += dur
		}
	}
	if err != nil && d.renamed(db, from, to) {
		err = nil
	}
	if err != nil {
		e.Error = err.Error()
		return
	}
	if d.live && from != logical {
		d.mu.Lock()
		d.oldNames[e.Namespace] = append(d.oldNames[e.Namespace], from)
		d.mu.Unlock()
	}
	p.Store(&to)
	e.OK = true
}

// dropStray counts and drops a collection that operations created under a
// name the workload collection no longer has (rename_mode live).
func (d *ddlRuntime) dropStray(db, name, ns, kind string) stats.DDLEvent {
	e := stats.DDLEvent{Kind: kind, Label: "stray collection", Operation: "dropStray", Namespace: ns, Target: db + "." + name}
	ctx, cancel := d.cmdCtx(context.Background())
	defer cancel()
	if n, err := d.countDocs(ctx, db, name); err == nil {
		e.Documents = n
	}
	var err error
	e.Duration, err = d.command(ctx, db, bson.D{{Key: "drop", Value: name}})
	if err != nil && !isNotFound(err) {
		e.Error = err.Error()
		return e
	}
	e.OK = true
	return e
}

// strays handles, at the end of a live-rename iteration, the collections
// operations created under old names: dropped with cleanup, listed without.
func (d *ddlRuntime) strays() {
	if !d.live {
		return
	}
	d.mu.Lock()
	type stray struct{ ns, name string }
	var list []stray
	seen := map[string]bool{}
	for _, ns := range d.gateOrder {
		for _, n := range d.oldNames[ns] {
			if !seen[ns+"/"+n] {
				seen[ns+"/"+n] = true
				list = append(list, stray{ns, n})
			}
		}
	}
	d.mu.Unlock()
	byDB := map[string]map[string]bool{}
	for _, st := range list {
		db, logical, _ := strings.Cut(st.ns, ".")
		if st.name == d.current(db, logical) {
			continue
		}
		if byDB[db] == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			names, err := d.listNames(ctx, db)
			cancel()
			if err != nil {
				continue
			}
			byDB[db] = map[string]bool{}
			for _, n := range names {
				byDB[db][n] = true
			}
		}
		if !byDB[db][st.name] {
			continue
		}
		if !d.cfg.CleanupEnabled() {
			e := stats.DDLEvent{Kind: stats.DDLKindCleanup, Label: "left in place", Operation: "dropStray", Namespace: st.ns, Target: db + "." + st.name, Skipped: true, Error: "cleanup: false"}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if n, err := d.countDocs(ctx, db, st.name); err == nil {
				e.Documents = n
			}
			cancel()
			d.record(e)
			continue
		}
		d.record(d.dropStray(db, st.name, st.ns, stats.DDLKindCleanup))
	}
}

func isNamespaceExists(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		return ce.Code == 48 || ce.Name == "NamespaceExists"
	}
	return strings.Contains(err.Error(), "NamespaceExists")
}

// renameHappened checks the server when a rename returned an error (a
// timeout can hide a rename that finished).
func renameHappened(client *mongo.Client, db, from, to string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	names, err := client.Database(db).ListCollectionNames(ctx, bson.D{{Key: "name", Value: bson.D{{Key: "$in", Value: bson.A{from, to}}}}})
	if err != nil {
		return false
	}
	return len(names) == 1 && names[0] == to
}

// renameBack renames ns back to its logical name.
func (d *ddlRuntime) renameBack(ns, kind string) stats.DDLEvent {
	db, logical, _ := strings.Cut(ns, ".")
	return d.renameTo(ns, db, logical, kind, "rename back")
}

func (d *ddlRuntime) dropCreatedIndex(ci *createdIndex, kind string) stats.DDLEvent {
	d.mu.Lock()
	if ci.dropped {
		d.mu.Unlock()
		return stats.DDLEvent{Kind: kind, Operation: config.DDLDropIndex, Namespace: ci.db + "." + ci.coll, Target: ci.name, Skipped: true, Error: "already dropped"}
	}
	d.mu.Unlock()
	coll := d.current(ci.db, ci.coll)
	e := stats.DDLEvent{Kind: kind, Label: "drop index " + ci.name, Operation: config.DDLDropIndex, Namespace: ci.db + "." + ci.coll, Target: ci.db + "." + coll + " " + ci.name}
	ctx, cancel := d.cmdCtx(context.Background())
	defer cancel()
	var err error
	e.Duration, err = d.command(ctx, ci.db, bson.D{{Key: "dropIndexes", Value: coll}, {Key: "index", Value: ci.name}})
	if err != nil && !isNotFound(err) {
		e.Error = err.Error()
		return e
	}
	d.mu.Lock()
	ci.dropped = true
	d.mu.Unlock()
	e.OK = true
	return e
}

func (d *ddlRuntime) dropCreatedCollection(c *createdCollection, kind string) stats.DDLEvent {
	e := stats.DDLEvent{Kind: kind, Label: "drop " + c.name, Operation: config.DDLDropCollection, Namespace: c.db + "." + c.pattern, Target: c.db + "." + c.name}
	d.mu.Lock()
	if c.dropped {
		d.mu.Unlock()
		e.Skipped, e.Error = true, "already dropped"
		return e
	}
	d.mu.Unlock()
	ctx, cancel := d.cmdCtx(context.Background())
	defer cancel()
	var err error
	e.Duration, err = d.command(ctx, c.db, bson.D{{Key: "drop", Value: c.name}})
	if err != nil && !isNotFound(err) {
		e.Error = err.Error()
		return e
	}
	d.mu.Lock()
	c.dropped = true
	for _, ci := range d.indexes {
		if ci.db == c.db && ci.coll == c.name {
			ci.dropped = true
		}
	}
	d.mu.Unlock()
	e.OK = true
	return e
}

func isNotFound(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		return ce.Code == 26 || ce.Code == 27 || ce.Name == "NamespaceNotFound" || ce.Name == "IndexNotFound"
	}
	return false
}

// finish ends the iteration's DDL: wait for (or abandon) running statements,
// run the reverts still pending, rename every collection back, and with
// cleanup drop what the DDL workload created. It runs once, also when the
// run failed or was stopped.
func (d *ddlRuntime) finish() {
	if d == nil || !d.started {
		return
	}
	d.finishedOnce.Do(func() {
		<-d.schedDone
		if d.cfg.AtEnd == config.DDLAtEndAbandon {
			d.stmtCancel()
		}
		d.stmtWG.Wait()
		close(d.stopReverts)
		d.revertWG.Wait()
		d.mu.Lock()
		pending := append([]*pendingRevert(nil), d.reverts...)
		d.mu.Unlock()
		for _, pr := range pending {
			pr.once.Do(pr.run)
		}
		for _, ns := range d.gateOrder {
			db, logical, _ := strings.Cut(ns, ".")
			if d.current(db, logical) == logical {
				continue
			}
			e := d.renameBack(ns, stats.DDLKindCleanup)
			e.Label = "rename back"
			d.record(e)
		}
		d.strays()
		d.mu.Lock()
		indexes := append([]*createdIndex(nil), d.indexes...)
		colls := append([]*createdCollection(nil), d.colls...)
		d.mu.Unlock()
		if !d.cfg.CleanupEnabled() {
			for _, ci := range indexes {
				if !ci.dropped {
					d.record(stats.DDLEvent{Kind: stats.DDLKindCleanup, Label: "left in place", Operation: config.DDLDropIndex, Namespace: ci.db + "." + ci.coll, Target: ci.db + "." + ci.coll + " " + ci.name, Skipped: true, Error: "cleanup: false"})
				}
			}
			for _, c := range colls {
				if !c.dropped {
					d.record(stats.DDLEvent{Kind: stats.DDLKindCleanup, Label: "left in place", Operation: config.DDLDropCollection, Namespace: c.db + "." + c.pattern, Target: c.db + "." + c.name, Skipped: true, Error: "cleanup: false"})
				}
			}
			d.stmtCancel()
			return
		}
		// Collections first: dropping one drops its indexes too.
		for i := len(colls) - 1; i >= 0; i-- {
			if c := colls[i]; !c.dropped {
				d.record(d.dropCreatedCollection(c, stats.DDLKindCleanup))
			}
		}
		for i := len(indexes) - 1; i >= 0; i-- {
			if ci := indexes[i]; !ci.dropped {
				d.record(d.dropCreatedIndex(ci, stats.DDLKindCleanup))
			}
		}
		d.stmtCancel()
	})
}

// CheckDDLLeftovers looks for workload collections an earlier run renamed
// and never renamed back (the process was killed mid-run): the collection is
// missing and a collection with a rename target's name exists. With recover
// it renames that collection back; otherwise it returns an error, before
// setup would create a new, empty collection under the original name.
func CheckDDLLeftovers(ctx context.Context, client *mongo.Client, defs []config.DDLDefinition, recover bool) error {
	targets := map[string][]string{}
	var order []string
	for _, def := range defs {
		if def.Operation != config.DDLRenameCollection {
			continue
		}
		ns := def.Namespace()
		if _, ok := targets[ns]; !ok {
			order = append(order, ns)
		}
		targets[ns] = append(targets[ns], strings.TrimSpace(def.To))
	}
	for _, ns := range order {
		db, coll, _ := strings.Cut(ns, ".")
		names, err := client.Database(db).ListCollectionNames(ctx, bson.D{})
		if err != nil {
			return fmt.Errorf("ddl_workload: list collections of %s: %w", db, err)
		}
		exists := false
		var leftovers []string
		for _, n := range names {
			if n == coll {
				exists = true
			}
			for _, to := range targets[ns] {
				if n == to || (config.HasSeq(to) && config.SeqPattern(to).MatchString(n)) {
					leftovers = append(leftovers, n)
					break
				}
			}
		}
		if exists || len(leftovers) == 0 {
			continue
		}
		sort.Strings(leftovers)
		if !recover {
			return fmt.Errorf("ddl_workload: %s is missing and %s.%s exists: an earlier run's DDL rename was not undone. Rename it back to %s, or set ddl_workload.recover_renames: true", ns, db, strings.Join(leftovers, ", "+db+"."), coll)
		}
		if len(leftovers) > 1 {
			return fmt.Errorf("ddl_workload: %s is missing and several collections could be it (%s); rename the right one back to %s", ns, strings.Join(leftovers, ", "), coll)
		}
		cmd := bson.D{{Key: "renameCollection", Value: db + "." + leftovers[0]}, {Key: "to", Value: ns}, {Key: "dropTarget", Value: false}}
		if _, err := executeDDLCommand(ctx, client.Database("admin"), cmd); err != nil {
			return fmt.Errorf("ddl_workload: rename %s.%s back to %s: %w", db, leftovers[0], ns, err)
		}
		log.Printf("[DDL] recover_renames: renamed %s.%s back to %s", db, leftovers[0], ns)
	}
	return nil
}

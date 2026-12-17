package mongo

import (
	"context"
	"errors"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
)

// fakeDDLServer records the commands a ddlRuntime sends.
type fakeDDLServer struct {
	mu       sync.Mutex
	cmds     []string
	fail     map[string]error // by command name
	failOnce map[string]error // by command name, consumed by the first call
	names    []string         // what listCollectionNames returns
	block    chan struct{}    // when set, renameCollection waits on it
	sent     chan struct{}    // signalled when renameCollection is sent
	existing map[string]bool  // index names that already exist
}

func (f *fakeDDLServer) command(ctx context.Context, db string, cmd bson.D) (time.Duration, error) {
	name := cmd[0].Key
	f.mu.Lock()
	f.cmds = append(f.cmds, db+":"+name+":"+describeCmd(cmd))
	err := f.fail[name]
	if e, ok := f.failOnce[name]; ok {
		err = e
		delete(f.failOnce, name)
	}
	block, sent := f.block, f.sent
	f.mu.Unlock()
	if name == "renameCollection" {
		if sent != nil {
			sent <- struct{}{}
		}
		if block != nil {
			<-block
		}
	}
	return time.Millisecond, err
}

func describeCmd(cmd bson.D) string {
	var parts []string
	for _, e := range cmd {
		switch v := e.Value.(type) {
		case string:
			parts = append(parts, e.Key+"="+v)
		case bool:
			if v {
				parts = append(parts, e.Key+"=true")
			} else {
				parts = append(parts, e.Key+"=false")
			}
		case bson.A:
			if len(v) == 1 {
				if spec, ok := v[0].(bson.D); ok {
					for _, s := range spec {
						if s.Key == "name" {
							parts = append(parts, "index="+s.Value.(string))
						}
					}
				}
			}
		}
	}
	return strings.Join(parts, ",")
}

func (f *fakeDDLServer) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

func ddlTestCols() []config.CollectionDefinition {
	return []config.CollectionDefinition{{DatabaseName: "airline", Name: "flights"}, {DatabaseName: "airline", Name: "crew"}}
}

func newTestDDLRuntime(t *testing.T, ddl string, mut func(c *config.DDLWorkloadConfig)) (*ddlRuntime, *fakeDDLServer) {
	t.Helper()
	defs, err := config.ParseDDLBytes([]byte(ddl))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.AppConfig{Duration: "10m", DDLWorkload: &config.DDLWorkloadConfig{Enabled: true}}
	config.ApplyDDLDefaults(cfg)
	if mut != nil {
		mut(cfg.DDLWorkload)
	}
	if err := config.ValidateDDLWorkload(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ValidateDDLDefinitions(defs, ddlTestCols()); err != nil {
		t.Fatal(err)
	}
	timing, _ := cfg.DDLWorkload.Timing()
	f := &fakeDDLServer{fail: map[string]error{}, failOnce: map[string]error{}, existing: map[string]bool{}}
	d := &ddlRuntime{
		defs: defs, cfg: *cfg.DDLWorkload, timing: timing, collector: stats.NewCollector(),
		names: map[string]*atomic.Pointer[string]{}, gates: map[string]*sync.RWMutex{},
		rng:     rand.New(rand.NewSource(1)),
		command: f.command,
		hasIndex: func(ctx context.Context, db, coll, name string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.existing[name]
		},
		renamed: func(db, from, to string) bool { return false },
		listNames: func(ctx context.Context, db string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]string(nil), f.names...), nil
		},
		countDocs: func(ctx context.Context, db, coll string) (int64, error) { return 7, nil },
		live:      cfg.DDLWorkload.RenameMode == config.DDLRenameLive,
		oldNames:  map[string][]string{},
	}
	for _, def := range defs {
		if def.Operation == config.DDLRenameCollection {
			if _, ok := d.names[def.Namespace()]; ok {
				continue
			}
			p := &atomic.Pointer[string]{}
			n := def.Collection
			p.Store(&n)
			d.names[def.Namespace()] = p
			if !d.live {
				d.gates[def.Namespace()] = &sync.RWMutex{}
			}
			d.gateOrder = append(d.gateOrder, def.Namespace())
		}
	}
	return d, f
}

// startForTest sets the state run() sets, without scheduling anything.
func (d *ddlRuntime) startForTest(cancel context.CancelFunc) {
	d.start = time.Now()
	d.cancelRun = cancel
	d.stmtCtx, d.stmtCancel = context.WithCancel(context.Background())
	d.stopReverts = make(chan struct{})
	d.sem = make(chan struct{}, d.cfg.MaxConcurrent)
	d.schedDone = make(chan struct{})
	close(d.schedDone)
	d.started = true
}

func TestPlanDDLStartsInterval(t *testing.T) {
	cfg := config.DDLWorkloadConfig{Schedule: config.DDLScheduleInterval}
	tm := config.DDLTiming{Interval: 10 * time.Second, StartAfter: 30 * time.Second, StopBefore: 30 * time.Second}
	got := planDDLStarts(cfg, tm, 2*time.Minute, rand.New(rand.NewSource(1)))
	want := []time.Duration{30 * time.Second, 40 * time.Second, 50 * time.Second, 60 * time.Second, 70 * time.Second, 80 * time.Second}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("starts = %v, want %v", got, want)
	}
	tm.Jitter = 5 * time.Second
	got = planDDLStarts(cfg, tm, 2*time.Minute, rand.New(rand.NewSource(7)))
	for i := 1; i < len(got); i++ {
		if step := got[i] - got[i-1]; step < 10*time.Second || step > 15*time.Second {
			t.Fatalf("jittered step %v outside [10s,15s]: %v", step, got)
		}
	}
	if got[len(got)-1] >= 90*time.Second {
		t.Fatalf("start %v inside stop_before", got[len(got)-1])
	}
	if planDDLStarts(cfg, config.DDLTiming{Interval: time.Second, StartAfter: time.Minute, StopBefore: time.Minute}, time.Minute, rand.New(rand.NewSource(1))) != nil {
		t.Fatal("no window, no starts")
	}
}

func TestPlanDDLStartsCount(t *testing.T) {
	cfg := config.DDLWorkloadConfig{Schedule: config.DDLScheduleCount, Count: 4}
	tm := config.DDLTiming{StartAfter: 10 * time.Second, StopBefore: 10 * time.Second}
	got := planDDLStarts(cfg, tm, 100*time.Second, nil)
	want := []time.Duration{10 * time.Second, 30 * time.Second, 50 * time.Second, 70 * time.Second}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("starts = %v, want %v", got, want)
	}
}

func TestDDLPickOrder(t *testing.T) {
	d, _ := newTestDDLRuntime(t, `[
		{"label":"a","database":"airline","collection":"flights","operation":"createIndex","keys":{"a":1}},
		{"label":"b","database":"airline","collection":"flights","operation":"createIndex","keys":{"b":1},"weight":3}
	]`, nil)
	var seq []string
	for i := 0; i < 4; i++ {
		seq = append(seq, d.pick().Label)
	}
	if strings.Join(seq, "") != "abab" {
		t.Fatalf("sequential order = %v", seq)
	}
	d.cfg.Order = config.DDLOrderRandom
	counts := map[string]int{}
	for i := 0; i < 4000; i++ {
		counts[d.pick().Label]++
	}
	if counts["b"] < 2600 || counts["b"] > 3400 {
		t.Fatalf("weight 3 vs 1 picked b %d of 4000 times", counts["b"])
	}
}

func TestDDLRenameUpdatesNamesAndRevertsAtFinish(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"label":"swap","database":"airline","collection":"flights","operation":"renameCollection","to":"flights_<seq>","revert":{"after":"1h"}}]`, nil)
	d.startForTest(func() {})
	d.runStatement(d.defs[0])
	cur := d.current("airline", "flights")
	if !strings.HasPrefix(cur, "flights_") {
		t.Fatalf("current name after rename = %q", cur)
	}
	cmds := f.commands()
	if len(cmds) != 1 || cmds[0] != "admin:renameCollection:renameCollection=airline.flights,to=airline."+cur+",dropTarget=false" {
		t.Fatalf("commands = %v", cmds)
	}
	d.finish()
	if d.current("airline", "flights") != "flights" {
		t.Fatalf("finish did not rename back: %q", d.current("airline", "flights"))
	}
	cmds = f.commands()
	if len(cmds) != 2 || !strings.Contains(cmds[1], "renameCollection=airline."+cur+",to=airline.flights") {
		t.Fatalf("commands = %v", cmds)
	}
	ev := d.collector.DDLEvents()
	if len(ev) != 2 || ev[0].Kind != stats.DDLKindStatement || ev[1].Kind != stats.DDLKindRevert || !ev[1].OK {
		t.Fatalf("events = %+v", ev)
	}
}

func TestDDLRenameRestoredWithoutRevertAndWithCleanupOff(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[
		{"database":"airline","collection":"flights","operation":"renameCollection","to":"f_<seq>"},
		{"database":"airline","collection":"tmp_<seq>","operation":"createCollection"}
	]`, func(c *config.DDLWorkloadConfig) { off := false; c.Cleanup = &off })
	d.startForTest(func() {})
	d.runStatement(d.defs[0])
	d.runStatement(d.defs[1])
	d.finish()
	if d.current("airline", "flights") != "flights" {
		t.Fatal("collections are renamed back even with cleanup: false")
	}
	for _, c := range f.commands() {
		if strings.Contains(c, ":drop:") {
			t.Fatalf("cleanup: false dropped a created collection: %v", f.commands())
		}
	}
	var left bool
	for _, e := range d.collector.DDLEvents() {
		if e.Kind == stats.DDLKindCleanup && e.Skipped && strings.Contains(e.Target, "tmp_") {
			left = true
		}
	}
	if !left {
		t.Fatalf("the created collection is not listed as left in place: %+v", d.collector.DDLEvents())
	}
}

func TestDDLRenameGateDrainsInFlightOperations(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"database":"airline","collection":"flights","operation":"renameCollection","to":"flights_new"}]`, nil)
	d.startForTest(func() {})
	f.sent = make(chan struct{}, 1)
	f.block = make(chan struct{})
	flights := ddlTestCols()[0]

	release := d.enter(flights) // an operation in flight
	done := make(chan stats.DDLEvent, 1)
	go func() {
		done <- d.renameTo("airline.flights", "airline", "flights_new", stats.DDLKindStatement, "swap")
	}()
	select {
	case <-f.sent:
		t.Fatal("rename sent while an operation on the collection was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	// Other collections are not gated.
	d.enter(ddlTestCols()[1])()
	release()
	select {
	case <-f.sent:
	case <-time.After(2 * time.Second):
		t.Fatal("rename not sent after the in-flight operation finished")
	}
	// While the rename runs, a new operation waits and then sees the new name.
	seen := make(chan string, 1)
	go func() {
		r := d.enter(flights)
		seen <- d.current("airline", "flights")
		r()
	}()
	select {
	case n := <-seen:
		t.Fatalf("operation ran during the rename (saw %q)", n)
	case <-time.After(50 * time.Millisecond):
	}
	close(f.block)
	if n := <-seen; n != "flights_new" {
		t.Fatalf("operation after the rename used %q", n)
	}
	e := <-done
	if !e.OK || e.Pause < 50*time.Millisecond {
		t.Fatalf("rename event = %+v (pause must cover the drain)", e)
	}
	d.finish()
}

func TestDDLLiveRenameDoesNotWaitAndDropsStrays(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"database":"airline","collection":"flights","operation":"renameCollection","to":"f_<seq>"}]`,
		func(c *config.DDLWorkloadConfig) { c.RenameMode = config.DDLRenameLive })
	d.startForTest(func() {})
	release := d.enter(ddlTestCols()[0]) // live: no gate, so this does not hold the rename
	release2 := d.enterAll()
	done := make(chan struct{})
	go func() { d.runStatement(d.defs[0]); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a live rename waited for an operation")
	}
	release()
	release2()
	first := d.current("airline", "flights")
	d.runStatement(d.defs[0]) // a second rename: the first new name becomes an old name
	second := d.current("airline", "flights")
	if first == second || !strings.HasPrefix(second, "f_") {
		t.Fatalf("names: %q then %q", first, second)
	}
	// Workers re-created the original name and wrote to the first new name.
	f.failOnce["renameCollection"] = mongo.CommandError{Code: 48, Name: "NamespaceExists", Message: "target namespace exists"}
	f.names = []string{"flights", first} // after the rename back; second is gone
	d.finish()
	if d.current("airline", "flights") != "flights" {
		t.Fatalf("not renamed back: %v", f.commands())
	}
	var dropped []string
	for _, e := range d.collector.DDLEvents() {
		if e.Operation == "dropStray" {
			if !e.OK || e.Documents != 7 {
				t.Fatalf("stray event %+v", e)
			}
			dropped = append(dropped, e.Target)
		}
	}
	if strings.Join(dropped, ",") != "airline.flights,airline."+first {
		t.Fatalf("strays dropped = %v, commands %v", dropped, f.commands())
	}
}

func TestDDLLiveStraysKeptWithCleanupOff(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"database":"airline","collection":"flights","operation":"renameCollection","to":"f_<seq>"}]`,
		func(c *config.DDLWorkloadConfig) { off := false; c.RenameMode, c.Cleanup = config.DDLRenameLive, &off })
	d.startForTest(func() {})
	d.runStatement(d.defs[0])
	first := d.current("airline", "flights")
	d.runStatement(d.defs[0])
	f.names = []string{"flights", first}
	d.finish()
	for _, c := range f.commands() {
		if strings.Contains(c, ":drop:") {
			t.Fatalf("cleanup: false dropped a stray: %v", f.commands())
		}
	}
	var left bool
	for _, e := range d.collector.DDLEvents() {
		left = left || (e.Operation == "dropStray" && e.Skipped && e.Documents == 7)
	}
	if !left {
		t.Fatalf("stray not listed: %+v", d.collector.DDLEvents())
	}
}

func TestDDLTransactionsAndAggregatesHoldAllGates(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[
		{"database":"airline","collection":"flights","operation":"renameCollection","to":"f2"},
		{"database":"airline","collection":"crew","operation":"renameCollection","to":"c2"}
	]`, nil)
	f.sent = make(chan struct{}, 2)
	release := d.enterAll()
	go d.renameTo("airline.crew", "airline", "c2", stats.DDLKindStatement, "x")
	select {
	case <-f.sent:
		t.Fatal("rename sent while enterAll was held")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-f.sent:
	case <-time.After(2 * time.Second):
		t.Fatal("rename not sent after release")
	}
}

func TestDDLFailedRenameKeepsName(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"database":"airline","collection":"flights","operation":"renameCollection","to":"x"}]`, nil)
	f.fail["renameCollection"] = errors.New("boom")
	d.startForTest(func() {})
	d.runStatement(d.defs[0])
	if d.current("airline", "flights") != "flights" {
		t.Fatal("name changed although the rename failed")
	}
	// A rename that returned an error but happened on the server is followed.
	d.renamed = func(db, from, to string) bool { return true }
	d.runStatement(d.defs[0])
	if d.current("airline", "flights") != "x" {
		t.Fatal("rename that happened despite the error is not followed")
	}
}

func TestDDLDropCollectionOnlyDropsWhatItCreated(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[
		{"database":"airline","collection":"tmp_<seq>","operation":"createCollection"},
		{"database":"airline","collection":"tmp_<seq>","operation":"dropCollection"}
	]`, nil)
	d.startForTest(func() {})
	d.runStatement(d.defs[1])
	if ev := d.collector.DDLEvents(); len(ev) != 1 || !ev[0].Skipped || len(f.commands()) != 0 {
		t.Fatalf("drop before any create must be skipped without a command: %+v %v", ev, f.commands())
	}
	d.runStatement(d.defs[0])
	created := d.latestCreated("airline", "tmp_<seq>").name
	d.runStatement(d.defs[1])
	cmds := f.commands()
	if len(cmds) != 2 || cmds[1] != "airline:drop:drop="+created {
		t.Fatalf("commands = %v", cmds)
	}
	d.finish()
	if len(f.commands()) != 2 {
		t.Fatalf("cleanup dropped again: %v", f.commands())
	}
}

func TestDDLCleanupDropsCreatedIndexesOnly(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[
		{"database":"airline","collection":"flights","operation":"createIndex","keys":{"gate":1},"name":"new_idx"},
		{"database":"airline","collection":"flights","operation":"createIndex","keys":{"x":1},"name":"old_idx"},
		{"database":"airline","collection":"tmp_<seq>","operation":"createCollection"}
	]`, nil)
	f.existing["old_idx"] = true
	d.startForTest(func() {})
	for _, def := range d.defs {
		d.runStatement(def)
	}
	d.finish()
	var drops []string
	for _, c := range f.commands() {
		if strings.Contains(c, ":dropIndexes:") || strings.Contains(c, ":drop:") {
			drops = append(drops, c)
		}
	}
	if len(drops) != 2 || !strings.HasPrefix(drops[0], "airline:drop:drop=tmp_") || drops[1] != "airline:dropIndexes:dropIndexes=flights,index=new_idx" {
		t.Fatalf("cleanup drops = %v (old_idx existed before and must stay)", drops)
	}
}

func TestDDLRevertWaitsForARunningStatement(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"database":"airline","collection":"flights","operation":"renameCollection","to":"f2","revert":{"after":"0s"}}]`, nil)
	d.startForTest(func() {})
	d.sem <- struct{}{} // a statement is running
	d.runStatement(d.defs[0])
	time.Sleep(50 * time.Millisecond)
	if n := len(f.commands()); n != 1 {
		t.Fatalf("revert ran while the only slot was busy: %v", f.commands())
	}
	<-d.sem
	deadline := time.Now().Add(2 * time.Second)
	for len(f.commands()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d.current("airline", "flights") != "flights" {
		t.Fatalf("revert did not run once the slot was free: %v", f.commands())
	}
	d.finish()
}

func TestDDLOnErrorStopCancelsTheRun(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"label":"idx","database":"airline","collection":"flights","operation":"createIndex","keys":{"a":1}}]`, func(c *config.DDLWorkloadConfig) { c.OnError = config.DDLOnErrorStop })
	f.fail["createIndexes"] = errors.New("no space")
	cancelled := false
	d.startForTest(func() { cancelled = true })
	d.runStatement(d.defs[0])
	if !cancelled || d.Err() == nil || !strings.Contains(d.Err().Error(), "no space") {
		t.Fatalf("cancelled=%v err=%v", cancelled, d.Err())
	}
}

func TestDDLRunSchedulesStatementsAndFinishWaits(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"database":"airline","collection":"flights","operation":"collMod","options":{"validationLevel":"off"}}]`, func(c *config.DDLWorkloadConfig) {
		c.Interval, c.StartAfter, c.StopBefore = "20ms", "0s", "0s"
	})
	d.timing, _ = d.cfg.Timing()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	d.run(ctx, 200*time.Millisecond, cancel)
	<-ctx.Done()
	d.finish()
	n := len(f.commands())
	if n < 3 || n > 10 {
		t.Fatalf("%d statements in 200ms at a 20ms interval", n)
	}
}

func TestDDLRewritePipeline(t *testing.T) {
	d, _ := newTestDDLRuntime(t, `[{"database":"airline","collection":"crew","operation":"renameCollection","to":"crew_2"}]`, nil)
	pipeline := []interface{}{
		map[string]interface{}{"$lookup": map[string]interface{}{"from": "crew", "as": "c"}},
		map[string]interface{}{"$unionWith": "crew"},
		map[string]interface{}{"$facet": map[string]interface{}{"x": []interface{}{map[string]interface{}{"$lookup": map[string]interface{}{"from": "crew"}}}}},
		bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: bson.D{{Key: "db", Value: "other"}, {Key: "coll", Value: "crew"}}}}}},
		map[string]interface{}{"$out": "flights"},
	}
	if got := d.rewritePipeline("airline", pipeline); !reflect.DeepEqual(got, pipeline) {
		t.Fatal("nothing renamed yet: the pipeline must be unchanged")
	}
	n := "crew_2"
	d.names["airline.crew"].Store(&n)
	got := d.rewritePipeline("airline", pipeline).([]interface{})
	if got[0].(map[string]interface{})["$lookup"].(map[string]interface{})["from"] != "crew_2" {
		t.Fatalf("$lookup not rewritten: %v", got[0])
	}
	if got[1].(map[string]interface{})["$unionWith"] != "crew_2" {
		t.Fatalf("$unionWith not rewritten: %v", got[1])
	}
	inner := got[2].(map[string]interface{})["$facet"].(map[string]interface{})["x"].([]interface{})[0].(map[string]interface{})
	if inner["$lookup"].(map[string]interface{})["from"] != "crew_2" {
		t.Fatalf("nested $lookup not rewritten: %v", inner)
	}
	if !reflect.DeepEqual(got[3], pipeline[3]) {
		t.Fatalf("$merge into another database must stay: %v", got[3])
	}
	if got[4].(map[string]interface{})["$out"] != "flights" {
		t.Fatalf("not renamed collection changed: %v", got[4])
	}
	if pipeline[0].(map[string]interface{})["$lookup"].(map[string]interface{})["from"] != "crew" {
		t.Fatal("the original pipeline (used for shapes) was modified")
	}
}

func TestNilDDLRuntimeIsANoOp(t *testing.T) {
	var d *ddlRuntime
	col := config.CollectionDefinition{DatabaseName: "airline", Name: "flights"}
	d.enter(col)()
	d.enterAll()()
	d.finish()
	if d.renames(col) || d.current("airline", "flights") != "flights" || d.Err() != nil {
		t.Fatal("nil runtime must change nothing")
	}
	p := []interface{}{map[string]interface{}{"$lookup": map[string]interface{}{"from": "x"}}}
	if !reflect.DeepEqual(d.rewritePipeline("airline", p), p) {
		t.Fatal("nil runtime rewrote a pipeline")
	}
	client, _ := mongo.Connect()
	db := client.Database("airline")
	if d.collection(db, col).Name() != getCollectionHandle(db, col).Name() {
		t.Fatal("nil runtime must use the definition's name")
	}
	got, err := newDDLRuntime(context.Background(), nil, nil, &config.AppConfig{}, nil, nil)
	if got != nil || err != nil {
		t.Fatalf("disabled DDL: runtime %v, err %v", got, err)
	}
}

func TestDDLStatementsFeedLatencySplitAndChartMarkers(t *testing.T) {
	d, f := newTestDDLRuntime(t, `[{"label":"swap","database":"airline","collection":"flights","operation":"renameCollection","to":"f2"},
		{"label":"bad","database":"airline","collection":"flights","operation":"collMod","options":{"validationLevel":"off"}}]`, func(c *config.DDLWorkloadConfig) { c.RenameMode = config.DDLRenameLive })
	c := d.collector
	c.EnableDDLLatency()
	d.startForTest(func() {})
	f.sent = make(chan struct{}, 1)
	f.block = make(chan struct{})
	c.Track("find", time.Microsecond) // no DDL yet
	done := make(chan struct{})
	go func() { d.runStatement(d.defs[0]); close(done) }()
	<-f.sent
	c.Track("find", time.Microsecond) // the rename is running
	close(f.block)
	<-done
	f.fail["collMod"] = errors.New("boom")
	d.runStatement(d.defs[1])
	d.finish()

	cmp := c.DDLLatency()
	if cmp == nil || cmp.BusySec <= 0 {
		t.Fatalf("no DDL busy time: %+v", cmp)
	}
	if find := cmp.Rows[1]; find.Op != "find" || find.During.Ops != 1 || find.Outside.Ops != 1 {
		t.Fatalf("find split = %+v", cmp.Rows)
	}
	c.AddUIChartSample(stats.UIChartSample{Elapsed: 1})
	pts := c.UIChartHistory(0)
	marker := pts[len(pts)-1].Marker
	for _, want := range []string{"DDL swap", "DDL bad", "DDL failed: bad"} {
		if !strings.Contains(marker, want) {
			t.Errorf("marker %q lacks %q", marker, want)
		}
	}
	if strings.Contains(marker, "revert") || strings.Contains(marker, "DDL done") {
		t.Errorf("unexpected marker %q (the rename back in finish and short statements are not marked)", marker)
	}
}

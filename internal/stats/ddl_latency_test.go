package stats

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) set(sec float64) {
	f.mu.Lock()
	f.t = time.Unix(1000, 0).Add(time.Duration(sec * float64(time.Second)))
	f.mu.Unlock()
}

func TestDDLLatencyOffByDefault(t *testing.T) {
	c := NewCollector()
	c.Track("find", time.Millisecond)
	c.BeginDDL()()
	if c.DDLLatency() != nil {
		t.Fatal("the comparison must stay off until EnableDDLLatency")
	}
	var nilC *Collector
	nilC.BeginDDL()()
	nilC.EnableDDLLatency()
}

func TestDDLLatencySplitsOperationsThatOverlapDDL(t *testing.T) {
	clk := &fakeClock{}
	clk.set(0)
	c := NewCollector()
	c.ddlLat.now = clk.now
	c.EnableDDLLatency()

	c.Track("find", 2*time.Millisecond) // before any DDL: outside
	clk.set(5)
	end := c.BeginDDL()
	c.Track("find", 40*time.Millisecond)     // DDL running: during
	c.Add("insert", 10, 30*time.Millisecond) // batch: during
	c.Track("upsert", 50*time.Millisecond)   // counted as update
	clk.set(10)
	end()
	end() // a second call is ignored
	clk.set(10.5)
	c.Track("find", 1*time.Second) // started at 9.5, before the DDL ended: during
	clk.set(12)
	c.Track("find", 1*time.Second) // started at 11: outside
	c.Track("transaction", 3*time.Millisecond)

	cmp := c.DDLLatency()
	if cmp == nil || cmp.BusySec != 5 {
		t.Fatalf("busy = %+v, want 5s", cmp)
	}
	rows := map[string]DDLLatencyRow{}
	var order []string
	for _, r := range cmp.Rows {
		rows[r.Op] = r
		order = append(order, r.Op)
	}
	if strings.Join(order, ",") != "total,find,insert,update,transaction" {
		t.Fatalf("rows = %v (types that never ran are left out)", order)
	}
	if f := rows["find"]; f.During.Ops != 2 || f.Outside.Ops != 2 {
		t.Fatalf("find = %+v", f)
	}
	if r := rows["insert"]; r.During.Ops != 10 || r.Outside.Ops != 0 || r.During.AvgMs != 30 {
		t.Fatalf("insert = %+v", r)
	}
	if r := rows["update"]; r.During.Ops != 1 || r.During.P99Ms != 50 {
		t.Fatalf("update = %+v", r)
	}
	if r := rows["total"]; r.During.Ops != 13 || r.Outside.Ops != 3 {
		t.Fatalf("total = %+v", r)
	}
	if got := cmp.DDLShare(20); got != 25 {
		t.Fatalf("share = %v", got)
	}
	if got := cmp.DDLShare(2); got != 100 {
		t.Fatalf("share is capped at 100, got %v", got)
	}

	// A running statement counts in the busy time so far.
	clk.set(20)
	end = c.BeginDDL()
	clk.set(23)
	if got := c.DDLLatency().BusySec; got != 8 {
		t.Fatalf("busy with a running statement = %v, want 8", got)
	}
	end()
}

func TestDDLLatencyChangeAndTable(t *testing.T) {
	row := DDLLatencyRow{Op: "find", During: DDLLatencyStats{Ops: 4, AvgMs: 9, P95Ms: 12, P99Ms: 27}, Outside: DDLLatencyStats{Ops: 100, AvgMs: 3, P95Ms: 8, P99Ms: 20}}
	if got := DDLLatencyChange(row); got != "+35%" {
		t.Fatalf("change = %q", got)
	}
	for name, r := range map[string]DDLLatencyRow{
		"no ops during":  {During: DDLLatencyStats{}, Outside: row.Outside},
		"no ops outside": {During: row.During},
		"zero outside":   {During: row.During, Outside: DDLLatencyStats{Ops: 3}},
	} {
		if got := DDLLatencyChange(r); got != "n/a" {
			t.Errorf("%s: %q", name, got)
		}
	}
	var buf bytes.Buffer
	WriteDDLLatency(&buf, &DDLLatencyComparison{BusySec: 12, Rows: []DDLLatencyRow{row, {Op: "insert", Outside: DDLLatencyStats{Ops: 5, AvgMs: 1, P95Ms: 1, P99Ms: 2}}}}, 60)
	out := buf.String()
	for _, want := range []string{"DDL ran 12.0s, 20% of the workload time", "find", "27.00ms", "+35%", "insert  0", "n/a"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	if FormatDDLShare(0.3) != "<1%" || FormatDDLShare(0) != "0%" || FormatDDLShare(12.4) != "12%" {
		t.Fatal("share format")
	}
	buf.Reset()
	WriteDDLLatency(&buf, nil, 60)
	if buf.Len() != 0 {
		t.Fatal("nothing to write without a comparison")
	}
}

func TestDDLLatencyConcurrent(t *testing.T) {
	c := NewCollector()
	c.EnableDDLLatency()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				c.Track("find", time.Millisecond)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				c.BeginDDL()()
				_ = c.DDLLatency()
			}
		}()
	}
	wg.Wait()
	cmp := c.DDLLatency()
	if cmp.Rows[0].During.Ops+cmp.Rows[0].Outside.Ops != 2000 {
		t.Fatalf("lost operations: %+v", cmp.Rows[0])
	}
}

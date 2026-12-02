package oplogimport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/datagen"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Hand-built entries cover what a single-node fixture cannot produce:
// partial and prepared transactions, aborts, chunk migrations.

func generate(f config.CollectionField) interface{} { return datagen.RandomValue(f) }

func entries(t testing.TB, docs ...bson.D) []Input {
	t.Helper()
	var buf bytes.Buffer
	for _, d := range docs {
		b, err := bson.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
	}
	return []Input{{Name: "entries.bson", R: &buf}}
}

var lsid = bson.D{{Key: "id", Value: bson.Binary{Subtype: 4, Data: bytes.Repeat([]byte{7}, 16)}}}

func ts(sec uint32) bson.Timestamp { return bson.Timestamp{T: sec, I: 1} }

func insert(ns string, id int32, sec uint32) bson.D {
	return bson.D{{Key: "op", Value: "i"}, {Key: "ns", Value: ns}, {Key: "ts", Value: ts(sec)},
		{Key: "o", Value: bson.D{{Key: "_id", Value: id}, {Key: "v", Value: id}}}}
}

func innerInsert(ns string, id int32) bson.D {
	return bson.D{{Key: "op", Value: "i"}, {Key: "ns", Value: ns}, {Key: "o", Value: bson.D{{Key: "_id", Value: id}}}}
}

func txnEntry(n int64, sec uint32, extra bson.D, ops ...bson.D) bson.D {
	arr := bson.A{}
	for _, o := range ops {
		arr = append(arr, o)
	}
	o := append(bson.D{{Key: "applyOps", Value: arr}}, extra...)
	return bson.D{{Key: "lsid", Value: lsid}, {Key: "txnNumber", Value: n}, {Key: "op", Value: "c"},
		{Key: "ns", Value: "admin.$cmd"}, {Key: "ts", Value: ts(sec)}, {Key: "o", Value: o}}
}

func txnCommand(n int64, sec uint32, cmd string) bson.D {
	return bson.D{{Key: "lsid", Value: lsid}, {Key: "txnNumber", Value: n}, {Key: "op", Value: "c"},
		{Key: "ns", Value: "admin.$cmd"}, {Key: "ts", Value: ts(sec)}, {Key: "o", Value: bson.D{{Key: cmd, Value: 1}}}}
}

func TestTransactions(t *testing.T) {
	partial := bson.D{{Key: "partialTxn", Value: true}}
	prepare := bson.D{{Key: "prepare", Value: true}}
	in := entries(t,
		// A large unprepared transaction: partial entries, then the commit.
		txnEntry(1, 10, partial, innerInsert("app.a", 1), innerInsert("app.a", 2)),
		txnEntry(1, 10, nil, innerInsert("app.b", 3)),
		// A prepared transaction that commits.
		txnEntry(2, 11, prepare, innerInsert("app.a", 4)),
		txnCommand(2, 12, "commitTransaction"),
		// A prepared transaction that aborts: its write never happened.
		txnEntry(3, 13, prepare, innerInsert("app.a", 5), innerInsert("app.a", 6)),
		txnCommand(3, 14, "abortTransaction"),
		// Never finished in this oplog.
		txnEntry(4, 15, partial, innerInsert("app.a", 7)),
	)
	rep, err := Scan(in)
	if err != nil {
		t.Fatal(err)
	}
	a, b := summary(t, rep, "app.a"), summary(t, rep, "app.b")
	if a.Inserts != 3 || a.Transactions != 2 || a.TransactionOps != 3 || b.Inserts != 1 || b.Transactions != 1 {
		t.Fatalf("a = %+v, b = %+v", a, b)
	}
	if rep.SkippedByReason[SkipAbortedTransaction] != 2 || rep.SkippedByReason[SkipIncompleteTxn] != 1 {
		t.Fatalf("skipped = %v", rep.SkippedByReason)
	}
}

func TestSkippedEntries(t *testing.T) {
	migrate := insert("app.a", 1, 1)
	migrate = append(migrate, bson.E{Key: "fromMigrate", Value: true})
	in := entries(t,
		insert("app.a", 2, 1),
		migrate,
		bson.D{{Key: "op", Value: "n"}, {Key: "ns", Value: ""}, {Key: "o", Value: bson.D{{Key: "msg", Value: "periodic noop"}}}},
		insert("config.transactions", 1, 1),
		insert("app.system.views", 1, 1),
		bson.D{{Key: "op", Value: "x"}, {Key: "ns", Value: "app.a"}},
		bson.D{{Key: "op", Value: "i"}, {Key: "ns", Value: "app.a"}}, // no o
	)
	rep, err := Scan(in)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]uint64{SkipFromMigrate: 1, SkipNoop: 1, SkipInternalNamespace: 2, SkipUnknownOp: 1, SkipMalformed: 1}
	for k, v := range want {
		if rep.SkippedByReason[k] != v {
			t.Fatalf("%s = %d, want %d (all %v)", k, rep.SkippedByReason[k], v, rep.SkippedByReason)
		}
	}
	if s := summary(t, rep, "app.a"); s.Inserts != 1 {
		t.Fatalf("app.a = %+v", s)
	}
}

func TestDiffPaths(t *testing.T) {
	update := func(id int32, diff bson.D) bson.D {
		return bson.D{{Key: "op", Value: "u"}, {Key: "ns", Value: "app.a"}, {Key: "ts", Value: ts(2)},
			{Key: "o", Value: bson.D{{Key: "$v", Value: int32(2)}, {Key: "diff", Value: diff}}},
			{Key: "o2", Value: bson.D{{Key: "_id", Value: id}, {Key: "region", Value: "x"}}}}
	}
	in := entries(t,
		bson.D{{Key: "op", Value: "i"}, {Key: "ns", Value: "app.a"}, {Key: "ts", Value: ts(1)}, {Key: "o", Value: bson.D{
			{Key: "_id", Value: int32(1)}, {Key: "region", Value: "x"},
			{Key: "a", Value: bson.D{{Key: "b", Value: bson.A{bson.D{{Key: "c", Value: int32(1)}}}}}},
			{Key: "m", Value: bson.D{{Key: "2024", Value: int32(1)}}}}}},
		// Nested array diff: a.b.2 replaced, a.b.3.c set, then truncated (l).
		update(1, arrayDiff()),
		// Numeric key of a sub-document stays a field name; d unsets.
		update(1, bson.D{{Key: "sm", Value: bson.D{{Key: "u", Value: bson.D{{Key: "2024", Value: int32(2)}}}}}, {Key: "d", Value: bson.D{{Key: "old", Value: false}}}}),
		// $v:1 operators.
		bson.D{{Key: "op", Value: "u"}, {Key: "ns", Value: "app.a"}, {Key: "ts", Value: ts(3)},
			{Key: "o", Value: bson.D{{Key: "$set", Value: bson.D{{Key: "a.b.1.c", Value: int32(4)}}}}},
			{Key: "o2", Value: bson.D{{Key: "_id", Value: int32(1)}}}},
	)
	res, err := Analyze(in, Options{Namespaces: []string{"app.a"}})
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	withRegion := 0
	for _, q := range res.Queries {
		if q.Operation == "updateOne" {
			labels = append(labels, q.Label)
			if r, ok := q.Filter["region"]; ok {
				withRegion++
				if r != config.GeneratedValue {
					t.Fatalf("shard key filter = %v", q.Filter)
				}
			}
		}
	}
	if withRegion != 2 {
		t.Fatalf("%d update shapes filter on the shard key (region), want 2", withRegion)
	}
	got := strings.Join(labels, " | ")
	for _, want := range []string{"update: set a.b.0 (from oplog)", "update: set m.2024; unset old (from oplog)", "update: set a.b.0.c (from oplog)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("labels %q lack %q", got, want)
		}
	}
	if m := collection(t, res, "a").Fields["m"]; m.Type != "object" || m.Fields["2024"].Type != "int" {
		t.Fatalf("m = %+v", m)
	}
}

// arrayDiff is the $v:2 diff {sa: {sb: {a: true, l: 5, u2: {c: 9}, s3: {u: {c: 3}}}}}.
func arrayDiff() bson.D {
	s3 := bson.D{{Key: "u", Value: bson.D{{Key: "c", Value: int32(3)}}}}
	sb := bson.D{
		{Key: "a", Value: true},
		{Key: "l", Value: int32(5)},
		{Key: "u2", Value: bson.D{{Key: "c", Value: int32(9)}}},
		{Key: "s3", Value: s3},
	}
	sa := bson.D{{Key: "sb", Value: sb}}
	return bson.D{{Key: "sa", Value: sa}}
}

func TestDataAsFieldNames(t *testing.T) {
	var docs []bson.D
	for i := 0; i < 150; i++ {
		docs = append(docs, bson.D{{Key: "op", Value: "i"}, {Key: "ns", Value: "app.users"}, {Key: "ts", Value: ts(1)},
			{Key: "o", Value: bson.D{{Key: "_id", Value: int32(i)},
				{Key: "seen", Value: bson.D{{Key: fmt.Sprintf("secret%d@mail", i), Value: true}}}}}})
	}
	docs = append(docs, bson.D{{Key: "op", Value: "u"}, {Key: "ns", Value: "app.users"}, {Key: "ts", Value: ts(2)},
		{Key: "o", Value: bson.D{{Key: "$set", Value: bson.D{{Key: "seen.secret999@mail", Value: true}}}}},
		{Key: "o2", Value: bson.D{{Key: "_id", Value: int32(1)}}}})
	res, err := Analyze(entries(t, docs...), Options{Namespaces: []string{"app.users"}})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(res)
	if strings.Contains(string(out), "secret") {
		t.Fatalf("a key that is data reached the output: %s", out)
	}
	if f := collection(t, res, "users").Fields["seen"]; f.Type != "object" || len(f.Fields) != 0 {
		t.Fatalf("seen = %+v", f)
	}
	found := false
	for _, q := range res.Queries {
		if q.Operation == "updateOne" {
			found = q.Update["$set"].(map[string]interface{})["seen"] == config.GeneratedValue
		}
	}
	if !found || len(res.Report.Warnings) == 0 {
		t.Fatalf("queries %+v warnings %v", res.Queries, res.Report.Warnings)
	}
}

func TestBatchedInsertsAreNotTransactions(t *testing.T) {
	batch := txnEntry(1, 1, nil, innerInsert("app.a", 1), innerInsert("app.a", 2))
	batch = append(batch, bson.E{Key: "multiOpType", Value: int32(1)})
	rep, err := Scan(entries(t, batch))
	if err != nil {
		t.Fatal(err)
	}
	if s := summary(t, rep, "app.a"); s.Inserts != 2 || s.Transactions != 0 {
		t.Fatalf("app.a = %+v", s)
	}
}

// oplogStream writes n generated entries over 1,000 namespaces' worth of
// distinct documents without holding them.
func oplogStream(n int) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < n; i++ {
			var d bson.D
			id := bson.NewObjectID()
			switch i % 3 {
			case 0:
				d = bson.D{{Key: "op", Value: "i"}, {Key: "ns", Value: "app.big"}, {Key: "ts", Value: ts(uint32(i))},
					{Key: "o", Value: bson.D{{Key: "_id", Value: id}, {Key: "name", Value: fmt.Sprintf("n%d", i)}, {Key: "pad", Value: strings.Repeat("x", 512)}}}}
			case 1:
				d = bson.D{{Key: "op", Value: "u"}, {Key: "ns", Value: "app.big"}, {Key: "ts", Value: ts(uint32(i))},
					{Key: "o", Value: bson.D{{Key: "$v", Value: int32(2)}, {Key: "diff", Value: bson.D{{Key: "u", Value: bson.D{{Key: "name", Value: fmt.Sprintf("u%d", i)}}}}}}},
					{Key: "o2", Value: bson.D{{Key: "_id", Value: id}}}}
			default:
				d = bson.D{{Key: "op", Value: "d"}, {Key: "ns", Value: "app.big"}, {Key: "ts", Value: ts(uint32(i))},
					{Key: "o", Value: bson.D{{Key: "_id", Value: id}}}}
			}
			b, _ := bson.Marshal(d)
			if _, err := pw.Write(b); err != nil {
				return
			}
		}
		pw.Close()
	}()
	return pr
}

// BenchmarkAnalyzeMemory streams a large oplog; heap-MiB stays flat as the
// entry count grows (aggregates only).
func BenchmarkAnalyzeMemory(b *testing.B) {
	for _, n := range []int{100_000, 400_000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				var peak uint64
				done := make(chan struct{})
				sampled := make(chan struct{})
				go func() {
					defer close(sampled)
					tick := time.NewTicker(10 * time.Millisecond)
					defer tick.Stop()
					var ms runtime.MemStats
					for {
						runtime.ReadMemStats(&ms)
						if ms.HeapInuse > peak {
							peak = ms.HeapInuse
						}
						select {
						case <-done:
							return
						case <-tick.C:
						}
					}
				}()
				if _, err := Analyze([]Input{{Name: "big", R: oplogStream(n)}}, Options{Namespaces: []string{"app.big"}}); err != nil {
					b.Fatal(err)
				}
				close(done)
				<-sampled
				b.ReportMetric(float64(peak)/(1<<20), "heap-MiB")
			}
		})
	}
}

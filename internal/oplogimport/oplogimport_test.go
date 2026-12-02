package oplogimport

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The fixture is a real oplog (MongoDB 8.0) written by testdata/gen_fixture.js.

func fixtureBytes(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixture(t *testing.T, name string) []Input {
	return []Input{{Name: name, R: bytes.NewReader(fixtureBytes(t, name))}}
}

func summary(t *testing.T, rep *ScanReport, ns string) NamespaceSummary {
	t.Helper()
	for _, s := range rep.Namespaces {
		if s.Namespace == ns {
			return s
		}
	}
	t.Fatalf("namespace %s not in scan: %+v", ns, rep.Namespaces)
	return NamespaceSummary{}
}

func TestScanFixture(t *testing.T) {
	rep, err := Scan(fixture(t, "oplog.bson"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(rep.Formats, ","); got != FormatBSON {
		t.Fatalf("formats = %s", got)
	}
	orders := summary(t, rep, "shop.orders")
	// 60 batched inserts (one multiOpType applyOps) + 3 in transactions;
	// 55 updates outside transactions + 2 inside; 5 deletes.
	if orders.Inserts != 63 || orders.Updates != 57 || orders.Deletes != 5 {
		t.Fatalf("shop.orders = %+v", orders)
	}
	if orders.Transactions != 3 || orders.TransactionOps != 5 {
		t.Fatalf("shop.orders transactions = %d ops %d", orders.Transactions, orders.TransactionOps)
	}
	customers := summary(t, rep, "shop.customers")
	if customers.Inserts != 10 || customers.Updates != 3 || customers.Transactions != 3 {
		t.Fatalf("shop.customers = %+v", customers)
	}
	if events := summary(t, rep, "analytics.events"); events.Inserts != 5 {
		t.Fatalf("analytics.events = %+v", events)
	}
	if len(rep.Namespaces) != 4 {
		t.Fatalf("namespaces = %+v (shop.tmp2 has only DDL and must not be listed)", rep.Namespaces)
	}
	for _, s := range rep.Namespaces {
		if isInternalNamespace(s.Namespace) {
			t.Fatalf("internal namespace listed: %s", s.Namespace)
		}
	}
	want := map[string]uint64{"createIndexes": 1, "startIndexBuild": 3, "commitIndexBuild": 3, "renameCollection": 1, "drop": 1, "collMod": 1, "create": 4}
	for cmd, n := range want {
		if rep.DDLByCommand[cmd] != n {
			t.Fatalf("DDL %s = %d, want %d (all: %v)", cmd, rep.DDLByCommand[cmd], n, rep.DDLByCommand)
		}
	}
	if rep.SkippedByReason[SkipInternalNamespace] == 0 {
		t.Fatalf("index build bookkeeping in config.system.indexBuilds should be skipped: %v", rep.SkippedByReason)
	}
}

func TestFormatsGiveTheSameScan(t *testing.T) {
	want, err := Scan(fixture(t, "oplog.bson"))
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(fixtureBytes(t, "oplog.bson"))
	zw.Close()

	// A JSON array of the same entries (mongoexport --jsonArray).
	var arr bytes.Buffer
	arr.WriteString("[\n")
	sc := bufio.NewScanner(bytes.NewReader(fixtureBytes(t, "oplog.ndjson")))
	sc.Buffer(make([]byte, 0, 1<<20), 1<<24)
	for first := true; sc.Scan(); first = false {
		if !first {
			arr.WriteString(",\n")
		}
		arr.Write(sc.Bytes())
	}
	arr.WriteString("\n]\n")

	cases := map[string]Input{
		"ndjson": {Name: "oplog.ndjson", R: bytes.NewReader(fixtureBytes(t, "oplog.ndjson"))},
		"gzip":   {Name: "oplog.bson.gz", R: bytes.NewReader(gz.Bytes())},
		"array":  {Name: "oplog.json", R: bytes.NewReader(arr.Bytes())},
	}
	for name, in := range cases {
		got, err := Scan([]Input{in})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Entries != want.Entries {
			t.Fatalf("%s: entries %d, want %d", name, got.Entries, want.Entries)
		}
		g, _ := json.Marshal(got.Namespaces)
		w, _ := json.Marshal(want.Namespaces)
		if !bytes.Equal(g, w) {
			t.Fatalf("%s: namespaces differ\n got %s\nwant %s", name, g, w)
		}
	}
}

func analyzeFixture(t *testing.T, namespaces ...string) *Result {
	t.Helper()
	res, err := Analyze(fixture(t, "oplog.bson"), Options{Namespaces: namespaces})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func collection(t *testing.T, res *Result, name string) config.CollectionDefinition {
	t.Helper()
	for _, c := range res.Collections {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("collection %s not derived", name)
	return config.CollectionDefinition{}
}

func TestAnalyzeDerivesCollections(t *testing.T) {
	res := analyzeFixture(t, "shop.orders", "shop.customers")
	if len(res.Collections) != 2 {
		t.Fatalf("collections = %d", len(res.Collections))
	}
	orders := collection(t, res, "orders")
	if orders.DatabaseName != "shop" {
		t.Fatalf("database name changed: %q", orders.DatabaseName)
	}
	if got := orders.Fields["_id"]; got.Type != "objectid" {
		t.Fatalf("_id = %+v", got)
	}
	f := orders.Fields
	if got := f["customer_email"]; got.Type != "string" || len(got.Template) < 12 || len(got.Enum) != 0 {
		t.Fatalf("customer_email (unique index) = %+v", got)
	}
	if got := f["status"]; got.Type != "string" || len(got.Enum) != 3 || got.Enum[0] != "value_1" {
		t.Fatalf("status = %+v", got)
	}
	// 0..6, and $inc reaches 7: eight categories.
	if got := f["qty"]; got.Type != "int" || *got.Min != 1 || *got.Max != 8 {
		t.Fatalf("qty = %+v", got)
	}
	if got := f["total"]; got.Type != "double" || *got.Min != 0 || *got.Max != 999999 {
		t.Fatalf("total = %+v", got)
	}
	// created has a TTL index (3600 s): dates within half its lifetime.
	if got := f["created"]; got.Type != "date" || got.MaxAgeSeconds != 1800 {
		t.Fatalf("created = %+v", got)
	}
	if got := f["archived"]; got.Type != "bool" {
		t.Fatalf("archived = %+v", got)
	}
	items := f["items"]
	if items.Type != "array" || items.Items == nil || items.Items.Type != "object" || items.Items.Fields["price"].Type != "decimal" {
		t.Fatalf("items = %+v", items)
	}
	if got := f["address"].Fields["zip"]; got.Provider != "zip" {
		t.Fatalf("address.zip = %+v", got)
	}
	// prefs uses emails as keys: kept as a sub-document without its keys.
	if got := f["prefs"]; got.Type != "object" || len(got.Fields) != 0 {
		t.Fatalf("prefs = %+v", got)
	}
	// 51 distinct documents are updated or deleted (estimate).
	if n := *orders.DocumentsCount; n < 49 || n > 53 {
		t.Fatalf("orders documentsCount = %d", n)
	}

	// 63 inserts, 57 updates, 5 deletes.
	if orders.Weight != 125 || *orders.OperationMix != (config.OperationMix{Insert: 50, Update: 46, Delete: 4}) {
		t.Fatalf("orders weight %d mix %+v", orders.Weight, *orders.OperationMix)
	}

	customers := collection(t, res, "customers")
	// 10 inserts, 3 updates.
	if customers.Weight != 13 || *customers.OperationMix != (config.OperationMix{Insert: 77, Update: 23}) {
		t.Fatalf("customers weight %d mix %+v", customers.Weight, *customers.OperationMix)
	}
	if got := customers.Fields["_id"]; got.Type != "int" || *got.Min != 0 {
		t.Fatalf("customers _id = %+v", got)
	}
	if got := customers.Fields["name"]; got.Provider != "name" {
		t.Fatalf("customers name = %+v", got)
	}
	if n := *customers.DocumentsCount; n != 3 {
		t.Fatalf("customers documentsCount = %d", n)
	}
}

func TestAnalyzeDerivesIndexes(t *testing.T) {
	res := analyzeFixture(t, "shop.orders")
	byName := map[string]config.IndexDefinition{}
	for _, ix := range collection(t, res, "orders").Indexes {
		byName[ix.Name] = ix
	}
	if ix := byName["customer_email_1"]; !ix.Unique || len(ix.Keys) != 1 || ix.Keys[0].Field != "customer_email" {
		t.Fatalf("unique index = %+v", ix)
	}
	if ix := byName["created_ttl"]; ix.ExpireAfterSeconds == nil || *ix.ExpireAfterSeconds != 3600 {
		t.Fatalf("ttl index = %+v", ix)
	}
	ix := byName["status_created_partial"]
	if len(ix.Keys) != 2 || ix.Keys[1].Value != int32(-1) {
		t.Fatalf("compound index keys = %+v", ix.Keys)
	}
	// The equality value maps to the generated value of the same category.
	if string(ix.PartialFilterExpression) != `{"status":"value_1"}` {
		t.Fatalf("partial filter = %s", ix.PartialFilterExpression)
	}
	// A range on a non-category field cannot be expressed without values.
	if ix := byName["total_partial_range"]; ix.PartialFilterExpression != nil {
		t.Fatalf("range partial filter kept: %s", ix.PartialFilterExpression)
	}
	var dropped []string
	for _, nr := range res.Report.Namespaces {
		for _, ir := range nr.Indexes {
			if ir.Name == "total_partial_range" {
				dropped = ir.Dropped
			}
		}
	}
	if len(dropped) != 1 || dropped[0] != "partialFilterExpression" {
		t.Fatalf("dropped options = %v", dropped)
	}
}

func TestAnalyzeDerivesQueries(t *testing.T) {
	res := analyzeFixture(t, "shop.orders")
	byLabel := map[string][]config.QueryDefinition{}
	for _, q := range res.Queries {
		byLabel[q.Label] = append(byLabel[q.Label], q)
	}
	check := func(label string, weight int) config.QueryDefinition {
		t.Helper()
		qs := byLabel[label+" (from oplog)"]
		if len(qs) != 2 {
			t.Fatalf("%q: %d queries (labels: %v)", label, len(qs), keys(byLabel))
		}
		for _, q := range qs {
			if q.Weight != weight {
				t.Fatalf("%q weight = %d, want %d", label, q.Weight, weight)
			}
			if q.Filter["_id"] != config.GeneratedValue || q.Database != "shop" || q.Collection != "orders" {
				t.Fatalf("%q = %+v", label, q)
			}
		}
		if qs[0].Operation == qs[1].Operation {
			t.Fatalf("%q: want a one-document and a many-document query", label)
		}
		return qs[0]
	}
	// $inc qty with $set status; where status was already shipped only qty changed.
	q := check("update: set qty, status", 13)
	check("update: set qty", 7)
	if set := q.Update["$set"].(map[string]interface{}); set["qty"] != config.GeneratedValue || set["status"] != config.GeneratedValue {
		t.Fatalf("update = %v", q.Update)
	}
	check("update: set address.city", 10)
	check("update: set items.0", 5) // $push: array diff u1
	check("update: set items.0.sku", 3)
	check("update: set archived", 15)
	check("update: set status", 2) // inside transactions
	check("update: unset prefs", 1)
	check("update: set customer_email, qty, status, total", 1) // replacement
	check("delete by _id", 5)
	if qs := byLabel["insert (from oplog)"]; len(qs) != 1 || qs[0].Operation != "insert" {
		t.Fatalf("insert query = %v", qs)
	}
}

func keys(m map[string][]config.QueryDefinition) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestAnalyzeSettings(t *testing.T) {
	s := analyzeFixture(t, "shop.orders", "shop.customers").Settings
	if s.InsertPercent+s.UpdatePercent+s.DeletePercent+s.TransactionPercent != 100 || s.FindPercent != 0 || s.AggregatePercent != 0 {
		t.Fatalf("mix = %+v", s)
	}
	// 73 inserts, 60 updates, 5 deletes; 3 transactions of 8 operations.
	if !s.UseTransactions || s.TransactionPercent != 2 || s.MaxTransactionOps != 4 {
		t.Fatalf("transactions = %+v", s)
	}
	if s.InsertPercent != 52 || s.UpdatePercent != 43 || s.DeletePercent != 3 {
		t.Fatalf("mix = %+v", s)
	}
	if !s.DropCollections || s.SkipSeed {
		t.Fatalf("seeding settings = %+v", s)
	}
}

// TestNoCustomerValues proves that no value written by gen_fixture.js reaches
// the result: every such string contains "canary", the numbers are canary
// numbers, and every ObjectId of the fixture is listed.
func TestNoCustomerValues(t *testing.T) {
	res := analyzeFixture(t, "shop.*")
	out, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ToLower(string(out))
	for _, canary := range []string{"canary", "example.test", "987654", "987000", "987777", "31337", "424242"} {
		if strings.Contains(text, canary) {
			i := strings.Index(text, canary)
			t.Fatalf("output contains %q: ...%s...", canary, text[max(0, i-80):min(len(text), i+80)])
		}
	}
	oids := regexp.MustCompile(`"\$oid":"([0-9a-f]{24})"`).FindAllStringSubmatch(string(fixtureBytes(t, "oplog.ndjson")), -1)
	if len(oids) < 60 {
		t.Fatalf("fixture has %d ObjectIds", len(oids))
	}
	for _, m := range oids {
		if strings.Contains(text, m[1]) {
			t.Fatalf("output contains ObjectId %s", m[1])
		}
	}
}

func TestAnalyzeKeepsNamesAndRoundTrips(t *testing.T) {
	res := analyzeFixture(t, "shop.*")
	cb, _ := json.Marshal(res.Collections)
	qb, _ := json.Marshal(res.Queries)
	cols, err := config.ParseCollectionsBytes(cb)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ValidateCollectionDefinitions(cols.Collections); err != nil {
		t.Fatal(err)
	}
	qs, err := config.ParseQueriesBytes(qb)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.NormalizeAndValidateQueries(qs.Queries); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ValidateAndBindQueriesToCollections(qs.Queries, cols.Collections); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cols.Collections {
		names = append(names, c.DatabaseName+"."+c.Name)
		if c.DocumentsCount == nil {
			t.Fatalf("%s: documentsCount lost", c.Name)
		}
	}
	// shop.tmp2 only has DDL (it was renamed and dropped): no collection.
	if got := strings.Join(names, ","); got != "shop.customers,shop.orders,shop.tmp" {
		t.Fatalf("collections = %s", got)
	}
	for _, q := range qs.Queries {
		if q.Weight == 0 && q.Operation != "insert" {
			t.Fatalf("weight lost: %+v", q)
		}
	}
	if res.Report.DDLNotUsed["drop"] != 1 || res.Report.DDLNotUsed["renameCollection"] != 1 {
		t.Fatalf("DDL not used = %v", res.Report.DDLNotUsed)
	}
	if res.Report.Note == "" {
		t.Fatal("missing note")
	}
}

func TestAnalyzeSelection(t *testing.T) {
	in := func() []Input { return fixture(t, "oplog.bson") }
	if _, err := Analyze(in(), Options{}); !errors.Is(err, ErrNoNamespaces) {
		t.Fatalf("no namespaces: %v", err)
	}
	for _, bad := range []string{"shop", "shop.ord*", "*.orders", ".orders"} {
		if _, err := Analyze(in(), Options{Namespaces: []string{bad}}); err == nil {
			t.Fatalf("pattern %q accepted", bad)
		}
	}
	if _, err := Analyze(in(), Options{Namespaces: []string{"shop.missing"}}); err == nil || !strings.Contains(err.Error(), "shop.missing") ||
		!strings.Contains(err.Error(), "analytics.events, shop.customers, shop.orders, shop.tmp") {
		t.Fatalf("unknown namespace: %v", err)
	}
	if _, err := Analyze(in(), Options{Namespaces: []string{"shop.tmp2"}}); !errors.Is(err, ErrNoOperations) {
		t.Fatalf("DDL-only namespace: %v", err)
	}
	res, err := Analyze(in(), Options{Namespaces: []string{"analytics.*"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Collections) != 1 || res.Collections[0].Name != "events" || res.Report.SkippedByReason[SkipNamespaceNotSelected] == 0 {
		t.Fatalf("analytics.* = %+v / %v", res.Collections, res.Report.SkippedByReason)
	}
	if s := res.Settings; s.InsertPercent != 100 || s.UseTransactions {
		t.Fatalf("insert-only settings = %+v", s)
	}
}

func TestAnalyzeGivenIndexSpecs(t *testing.T) {
	spec := func(d bson.D) IndexSpec {
		b, _ := bson.Marshal(d)
		return IndexSpec{Spec: b, Source: "file"}
	}
	given := map[string][]IndexSpec{"shop.customers": {
		spec(bson.D{{Key: "v", Value: 2}, {Key: "key", Value: bson.D{{Key: "_id", Value: 1}}}, {Key: "name", Value: "_id_"}}),
		spec(bson.D{{Key: "v", Value: 2}, {Key: "key", Value: bson.D{{Key: "tier", Value: 1}}}, {Key: "name", Value: "tier_1"},
			{Key: "partialFilterExpression", Value: bson.D{{Key: "name", Value: "Canary Person 1"}}}}),
	}}
	res, err := Analyze(fixture(t, "oplog.bson"), Options{Namespaces: []string{"shop.customers"}, IndexSpecs: given})
	if err != nil {
		t.Fatal(err)
	}
	ix := collection(t, res, "customers").Indexes
	if len(ix) != 1 || ix[0].Name != "tier_1" || ix[0].PartialFilterExpression != nil {
		t.Fatalf("indexes = %+v", ix)
	}
	if r := res.Report.Namespaces[0].Indexes; r[0].Source != "file" || len(r[0].Dropped) != 1 {
		t.Fatalf("index report = %+v", r)
	}
	if _, err := Analyze(fixture(t, "oplog.bson"), Options{Namespaces: []string{"shop.orders"}, IndexSpecs: given}); err == nil {
		t.Fatal("indexes for an unselected namespace accepted")
	}
}

func TestApportion(t *testing.T) {
	cases := []struct {
		total  int
		counts []uint64
		want   []int
	}{
		{100, []uint64{1, 1, 1}, []int{34, 33, 33}},
		{100, []uint64{1000, 1, 0}, []int{99, 1, 0}},
		{98, []uint64{73, 60, 5}, []int{52, 43, 3}},
		{100, []uint64{0, 0, 0}, []int{0, 0, 0}},
	}
	for _, c := range cases {
		got := apportion(c.total, c.counts)
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("apportion(%d, %v) = %v, want %v", c.total, c.counts, got, c.want)
			}
		}
	}
}

func TestMagnitudeBounds(t *testing.T) {
	for _, c := range []struct {
		v      float64
		lo, hi int
	}{{37, 0, 99}, {0, 0, 0}, {5, 0, 9}, {-3, -10, 0}, {999, 0, 999}, {1000, 0, 9999}} {
		if lo := lowerBound(c.v); c.v < 0 && lo != c.lo {
			t.Fatalf("lowerBound(%v) = %d", c.v, lo)
		}
		if hi := upperBound(c.v); c.v >= 0 && hi != c.hi {
			t.Fatalf("upperBound(%v) = %d", c.v, hi)
		}
	}
}

func TestHyperLogLog(t *testing.T) {
	for _, n := range []int{0, 1, 10, 1000, 100000} {
		var h hyperLogLog
		for i := 0; i < n; i++ {
			b, _ := bson.Marshal(bson.D{{Key: "_id", Value: int64(i)}})
			h.add(b)
			h.add(b) // duplicates do not count
		}
		est := float64(h.estimate())
		if diff := est - float64(n); diff > 0.02*float64(n)+1 || diff < -0.02*float64(n)-1 {
			t.Fatalf("estimate(%d) = %v", n, est)
		}
	}
}

func TestReadErrors(t *testing.T) {
	b := fixtureBytes(t, "oplog.bson")
	if _, err := Scan([]Input{{Name: "cut.bson", R: bytes.NewReader(b[:len(b)-10])}}); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("truncated BSON: %v", err)
	}
	if _, err := Scan([]Input{{Name: "empty", R: strings.NewReader("")}}); err == nil {
		t.Fatal("empty input accepted")
	}
	rep, err := Scan([]Input{{Name: "mixed.ndjson", R: strings.NewReader("not json\n" + strings.SplitN(string(fixtureBytes(t, "oplog.ndjson")), "\n", 2)[0] + "\n")}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Entries != 2 || rep.SkippedByReason[SkipUnparseable] != 1 {
		t.Fatalf("entries %d skipped %v", rep.Entries, rep.SkippedByReason)
	}
}

func TestProvidersGenerateValues(t *testing.T) {
	for name, p := range providers {
		f := config.CollectionField{Type: "string", Provider: p}
		if v := generate(f); v == "val" || v == "" {
			t.Fatalf("provider %q for %q generates %v", p, name, v)
		}
	}
}

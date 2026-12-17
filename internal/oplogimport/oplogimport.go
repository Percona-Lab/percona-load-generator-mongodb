// Package oplogimport derives a PLGM workload from an oplog export: one
// collection definition per selected namespace (field types, generators,
// indexes, and how many documents to seed) and query definitions for the
// update and delete shapes the oplog contains, plus the operation mix and
// transaction settings. The workload then runs like any custom workload.
//
// The oplog is streamed; only aggregates are kept (counters, per-field
// statistics, hashes of at most maxDistinct values per field, and a fixed
// size distinct-count sketch). No value from the oplog is written to the
// definitions or the report: values are generated when the workload runs.
// Database, collection, and field names are kept as they are.
package oplogimport

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Note is shown with every result.
const Note = "No customer values are stored: the definitions hold field names, types, generators, and placeholders taken from the oplog; every value is generated when the workload runs. Schema changes (DDL) in the oplog are not run; indexes the oplog creates are created with the collections."

// Input is one oplog file.
type Input struct {
	Name string
	R    io.Reader
}

// NamespaceSummary counts what the oplog did to one namespace.
type NamespaceSummary struct {
	Namespace      string            `json:"namespace"`
	Inserts        uint64            `json:"inserts"`
	Updates        uint64            `json:"updates"`
	Deletes        uint64            `json:"deletes"`
	Transactions   uint64            `json:"transactions"`
	TransactionOps uint64            `json:"transaction_ops"`
	DDL            map[string]uint64 `json:"ddl,omitempty"`
	SpanSeconds    int64             `json:"span_seconds"`
	first, last    uint32
}

// Operations is the namespace's inserts, updates, and deletes.
func (s NamespaceSummary) Operations() uint64 { return s.Inserts + s.Updates + s.Deletes }

// ScanReport lists every application namespace in the oplog with counts only.
type ScanReport struct {
	Files           []string           `json:"files"`
	Formats         []string           `json:"formats"`
	Entries         uint64             `json:"entries"`
	Operations      uint64             `json:"operations"`
	SkippedByReason map[string]uint64  `json:"skipped_by_reason"`
	DDLByCommand    map[string]uint64  `json:"ddl_by_command"`
	Namespaces      []NamespaceSummary `json:"namespaces"`
	SpanSeconds     int64              `json:"span_seconds"`
	Warnings        []string           `json:"warnings"`
}

// Options configure Analyze.
type Options struct {
	// Namespaces selects what becomes the workload: "db.coll" or "db.*".
	Namespaces []string
	// IndexSpecs adds index specs by namespace (listIndexes or getIndexes()
	// output), for indexes created before the oplog starts. They are
	// converted like the oplog's own index builds.
	IndexSpecs map[string][]IndexSpec
	// DDL turns the oplog's schema changes into a DDL definition file
	// (Result.DDL) instead of creating the indexes the oplog builds with
	// the collections.
	DDL bool
}

// IndexSpec is one index as the server describes it.
type IndexSpec struct {
	Spec   bson.Raw
	Source string // for the report, for example "file" or "source"
}

// Settings are the run settings derived from the oplog.
type Settings struct {
	InsertPercent      int  `json:"insert_percent"`
	UpdatePercent      int  `json:"update_percent"`
	DeletePercent      int  `json:"delete_percent"`
	FindPercent        int  `json:"find_percent"`
	AggregatePercent   int  `json:"aggregate_percent"`
	TransactionPercent int  `json:"transaction_percent"`
	UseTransactions    bool `json:"use_transactions"`
	MaxTransactionOps  int  `json:"max_transaction_ops,omitempty"`
	DropCollections    bool `json:"drop_collections"`
	SkipSeed           bool `json:"skip_seed"`
}

// IndexReport describes one index of a collection definition.
type IndexReport struct {
	Name    string   `json:"name"`
	Source  string   `json:"source"` // oplog or input
	Dropped []string `json:"dropped_options,omitempty"`
}

// NamespaceReport is the result for one selected namespace.
type NamespaceReport struct {
	NamespaceSummary
	DocumentsToSeed uint64        `json:"documents_to_seed"`
	Queries         int           `json:"queries"`
	FoldedOps       uint64        `json:"folded_operations,omitempty"`
	Indexes         []IndexReport `json:"indexes"`
}

// Report summarizes an analysis. It holds counts and names, never values.
type Report struct {
	Files           []string          `json:"files"`
	Formats         []string          `json:"formats"`
	Entries         uint64            `json:"entries"`
	Operations      uint64            `json:"operations"`
	Transactions    uint64            `json:"transactions"`
	SkippedByReason map[string]uint64 `json:"skipped_by_reason"`
	DDLNotUsed      map[string]uint64 `json:"ddl_not_used"`
	Namespaces      []NamespaceReport `json:"namespaces"`
	Settings        Settings          `json:"settings"`
	SpanSeconds     int64             `json:"span_seconds"`
	Note            string            `json:"note"`
	Warnings        []string          `json:"warnings"`
	DDL             *DDLReport        `json:"ddl,omitempty"`
}

// Result is the derived workload.
type Result struct {
	Report      *Report                       `json:"report"`
	Collections []config.CollectionDefinition `json:"collections"`
	Queries     []config.QueryDefinition      `json:"queries"`
	Settings    Settings                      `json:"settings"`
	// DDL holds the statements of the DDL file (Options.DDL).
	DDL []config.DDLDefinition `json:"ddl,omitempty"`
}

// Errors.
var (
	ErrNoNamespaces = errors.New("select at least one namespace")
	ErrNoOperations = errors.New("the selected namespaces have no inserts, updates, or deletes in the oplog")
)

// Scan counts every application namespace in the oplog.
func Scan(inputs []Input) (*ScanReport, error) {
	c := newCollector(nil)
	if err := c.read(inputs); err != nil {
		return nil, err
	}
	rep := &ScanReport{
		Files: c.files, Formats: c.formatList(), Entries: c.entries, SkippedByReason: c.skipped,
		DDLByCommand: c.ddlAll, Namespaces: c.summaries(), SpanSeconds: span(c.first, c.last), Warnings: c.warnings,
	}
	for _, s := range rep.Namespaces {
		rep.Operations += s.Operations()
	}
	return rep, nil
}

// Analyze derives the workload of the selected namespaces.
func Analyze(inputs []Input, opts Options) (*Result, error) {
	sel, err := newSelection(opts.Namespaces)
	if err != nil {
		return nil, err
	}
	c := newCollector(sel)
	c.wantDDL = opts.DDL
	if err := c.read(inputs); err != nil {
		return nil, err
	}
	for _, p := range sel.patterns {
		if !c.matched[p] {
			return nil, fmt.Errorf("namespace %q has no operations in the oplog; namespaces with operations: %s", p, c.namespacesWithOps())
		}
	}
	for ns := range opts.IndexSpecs {
		if !sel.match(ns) {
			return nil, fmt.Errorf("index definitions for %q: namespace is not selected", ns)
		}
	}
	var total uint64
	for _, a := range c.ns {
		total += a.sum.Operations()
	}
	if total == 0 {
		return nil, ErrNoOperations
	}
	return c.build(opts)
}

// selection matches namespaces against "db.coll" and "db.*" patterns.
type selection struct {
	patterns []string
}

func newSelection(patterns []string) (*selection, error) {
	s := &selection{}
	seen := map[string]bool{}
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		db, coll, ok := strings.Cut(p, ".")
		if !ok || db == "" || coll == "" || (strings.Contains(coll, "*") && coll != "*") || strings.Contains(db, "*") {
			return nil, fmt.Errorf("namespace %q: use db.collection or db.*", p)
		}
		seen[p] = true
		s.patterns = append(s.patterns, p)
	}
	if len(s.patterns) == 0 {
		return nil, ErrNoNamespaces
	}
	return s, nil
}

// pattern is the first pattern matching ns, or "".
func (s *selection) pattern(ns string) string {
	db, _, _ := strings.Cut(ns, ".")
	for _, p := range s.patterns {
		if p == ns || p == db+".*" {
			return p
		}
	}
	return ""
}

func (s *selection) match(ns string) bool { return s.pattern(ns) != "" }

func (s *selection) matchDB(db string) bool {
	for _, p := range s.patterns {
		if strings.HasPrefix(p, db+".") {
			return true
		}
	}
	return false
}

// nsAcc accumulates one namespace.
type nsAcc struct {
	sum     NamespaceSummary
	tree    *tree
	shapes  map[string]*shape
	untrack uint64
	touched *hyperLogLog
	indexes []rawIndex
}

type rawIndex struct {
	name string
	spec bson.Raw // owned copy; only read when building, never written out
}

// shape is one update or delete pattern: the paths it sets and unsets and
// the filter fields besides _id (a shard key).
type shape struct {
	kind   byte
	set    [][]seg
	unset  [][]seg
	filter []string
	count  uint64
}

// maxShapes bounds the shapes tracked per namespace while reading.
const maxShapes = 10000

// collector is the visitor of a scan (sel == nil: counts for every
// namespace) or an analysis (statistics for selected namespaces).
type collector struct {
	sel      *selection
	files    []string
	formats  map[string]bool
	entries  uint64
	skipped  map[string]uint64
	ddlAll   map[string]uint64
	ns       map[string]*nsAcc
	matched  map[string]bool
	withOps  map[string]bool // every application namespace with writes
	txns     uint64
	txnOps   uint64
	first    uint32
	last     uint32
	warnings []string
	warned   map[string]bool
	wantDDL  bool
	ddlLog   []ddlEntry
	ddlOver  uint64
}

func newCollector(sel *selection) *collector {
	return &collector{sel: sel, formats: map[string]bool{}, skipped: map[string]uint64{}, ddlAll: map[string]uint64{},
		ns: map[string]*nsAcc{}, matched: map[string]bool{}, withOps: map[string]bool{}, warnings: []string{}, warned: map[string]bool{}, files: []string{}}
}

func (c *collector) warn(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if !c.warned[msg] {
		c.warned[msg] = true
		c.warnings = append(c.warnings, msg)
	}
}

func (c *collector) read(inputs []Input) error {
	if len(inputs) == 0 {
		return errors.New("no oplog files")
	}
	w := newWalker(c, c.warn)
	for _, in := range inputs {
		c.files = append(c.files, in.Name)
		format, err := readEntries(in.R, func(doc bson.Raw) error {
			c.entries++
			w.entry(doc)
			return nil
		}, func() {
			c.entries++
			c.skip(SkipUnparseable, 1)
		})
		if err != nil {
			return fmt.Errorf("%s: %w", in.Name, err)
		}
		if format != "" {
			c.formats[format] = true
		}
	}
	w.finish()
	if c.entries == 0 {
		return errors.New("the oplog files hold no entries")
	}
	return nil
}

// namespacesWithOps lists (up to 20) namespaces that have writes.
func (c *collector) namespacesWithOps() string {
	names := make([]string, 0, len(c.withOps))
	for ns := range c.withOps {
		names = append(names, ns)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "none"
	}
	if len(names) > 20 {
		return strings.Join(names[:20], ", ") + fmt.Sprintf(" and %d more", len(names)-20)
	}
	return strings.Join(names, ", ")
}

func (c *collector) formatList() []string {
	out := make([]string, 0, len(c.formats))
	for f := range c.formats {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func (c *collector) skip(reason string, n uint64) {
	if n > 0 {
		c.skipped[reason] += n
	}
}

// acc is the accumulator of ns, or nil when ns is not selected.
func (c *collector) acc(ns string) *nsAcc {
	if a := c.ns[ns]; a != nil {
		return a
	}
	if c.sel != nil {
		p := c.sel.pattern(ns)
		if p == "" {
			return nil
		}
		c.matched[p] = true
	}
	a := &nsAcc{sum: NamespaceSummary{Namespace: ns}}
	if c.sel != nil {
		a.tree = newTree()
		a.shapes = map[string]*shape{}
		a.touched = &hyperLogLog{}
	}
	c.ns[ns] = a
	return a
}

func (c *collector) seen(a *nsAcc, ts uint32) {
	if ts == 0 {
		return
	}
	if a.sum.first == 0 || ts < a.sum.first {
		a.sum.first = ts
	}
	if ts > a.sum.last {
		a.sum.last = ts
	}
	if c.first == 0 || ts < c.first {
		c.first = ts
	}
	if ts > c.last {
		c.last = ts
	}
}

func (c *collector) write(op *writeOp) {
	c.withOps[op.ns] = true
	a := c.acc(op.ns)
	if a == nil {
		c.skip(SkipNamespaceNotSelected, 1)
		return
	}
	c.seen(a, op.ts)
	switch op.kind {
	case 'i':
		a.sum.Inserts++
	case 'u':
		a.sum.Updates++
	case 'd':
		a.sum.Deletes++
	}
	if a.tree == nil {
		return
	}
	switch op.kind {
	case 'i':
		a.tree.addDocument(op.o)
	case 'u':
		ch := a.tree.parseUpdate(op.o)
		key := op.o2
		if ch.replacement != nil {
			a.tree.addDocument(ch.replacement)
			// A replacement sets every top-level field it holds.
			elems, _ := ch.replacement.Elements()
			for _, e := range elems {
				if e.Key() != "_id" {
					ch.sets = append(ch.sets, setPath{path: []seg{{key: e.Key(), index: -1}}})
				}
			}
		} else {
			for _, s := range ch.sets {
				a.tree.addPath(s.path, s.v)
			}
		}
		filter := a.filterFields(key)
		a.addShape(&shape{kind: 'u', set: pathsOf(ch.sets), unset: ch.unsets, filter: filter})
	case 'd':
		filter := a.filterFields(op.o)
		a.addShape(&shape{kind: 'd', filter: filter})
	}
}

// filterFields records the document key of an update (o2) or delete (o):
// _id for the distinct-documents count, and the other key fields (a shard
// key) as filter fields.
func (a *nsAcc) filterFields(key bson.Raw) []string {
	if key == nil {
		return nil
	}
	elems, err := key.Elements()
	if err != nil {
		return nil
	}
	var extra []string
	for _, e := range elems {
		v := e.Value()
		if e.Key() == "_id" {
			a.touched.add(append([]byte{byte(v.Type)}, v.Value...))
		} else {
			extra = append(extra, e.Key())
		}
		a.tree.addPath([]seg{{key: e.Key(), index: -1}}, v)
	}
	sort.Strings(extra)
	return extra
}

func pathsOf(sets []setPath) [][]seg {
	out := make([][]seg, len(sets))
	for i, s := range sets {
		out[i] = s.path
	}
	return out
}

func (a *nsAcc) addShape(s *shape) {
	key := s.key(a.tree)
	if cur := a.shapes[key]; cur != nil {
		cur.count++
		return
	}
	if len(a.shapes) >= maxShapes {
		a.untrack++
		return
	}
	s.count = 1
	a.shapes[key] = s
}

func (c *collector) ddl(ns, db, cmd string, o bson.Raw) {
	if ns == "" {
		// Database-level (dropDatabase, ...).
		if c.sel == nil || c.sel.matchDB(db) {
			c.ddlAll[cmd]++
			if c.sel != nil {
				c.logDDL("", db, cmd, o)
			}
		}
		return
	}
	a := c.acc(ns)
	if a == nil {
		c.skip(SkipNamespaceNotSelected, 1)
		return
	}
	c.logDDL(ns, db, cmd, o)
	c.ddlAll[cmd]++
	if a.sum.DDL == nil {
		a.sum.DDL = map[string]uint64{}
	}
	a.sum.DDL[cmd]++
	if a.tree == nil {
		return
	}
	switch cmd {
	case "createIndexes":
		a.addIndex(o)
	case "commitIndexBuild":
		if arr, ok := o.Lookup("indexes").ArrayOK(); ok {
			vals, _ := arr.Values()
			for _, v := range vals {
				if spec, ok := v.DocumentOK(); ok {
					a.addIndex(spec)
				}
			}
		}
	case "dropIndexes", "deleteIndexes":
		name, _ := o.Lookup("index").StringValueOK()
		a.dropIndex(name)
	case "drop":
		a.indexes = nil
	}
}

func (a *nsAcc) addIndex(spec bson.Raw) {
	name, _ := spec.Lookup("name").StringValueOK()
	if name == "" || name == "_id_" {
		return
	}
	a.dropIndex(name)
	a.indexes = append(a.indexes, rawIndex{name: name, spec: append(bson.Raw(nil), spec...)})
}

func (a *nsAcc) dropIndex(name string) {
	if name == "" {
		return
	}
	out := a.indexes[:0]
	for _, ix := range a.indexes {
		if name != "*" && ix.name != name {
			out = append(out, ix)
		}
	}
	a.indexes = out
}

func (c *collector) txn(namespaces map[string]int) {
	counted := false
	for ns, n := range namespaces {
		a := c.acc(ns)
		if a == nil {
			continue
		}
		a.sum.Transactions++
		a.sum.TransactionOps += uint64(n)
		c.txnOps += uint64(n)
		counted = true
	}
	if counted {
		c.txns++
	}
}

func (c *collector) summaries() []NamespaceSummary {
	out := make([]NamespaceSummary, 0, len(c.ns))
	for _, a := range c.ns {
		s := a.sum
		if s.Operations() == 0 {
			continue // only schema changes: nothing to build a workload from
		}
		s.SpanSeconds = span(s.first, s.last)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace < out[j].Namespace })
	return out
}

func span(first, last uint32) int64 {
	if first == 0 || last < first {
		return 0
	}
	return int64(last - first)
}

// ParseIndexSpecs reads index specs by namespace from Extended JSON:
// {"db.coll": [getIndexes() or listIndexes output], ...}.
func ParseIndexSpecs(b []byte, source string, specs map[string][]IndexSpec) error {
	var doc bson.D
	if err := bson.UnmarshalExtJSON(b, false, &doc); err != nil {
		return fmt.Errorf("want a JSON object of namespace -> array of index specs: %w", err)
	}
	for _, e := range doc {
		arr, ok := e.Value.(bson.A)
		if !ok {
			return fmt.Errorf("%s: want an array of index specs", e.Key)
		}
		for _, v := range arr {
			raw, err := bson.Marshal(v)
			if err != nil {
				return fmt.Errorf("%s: %w", e.Key, err)
			}
			specs[e.Key] = append(specs[e.Key], IndexSpec{Spec: raw, Source: source})
		}
	}
	return nil
}

package oplogimport

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	// maxQueriesPerNamespace keeps the most frequent shapes; the rest are
	// counted as folded.
	maxQueriesPerNamespace = 50
	// maxTemplateLength caps generated plain strings.
	maxTemplateLength = 4096
	// maxArraySize caps generated arrays.
	maxArraySize = 100
	// maxTransactionPercent leaves room for the operations inside
	// transactions, which are drawn from the same mix.
	maxTransactionPercent = 90
)

// providers maps a field name (lowercase, without _ and -) to a data
// generator, so common fields get realistic generated values.
var providers = map[string]string{
	"email": "email", "emailaddress": "email",
	"firstname": "first_name", "givenname": "first_name",
	"lastname": "last_name", "surname": "last_name", "familyname": "last_name",
	"name": "name", "fullname": "name",
	"city": "city", "country": "country", "state": "state",
	"street": "street", "streetaddress": "street", "address1": "street", "addressline1": "street",
	"zip": "zip", "zipcode": "zip", "postalcode": "zip", "postcode": "zip",
	"phone": "phone", "phonenumber": "phone", "mobile": "phone",
	"company": "company", "companyname": "company",
	"username": "username", "login": "username",
}

func providerFor(name string) string {
	k := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(name))
	return providers[k]
}

// builder turns one namespace's statistics into definitions.
type builder struct {
	ns             string
	tree           *tree
	unique         map[string]bool // field paths under a unique index
	ttl            map[string]int  // date field paths of TTL indexes: expireAfterSeconds
	approx         int             // fields whose type was approximated
	dynamicMaps    int
	skippedIndexes int // index specs the definitions cannot express
}

func (c *collector) build(opts Options) (*Result, error) {
	rep := &Report{
		Files: c.files, Formats: c.formatList(), Entries: c.entries, Transactions: c.txns,
		SkippedByReason: c.skipped, DDLNotUsed: c.ddlAll, SpanSeconds: span(c.first, c.last),
		Note: Note, Warnings: c.warnings,
	}
	res := &Result{Report: rep, Collections: []config.CollectionDefinition{}, Queries: []config.QueryDefinition{}}
	names := make([]string, 0, len(c.ns))
	for ns := range c.ns {
		names = append(names, ns)
	}
	sort.Strings(names)
	var inserts, updates, deletes uint64
	builders := map[string]*builder{}
	var built map[string]map[string]bool
	if opts.DDL {
		built = c.ddlBuiltIndexes()
		rep.Note = DDLNote
	}
	for _, ns := range names {
		a := c.ns[ns]
		if a.sum.Operations() == 0 {
			c.warn("%s: only schema changes (DDL) in the oplog; not in the workload", ns)
			continue
		}
		db, coll, _ := strings.Cut(ns, ".")
		b := &builder{ns: ns, tree: a.tree, unique: map[string]bool{}, ttl: map[string]int{}}

		nr := NamespaceReport{NamespaceSummary: a.sum, Indexes: []IndexReport{}}
		nr.SpanSeconds = span(a.sum.first, a.sum.last)
		builders[ns] = b
		raw, given := a.indexes, opts.IndexSpecs[ns]
		if opts.DDL {
			// The run starts as the oplog does: indexes the oplog builds
			// are built by the DDL file during the run.
			raw, given = nil, nil
			for _, g := range opts.IndexSpecs[ns] {
				if name, _ := g.Spec.Lookup("name").StringValueOK(); !built[ns][name] {
					given = append(given, g)
				}
			}
			c.markDDLIndexes(b)
		}
		indexes := b.indexes(raw, given, &nr)
		col := config.CollectionDefinition{DatabaseName: db, Name: coll, Fields: b.fields(a.tree.root, ""), Indexes: indexes}
		seed := uint64(0)
		if a.sum.Updates+a.sum.Deletes > 0 {
			seed = a.touched.estimate()
		}
		n := int(seed)
		col.DocumentsCount = &n
		// The namespace keeps its share of the operations and its own mix.
		col.Weight = int(min(a.sum.Operations(), math.MaxInt32))
		mix := apportion(100, []uint64{a.sum.Inserts, a.sum.Updates, a.sum.Deletes})
		col.OperationMix = &config.OperationMix{Insert: mix[0], Update: mix[1], Delete: mix[2]}
		nr.DocumentsToSeed = seed
		res.Collections = append(res.Collections, col)

		queries, folded := b.queries(a, col)
		nr.Queries = len(queries)
		nr.FoldedOps = folded + a.untrack
		res.Queries = append(res.Queries, queries...)
		rep.Namespaces = append(rep.Namespaces, nr)

		if a.tree.truncated {
			c.warn("%s: more than %d fields; the rest are not in the definition", ns, maxNodes)
		}
		if b.dynamicMaps > 0 {
			c.warn("%s: %d sub-document(s) use data as field names; they are generated without their keys", ns, b.dynamicMaps)
		}
		if b.skippedIndexes > 0 {
			c.warn("%s: %d index(es) use key types the definitions do not support; not created", ns, b.skippedIndexes)
		}
		if b.approx > 0 {
			c.warn("%s: %d field(s) have several types or a type PLGM does not generate; the closest type is used", ns, b.approx)
		}
		if nr.FoldedOps > 0 {
			c.warn("%s: %d operation(s) beyond the %d most frequent query shapes are not in the workload mix", ns, nr.FoldedOps, maxQueriesPerNamespace)
		}
		inserts += a.sum.Inserts
		updates += a.sum.Updates
		deletes += a.sum.Deletes
	}
	rep.Operations = inserts + updates + deletes
	res.Settings = settings(inserts, updates, deletes, c.txns, c.txnOps)
	rep.Settings = res.Settings
	rep.Warnings = c.warnings

	if err := config.ValidateCollectionDefinitions(res.Collections); err != nil {
		return nil, fmt.Errorf("derived collection definitions: %w", err)
	}
	if err := config.NormalizeAndValidateQueries(res.Queries); err != nil {
		return nil, fmt.Errorf("derived query definitions: %w", err)
	}
	if opts.DDL {
		res.DDL, rep.DDL = c.buildDDL(builders, res.Collections)
	}
	return res, nil
}

// settings derives the operation mix. Transactions take their share of the
// top-level picks; inserts, updates, and deletes split the rest by count
// (largest remainder), since the operations inside a transaction are drawn
// from the same mix.
func settings(inserts, updates, deletes, txns, txnOps uint64) Settings {
	s := Settings{DropCollections: true}
	total := inserts + updates + deletes
	rest := 100
	if txns > 0 {
		outside := total - min(txnOps, total)
		pct := int(math.Round(100 * float64(txns) / float64(outside+txns)))
		pct = max(1, min(pct, maxTransactionPercent))
		s.TransactionPercent, s.UseTransactions = pct, true
		avg := float64(txnOps) / float64(txns)
		s.MaxTransactionOps = max(1, int(math.Round(2*avg-1))) // uniform 1..max has mean avg
		rest -= pct
	}
	shares := apportion(rest, []uint64{inserts, updates, deletes})
	s.InsertPercent, s.UpdatePercent, s.DeletePercent = shares[0], shares[1], shares[2]
	return s
}

// apportion splits total in proportion to counts (largest remainder); every
// non-zero count gets at least 1 when total allows.
func apportion(total int, counts []uint64) []int {
	out := make([]int, len(counts))
	var sum uint64
	for _, c := range counts {
		sum += c
	}
	if sum == 0 || total <= 0 {
		return out
	}
	type rem struct {
		i int
		r float64
	}
	var rems []rem
	used := 0
	for i, c := range counts {
		exact := float64(total) * float64(c) / float64(sum)
		out[i] = int(exact)
		used += out[i]
		rems = append(rems, rem{i, exact - float64(out[i])})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].r > rems[b].r })
	for k := 0; used < total; k = (k + 1) % len(rems) {
		out[rems[k].i]++
		used++
	}
	for i, c := range counts {
		if c > 0 && out[i] == 0 {
			// Take one point from the largest share.
			big := 0
			for j := range out {
				if out[j] > out[big] {
					big = j
				}
			}
			if out[big] > 1 {
				out[big]--
				out[i] = 1
			}
		}
	}
	return out
}

// fields builds the definitions of a node's children.
func (b *builder) fields(n *node, prefix string) map[string]config.CollectionField {
	out := map[string]config.CollectionField{}
	for name, c := range n.children {
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if prefix == "" && name == "_id" {
			if f, ok := b.idField(c); ok {
				out[name] = f
			}
			continue
		}
		if f, ok := b.field(name, path, c); ok {
			out[name] = f
		}
	}
	return out
}

func (b *builder) idField(n *node) (config.CollectionField, bool) {
	t, ok := n.dominant()
	if n.mixed() {
		b.approx++
	}
	if !ok {
		t = bson.TypeObjectID
	}
	switch t {
	case bson.TypeObjectID:
		return config.CollectionField{Type: "objectid"}, true
	case bson.TypeInt32:
		lo, hi := 0, math.MaxInt32
		return config.CollectionField{Type: "int", Min: &lo, Max: &hi}, true
	case bson.TypeInt64:
		return config.CollectionField{Type: "long"}, true
	case bson.TypeString, bson.TypeBinary:
		if t == bson.TypeBinary {
			b.approx++
		}
		return config.CollectionField{Type: "string", Provider: "uuid"}, true
	}
	return b.field("_id", "_id", n)
}

// categorical reports a field whose values repeat from a small set (at most
// maxDistinct values, each seen four times on average).
func (b *builder) categorical(path string, n *node) bool {
	k := len(n.distinct)
	return !n.many && k > 0 && n.count >= uint64(4*k) && !b.unique[path]
}

func (b *builder) field(name, path string, n *node) (config.CollectionField, bool) {
	if n.dynamic {
		b.dynamicMaps++
		return config.CollectionField{Type: "object"}, true
	}
	t, ok := n.dominant()
	if !ok {
		switch {
		case n.children != nil:
			t = bson.TypeEmbeddedDocument // only seen through update paths
		case n.items != nil:
			t = bson.TypeArray
		default:
			return config.CollectionField{}, false // only nulls
		}
	}
	if n.mixed() {
		b.approx++
	}
	switch t {
	case bson.TypeString:
		switch {
		case b.unique[path]:
			return config.CollectionField{Type: "string", Template: strings.Repeat("^", max(avgLen(n), 12))}, true
		case b.categorical(path, n):
			return config.CollectionField{Type: "string", Enum: enumStrings(len(n.distinct))}, true
		case providerFor(name) != "":
			return config.CollectionField{Type: "string", Provider: providerFor(name)}, true
		default:
			return config.CollectionField{Type: "string", Template: strings.Repeat("^", avgLen(n))}, true
		}
	case bson.TypeInt32, bson.TypeInt64:
		if b.categorical(path, n) {
			if t == bson.TypeInt64 {
				b.approx++
			}
			lo, hi := 1, len(n.distinct)
			return config.CollectionField{Type: "int", Min: &lo, Max: &hi}, true
		}
		if t == bson.TypeInt64 {
			return config.CollectionField{Type: "long"}, true
		}
		lo, hi := lowerBound(n.numMin), upperBound(n.numMax)
		lo, hi = max(lo, math.MinInt32), min(hi, math.MaxInt32)
		return config.CollectionField{Type: "int", Min: &lo, Max: &hi}, true
	case bson.TypeDouble:
		lo, hi := lowerBound(n.numMin), upperBound(n.numMax)
		return config.CollectionField{Type: "double", Min: &lo, Max: &hi}, true
	case bson.TypeDecimal128:
		return config.CollectionField{Type: "decimal"}, true
	case bson.TypeBoolean:
		return config.CollectionField{Type: "bool"}, true
	case bson.TypeDateTime:
		// Under a TTL index, dates within half the lifetime, so seeded
		// documents are not expired by the server during the run.
		if ttl := b.ttl[path]; ttl > 0 {
			return config.CollectionField{Type: "date", MaxAgeSeconds: max(ttl/2, 1)}, true
		}
		return config.CollectionField{Type: "date"}, true
	case bson.TypeTimestamp:
		return config.CollectionField{Type: "timestamp"}, true
	case bson.TypeObjectID:
		return config.CollectionField{Type: "objectid"}, true
	case bson.TypeBinary:
		b.approx++
		return config.CollectionField{Type: "string", Provider: "uuid"}, true
	case bson.TypeEmbeddedDocument:
		return config.CollectionField{Type: "object", Fields: b.fields(n, path)}, true
	case bson.TypeArray:
		f := config.CollectionField{Type: "array", ArraySize: arraySize(n)}
		if n.items != nil {
			if item, ok := b.field(name, path, n.items); ok {
				f.Items = &item
			}
		}
		return f, true
	}
	b.approx++
	return config.CollectionField{}, false
}

func avgLen(n *node) int {
	if n.strN == 0 {
		return 8
	}
	l := int(math.Round(float64(n.strSum) / float64(n.strN)))
	return max(1, min(l, maxTemplateLength))
}

func arraySize(n *node) int {
	size := 1
	if n.arrN > 0 {
		size = int(math.Round(float64(n.arrSum) / float64(n.arrN)))
	}
	return max(1, min(size, maxArraySize))
}

func enumStrings(k int) []interface{} {
	out := make([]interface{}, k)
	for i := range out {
		out[i] = fmt.Sprintf("value_%d", i+1)
	}
	return out
}

// lowerBound and upperBound widen a range to its order of magnitude (37 ->
// 0..99, -3 -> -10), so the definition shows the scale, not the values.
func lowerBound(v float64) int {
	if v >= 0 {
		return 0
	}
	return -pow10Above(-v)
}

func upperBound(v float64) int {
	if v <= 0 {
		return 0
	}
	return pow10Above(v+1) - 1
}

func pow10Above(v float64) int {
	p := 10.0
	for p < v && p < 1e15 {
		p *= 10
	}
	return int(p)
}

// queries builds the update and delete query definitions of the most
// frequent shapes. Each shape becomes a one-document and a many-document
// query (the run picks updateOne or updateMany, deleteOne or deleteMany), both
// filtering on _id and any shard key, weighted by how often it occurred.
func (b *builder) queries(a *nsAcc, col config.CollectionDefinition) ([]config.QueryDefinition, uint64) {
	merged := map[string]*shape{}
	for _, s := range a.shapes {
		k := s.key(a.tree)
		if m := merged[k]; m != nil {
			m.count += s.count
			continue
		}
		cp := *s
		merged[k] = &cp
	}
	list := make([]*shape, 0, len(merged))
	keys := map[*shape]string{}
	for k, s := range merged {
		list = append(list, s)
		keys[s] = k
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return keys[list[i]] < keys[list[j]]
	})
	var folded uint64
	var out []config.QueryDefinition
	if a.sum.Inserts > 0 {
		out = append(out, config.QueryDefinition{Database: col.DatabaseName, Collection: col.Name, Operation: "insert",
			Name: "oplog_insert_" + col.Name, Label: "insert (from oplog)", Filter: map[string]interface{}{}})
	}
	shapes := 0
	for _, s := range list {
		set, unset := s.paths(a.tree)
		if s.kind == 'u' && len(set) == 0 && len(unset) == 0 {
			folded += s.count
			continue
		}
		if shapes >= maxQueriesPerNamespace {
			folded += s.count
			continue
		}
		shapes++
		// Values come from a seeded document (or are generated with the
		// field's type), like any filter placeholder.
		filter := map[string]interface{}{"_id": config.GeneratedValue}
		for _, f := range s.filter {
			filter[f] = config.GeneratedValue
		}
		weight := int(min(s.count, math.MaxInt32))
		if s.kind == 'd' {
			label := "delete by " + strings.Join(append([]string{"_id"}, s.filter...), ", ")
			for _, op := range []string{"deleteOne", "deleteMany"} {
				out = append(out, config.QueryDefinition{Database: col.DatabaseName, Collection: col.Name, Operation: op,
					Name: fmt.Sprintf("oplog_%s_%s_%d", op, col.Name, shapes), Label: label + " (from oplog)",
					Filter: cloneFilter(filter), Weight: weight})
			}
			continue
		}
		update := map[string]interface{}{}
		var parts []string
		if len(set) > 0 {
			m := map[string]interface{}{}
			for _, p := range set {
				m[p] = config.GeneratedValue
			}
			update["$set"] = m
			parts = append(parts, "set "+strings.Join(set, ", "))
		}
		if len(unset) > 0 {
			m := map[string]interface{}{}
			for _, p := range unset {
				m[p] = ""
			}
			update["$unset"] = m
			parts = append(parts, "unset "+strings.Join(unset, ", "))
		}
		label := "update: " + strings.Join(parts, "; ")
		if len(label) > 120 {
			label = label[:117] + "..."
		}
		for _, op := range []string{"updateOne", "updateMany"} {
			out = append(out, config.QueryDefinition{Database: col.DatabaseName, Collection: col.Name, Operation: op,
				Name: fmt.Sprintf("oplog_%s_%s_%d", op, col.Name, shapes), Label: label + " (from oplog)",
				Filter: cloneFilter(filter), Update: cloneUpdate(update), Weight: weight})
		}
	}
	return out, folded
}

func cloneFilter(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneUpdate(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if inner, ok := v.(map[string]interface{}); ok {
			out[k] = cloneFilter(inner)
		} else {
			out[k] = v
		}
	}
	return out
}

// key identifies a shape by its normalized paths.
func (s *shape) key(t *tree) string {
	set, unset := s.paths(t)
	return string(s.kind) + "|" + strings.Join(set, ",") + "|" + strings.Join(unset, ",") + "|" + strings.Join(s.filter, ",")
}

// paths are the shape's set and unset paths, sorted and de-duplicated, with
// array indexes as 0 and paths cut at sub-documents whose keys are data.
func (s *shape) paths(t *tree) (set, unset []string) {
	return normPaths(t, s.set), normPaths(t, s.unset)
}

func normPaths(t *tree, paths [][]seg) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		if np := normPath(t, p); np != "" && !seen[np] {
			seen[np] = true
			out = append(out, np)
		}
	}
	sort.Strings(out)
	// A path under another path in the same update is covered by it.
	kept := out[:0]
	for _, p := range out {
		covered := false
		for _, q := range kept {
			if strings.HasPrefix(p, q+".") {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, p)
		}
	}
	return kept
}

func normPath(t *tree, p []seg) string {
	n := t.root
	var parts []string
	for _, s := range p {
		if n != nil && n.dynamic {
			break // the keys below are data
		}
		if s.index >= 0 {
			parts = append(parts, "0")
			if n != nil {
				n = n.items
			}
			continue
		}
		parts = append(parts, s.key)
		if n != nil {
			n = n.children[s.key]
		}
	}
	return strings.Join(parts, ".")
}

// indexes converts the given index specs (they describe the collection as
// it is, so they win by name) and those the oplog created, the same way:
// partial filters never keep the oplog's values.
func (b *builder) indexes(raw []rawIndex, given []IndexSpec, nr *NamespaceReport) []config.IndexDefinition {
	var out []config.IndexDefinition
	seen := map[string]bool{}
	add := func(ix rawIndex, source string) {
		if ix.name == "" || ix.name == "_id_" || seen[ix.name] {
			return
		}
		seen[ix.name] = true
		def, dropped, ok := b.convertIndex(ix)
		if !ok {
			b.skippedIndexes++
			return
		}
		out = append(out, def)
		nr.Indexes = append(nr.Indexes, IndexReport{Name: ix.name, Source: source, Dropped: dropped})
		b.markUnique(def)
	}
	for _, g := range given {
		name, _ := g.Spec.Lookup("name").StringValueOK()
		add(rawIndex{name: name, spec: g.Spec}, g.Source)
	}
	for _, ix := range raw {
		add(ix, "oplog")
	}
	return out
}

func (b *builder) markUnique(def config.IndexDefinition) {
	if def.ExpireAfterSeconds != nil && *def.ExpireAfterSeconds > 0 && len(def.Keys) == 1 {
		b.ttl[def.Keys[0].Field] = int(*def.ExpireAfterSeconds)
	}
	if !def.Unique {
		return
	}
	for _, k := range def.Keys {
		b.unique[k.Field] = true
	}
}

var ignoredIndexOptions = map[string]bool{"v": true, "ns": true, "background": true, "key": true, "name": true}

func (b *builder) convertIndex(ix rawIndex) (config.IndexDefinition, []string, bool) {
	def := config.IndexDefinition{Name: ix.name}
	keyDoc, ok := ix.spec.Lookup("key").DocumentOK()
	if !ok {
		return def, nil, false
	}
	keys, err := keyDoc.Elements()
	if err != nil {
		return def, nil, false
	}
	for _, k := range keys {
		switch k.Key() {
		case "_fts", "_ftsx":
			continue // text index internals; fields come from weights
		}
		if s, ok := k.Value().StringValueOK(); ok {
			def.Keys = append(def.Keys, config.IndexKey{Field: k.Key(), Value: s})
			continue
		}
		dir := int32(1)
		if f, ok := numberOf(k.Value()); ok && f < 0 {
			dir = -1
		}
		def.Keys = append(def.Keys, config.IndexKey{Field: k.Key(), Value: dir})
	}
	if w, ok := ix.spec.Lookup("weights").DocumentOK(); ok {
		fields, _ := w.Elements()
		for _, f := range fields {
			def.Keys = append(def.Keys, config.IndexKey{Field: f.Key(), Value: "text"})
		}
	}
	var dropped []string
	elems, _ := ix.spec.Elements()
	for _, e := range elems {
		switch e.Key() {
		case "unique":
			def.Unique, _ = e.Value().BooleanOK()
		case "sparse":
			def.Sparse, _ = e.Value().BooleanOK()
		case "hidden":
			def.Hidden, _ = e.Value().BooleanOK()
		case "expireAfterSeconds":
			if n, ok := e.Value().AsInt64OK(); ok {
				v := int32(n)
				def.ExpireAfterSeconds = &v
			}
		case "partialFilterExpression":
			doc, _ := e.Value().DocumentOK()
			if pf, ok := b.partialFilter(doc); ok {
				def.PartialFilterExpression = pf
			} else {
				dropped = append(dropped, "partialFilterExpression")
			}
		case "weights", "default_language", "language_override", "textIndexVersion":
		default:
			if !ignoredIndexOptions[e.Key()] {
				dropped = append(dropped, e.Key())
			}
		}
	}
	if len(def.Keys) == 0 {
		return def, nil, false
	}
	// Keep only what the definitions accept.
	probe := []config.CollectionDefinition{{DatabaseName: "db", Name: "c", Indexes: []config.IndexDefinition{def}}}
	if err := config.ValidateCollectionDefinitions(probe); err != nil {
		return def, nil, false
	}
	return def, dropped, true
}

// partialFilter rewrites a partial index filter without the oplog's values:
// $exists/$type and booleans/nulls are kept, and equality on a field generated
// as a category becomes the matching generated value. Anything else drops
// the filter (the index is kept without it).
func (b *builder) partialFilter(doc bson.Raw) (json.RawMessage, bool) {
	out, ok := b.rewriteFilter(doc)
	if !ok {
		return nil, false
	}
	j, err := bson.MarshalExtJSON(out, false, false)
	if err != nil {
		return nil, false
	}
	return j, true
}

func (b *builder) rewriteFilter(doc bson.Raw) (bson.D, bool) {
	elems, err := doc.Elements()
	if err != nil {
		return nil, false
	}
	var out bson.D
	for _, e := range elems {
		key := e.Key()
		if key == "$and" {
			arr, ok := e.Value().ArrayOK()
			if !ok {
				return nil, false
			}
			vals, _ := arr.Values()
			var parts bson.A
			for _, v := range vals {
				sub, ok := v.DocumentOK()
				if !ok {
					return nil, false
				}
				r, ok := b.rewriteFilter(sub)
				if !ok {
					return nil, false
				}
				parts = append(parts, r)
			}
			out = append(out, bson.E{Key: key, Value: parts})
			continue
		}
		if strings.HasPrefix(key, "$") {
			return nil, false
		}
		n := b.tree.pathNode(b.tree.fieldPath(key))
		v, ok := b.rewriteCondition(key, n, e.Value())
		if !ok {
			return nil, false
		}
		out = append(out, bson.E{Key: key, Value: v})
	}
	return out, true
}

func (b *builder) rewriteCondition(path string, n *node, v bson.RawValue) (interface{}, bool) {
	if doc, ok := v.DocumentOK(); ok {
		elems, err := doc.Elements()
		if err != nil || len(elems) == 0 || !strings.HasPrefix(elems[0].Key(), "$") {
			return nil, false
		}
		var out bson.D
		for _, e := range elems {
			switch e.Key() {
			case "$exists", "$type":
				out = append(out, bson.E{Key: e.Key(), Value: e.Value()})
			case "$eq":
				x, ok := b.rewriteValue(path, n, e.Value())
				if !ok {
					return nil, false
				}
				out = append(out, bson.E{Key: e.Key(), Value: x})
			default:
				return nil, false
			}
		}
		return out, true
	}
	return b.rewriteValue(path, n, v)
}

func (b *builder) rewriteValue(path string, n *node, v bson.RawValue) (interface{}, bool) {
	switch v.Type {
	case bson.TypeBoolean, bson.TypeNull:
		return v, true
	case bson.TypeString, bson.TypeInt32, bson.TypeInt64:
		if n == nil || !b.categorical(path, n) {
			return nil, false
		}
		k := n.ordinal(v)
		if k == 0 {
			return nil, false
		}
		if v.Type == bson.TypeString {
			return fmt.Sprintf("value_%d", k), true
		}
		return int32(k), true
	}
	return nil, false
}

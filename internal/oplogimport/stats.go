package oplogimport

import (
	"hash/fnv"
	"math"
	"strconv"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	// maxDistinct is the largest number of distinct values a field may have
	// and still be generated as a category (an enum of generated values).
	maxDistinct = 50
	// dynamicKeys is the number of distinct keys above which a sub-document
	// is treated as a map whose keys are data (for example user ids or
	// emails as field names): its keys are dropped, never written out.
	dynamicKeys = 100
	// maxNodes bounds the fields tracked per namespace.
	maxNodes = 5000
)

// node holds the statistics of one field path: counts, type counts, lengths,
// numeric bounds, and hashes of up to maxDistinct values. Values themselves
// are never kept.
type node struct {
	count    uint64
	types    map[bson.Type]uint64
	strN     uint64
	strSum   uint64
	strMin   int
	strMax   int
	numN     uint64
	numMin   float64
	numMax   float64
	arrN     uint64
	arrSum   uint64
	arrMax   int
	distinct []uint64
	many     bool // more than maxDistinct distinct values
	children map[string]*node
	dynamic  bool
	items    *node
}

func newNode() *node { return &node{} }

// tree is the field statistics of one namespace.
type tree struct {
	root      *node
	nodes     int
	truncated bool
}

func newTree() *tree { return &tree{root: newNode()} }

func (t *tree) child(n *node, key string, root bool) *node {
	if n.dynamic {
		return nil
	}
	if c := n.children[key]; c != nil {
		return c
	}
	if !root && len(n.children) >= dynamicKeys {
		n.dynamic = true
		t.nodes -= countNodes(n) - 1
		n.children = nil
		return nil
	}
	if t.nodes >= maxNodes {
		t.truncated = true
		return nil
	}
	if n.children == nil {
		n.children = map[string]*node{}
	}
	c := newNode()
	n.children[key] = c
	t.nodes++
	return c
}

func (t *tree) itemsOf(n *node) *node {
	if n.items == nil {
		if t.nodes >= maxNodes {
			t.truncated = true
			return nil
		}
		n.items = newNode()
		t.nodes++
	}
	return n.items
}

func countNodes(n *node) int {
	c := 1
	for _, ch := range n.children {
		c += countNodes(ch)
	}
	if n.items != nil {
		c += countNodes(n.items)
	}
	return c
}

// addDocument adds every field of a whole document (an insert or a
// replacement).
func (t *tree) addDocument(doc bson.Raw) {
	t.root.count++
	t.addFields(t.root, doc, true)
}

func (t *tree) addFields(n *node, doc bson.Raw, root bool) {
	elems, err := doc.Elements()
	if err != nil {
		return
	}
	for _, e := range elems {
		if c := t.child(n, e.Key(), root); c != nil {
			t.addValue(c, e.Value())
		}
	}
}

// seg is one step of an update path: a field name, or an array index.
type seg struct {
	key   string
	index int // -1 for a field name
}

// fieldPath splits a dotted update path ("a.b.3.c"). A numeric step is an
// array index when the field before it is known as an array or not known
// at all; otherwise it is a field name (sub-document keys can be numeric).
func (t *tree) fieldPath(path string) []seg {
	var out []seg
	n := t.root
	for i, part := range splitPath(path) {
		idx, err := strconv.Atoi(part)
		isIndex := err == nil && idx >= 0 && i > 0 && n != nil &&
			(n.types[bson.TypeArray] > 0 || n.items != nil || (len(n.types) == 0 && n.children == nil))
		if isIndex {
			out = append(out, seg{index: idx})
			if n != nil {
				n = n.items
			}
		} else {
			out = append(out, seg{key: part, index: -1})
			if n != nil {
				n = n.children[part]
			}
		}
	}
	return out
}

// addPath adds the value an update sets at a path.
func (t *tree) addPath(path []seg, v bson.RawValue) {
	if n := t.pathNode(path); n != nil {
		t.addValue(n, v)
	}
}

func (t *tree) pathNode(path []seg) *node {
	n := t.root
	for i, s := range path {
		if s.index >= 0 {
			n = t.itemsOf(n)
		} else {
			n = t.child(n, s.key, i == 0)
		}
		if n == nil {
			return nil
		}
	}
	return n
}

func (t *tree) addValue(n *node, v bson.RawValue) {
	n.count++
	if n.types == nil {
		n.types = map[bson.Type]uint64{}
	}
	n.types[v.Type]++
	switch v.Type {
	case bson.TypeString:
		s := v.StringValue()
		l := utf8.RuneCountInString(s)
		if n.strN == 0 || l < n.strMin {
			n.strMin = l
		}
		if l > n.strMax {
			n.strMax = l
		}
		n.strN++
		n.strSum += uint64(l)
		n.addDistinct(v)
	case bson.TypeInt32, bson.TypeInt64, bson.TypeDouble:
		f, _ := numberOf(v)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			if n.numN == 0 || f < n.numMin {
				n.numMin = f
			}
			if n.numN == 0 || f > n.numMax {
				n.numMax = f
			}
			n.numN++
		}
		n.addDistinct(v)
	case bson.TypeBoolean, bson.TypeDecimal128:
		n.addDistinct(v)
	case bson.TypeEmbeddedDocument:
		t.addFields(n, v.Document(), false)
	case bson.TypeArray:
		vals, err := v.Array().Values()
		if err != nil {
			return
		}
		n.arrN++
		n.arrSum += uint64(len(vals))
		if len(vals) > n.arrMax {
			n.arrMax = len(vals)
		}
		if len(vals) > 0 {
			if items := t.itemsOf(n); items != nil {
				for _, e := range vals {
					t.addValue(items, e)
				}
			}
		}
	}
}

// addDistinct keeps a hash of the value (never the value) until the field
// has more than maxDistinct distinct values.
func (n *node) addDistinct(v bson.RawValue) {
	if n.many {
		return
	}
	h := valueHash(v)
	for _, x := range n.distinct {
		if x == h {
			return
		}
	}
	if len(n.distinct) >= maxDistinct {
		n.many = true
		n.distinct = nil
		return
	}
	n.distinct = append(n.distinct, h)
}

// ordinal is the position (1-based) of v among the field's distinct values,
// or 0 when the field has too many or v was not seen.
func (n *node) ordinal(v bson.RawValue) int {
	if n == nil || n.many {
		return 0
	}
	h := valueHash(v)
	for i, x := range n.distinct {
		if x == h {
			return i + 1
		}
	}
	return 0
}

func valueHash(v bson.RawValue) uint64 {
	f := fnv.New64a()
	f.Write([]byte{byte(v.Type)})
	f.Write(v.Value)
	return f.Sum64()
}

// dominant is the most frequent type of the field (ties: lower type byte),
// ignoring nulls; ok is false when no non-null value was seen.
func (n *node) dominant() (bson.Type, bool) {
	var best bson.Type
	var bestN uint64
	for t, c := range n.types {
		if t == bson.TypeNull || t == bson.TypeUndefined {
			continue
		}
		if c > bestN || (c == bestN && t < best) {
			best, bestN = t, c
		}
	}
	return best, bestN > 0
}

// mixed reports a field seen with more than one non-null type.
func (n *node) mixed() bool {
	k := 0
	for t := range n.types {
		if t != bson.TypeNull && t != bson.TypeUndefined {
			k++
		}
	}
	return k > 1
}

// numberOf is a numeric value as float64.
func numberOf(v bson.RawValue) (float64, bool) {
	switch v.Type {
	case bson.TypeInt32:
		return float64(v.Int32()), true
	case bson.TypeInt64:
		return float64(v.Int64()), true
	case bson.TypeDouble:
		return v.Double(), true
	}
	return 0, false
}

package mongo

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"sort"
	"strings"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/accesspattern"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/datagen"
	"github.com/brianvoe/gofakeit/v6"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type placeholderOptions struct {
	rng            *rand.Rand
	pool           *RecordPool
	namespace      string
	hitRate        int
	existingRecord map[string]interface{}
	useExisting    bool
	// sortedKeys visits object keys in sorted order, so the random values
	// are drawn in the same order every time (deterministic runs).
	sortedKeys bool
	// col generates config.GeneratedValue placeholders that no existing
	// record fills; nil generates a random string.
	col *config.CollectionDefinition
	// seq is the namespace's key sequence: a key placeholder on its field
	// picks a key from the whole range by selector (usedKey records it).
	seq      *keySequence
	selector accesspattern.Selector
	usedKey  bool
}

func newPlaceholderOptions(rng *rand.Rand, pool *RecordPool, namespace string, hitRate int) *placeholderOptions {
	po := &placeholderOptions{
		rng:       rng,
		pool:      pool,
		namespace: namespace,
		hitRate:   hitRate,
	}
	po.seq, po.selector = pool.sequence(namespace)
	if pool == nil || hitRate <= 0 || rng == nil || namespace == "" {
		return po
	}
	if rng.Intn(100) >= hitRate {
		return po
	}
	if rec, ok := pool.Random(namespace, rng); ok {
		po.useExisting = true
		po.existingRecord = rec
	}
	return po
}

func isDatatypePlaceholder(s string) bool {
	switch s {
	case "<int>", "<string>", "<boolean>", "<bool>", "<array>", "<object>", "<null>":
		return true
	default:
		return strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">")
	}
}

func randomPlaceholder(placeholder string, rng *rand.Rand) interface{} {
	switch placeholder {
	case "<int>":
		return rng.Intn(1000)
	case "<string>":
		return fmt.Sprintf("val-%d", rng.Intn(1000))
	case "<boolean>", "<bool>":
		return rng.Intn(2) == 0
	case "<null>":
		return nil
	case "<array>":
		return []interface{}{rng.Intn(1000)}
	case "<object>":
		return map[string]interface{}{"k": rng.Intn(1000)}
	default:
		if strings.HasPrefix(placeholder, "<") && strings.HasSuffix(placeholder, ">") {
			return fmt.Sprintf("val-%d", rng.Intn(1000))
		}
		return placeholder
	}
}

func placeholderCompatible(placeholder string, val interface{}) bool {
	switch placeholder {
	case "<int>":
		switch val.(type) {
		case int, int32, int64, float64:
			return true
		}
	case "<string>":
		_, ok := val.(string)
		return ok
	case "<boolean>", "<bool>":
		_, ok := val.(bool)
		return ok
	case "<null>":
		return val == nil
	case "<array>":
		_, ok := val.([]interface{})
		return ok
	case "<object>":
		switch val.(type) {
		case map[string]interface{}, map[string]int:
			return true
		}
	}
	return false
}

func lookupField(record map[string]interface{}, fieldPath string) (interface{}, bool) {
	if record == nil || fieldPath == "" {
		return nil, false
	}
	parts := strings.Split(fieldPath, ".")
	var current interface{} = record
	for _, part := range parts {
		asMap, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}
		val, ok := asMap[part]
		if !ok {
			return nil, false
		}
		current = val
	}
	return current, true
}

func (po *placeholderOptions) replacePlaceholder(fieldPath, placeholder string) interface{} {
	if t, ok := parseRelativeNow(placeholder); ok {
		return t
	}
	if po.seq != nil && isSequencePlaceholder(placeholder) && sequenceFieldPath(fieldPath) == po.seq.field {
		if k, ok := po.seq.pick(po.selector, po.rng); ok {
			po.usedKey = true
			return k
		}
	}
	if placeholder == config.GeneratedValue {
		return po.generatedValue(fieldPath)
	}
	if po.useExisting && po.existingRecord != nil {
		if val, ok := lookupField(po.existingRecord, fieldPath); ok && placeholderCompatible(placeholder, val) {
			return val
		}
		if val, ok := po.existingRecord[fieldPath]; ok && placeholderCompatible(placeholder, val) {
			return val
		}
	}
	return randomPlaceholder(placeholder, po.rng)
}

// generatedValue fills config.GeneratedValue: the existing record's value at
// the path (any type), otherwise a value generated from the collection
// definition, so the filter has the same type as the seeded documents.
func (po *placeholderOptions) generatedValue(fieldPath string) interface{} {
	if po.useExisting && po.existingRecord != nil {
		if val, ok := lookupField(po.existingRecord, fieldPath); ok {
			return val
		}
		if val, ok := po.existingRecord[fieldPath]; ok {
			return val
		}
	}
	if po.col == nil {
		return randomPlaceholder("<string>", po.rng)
	}
	return datagen.RandomValueWithFaker(fieldAtPath(*po.col, fieldPath), &gofakeit.Faker{Rand: po.rng})
}

func processFilterPlaceholders(v interface{}, po *placeholderOptions, fieldPath string) {
	if po == nil {
		return
	}
	switch t := v.(type) {
	case map[string]interface{}:
		if po.sortedKeys {
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				processFilterPlaceholder(t, k, po, fieldPath)
			}
			return
		}
		for k := range t {
			processFilterPlaceholder(t, k, po, fieldPath)
		}
	case []interface{}:
		for _, val := range t {
			processFilterPlaceholders(val, po, fieldPath)
		}
	}
}

func processFilterPlaceholder(t map[string]interface{}, k string, po *placeholderOptions, fieldPath string) {
	val := t[k]
	path := k
	if fieldPath != "" {
		path = fieldPath + "." + k
	}
	if s, ok := val.(string); ok && isDatatypePlaceholder(s) {
		t[k] = po.replacePlaceholder(path, s)
		return
	}
	if strings.HasPrefix(k, "$") {
		processFilterPlaceholders(val, po, fieldPath)
		return
	}
	processFilterPlaceholders(val, po, path)
}

// processRecursiveWithPool resolves placeholder values in-place and reports
// whether an existing sampled record was used to fill them (targeting quality).
func processRecursiveWithPool(v interface{}, rng *rand.Rand, pool *RecordPool, namespace string, hitRate int) bool {
	po := newPlaceholderOptions(rng, pool, namespace, hitRate)
	processFilterPlaceholders(v, po, "")
	return po.useExisting || po.usedKey
}

// processRecursiveForCollection is processRecursiveWithPool that also
// generates config.GeneratedValue placeholders from col.
func processRecursiveForCollection(v interface{}, rng *rand.Rand, pool *RecordPool, col config.CollectionDefinition, namespace string, hitRate int) bool {
	po := newPlaceholderOptions(rng, pool, namespace, hitRate)
	po.col = &col
	processFilterPlaceholders(v, po, "")
	return po.useExisting || po.usedKey
}

func processRecursive(v interface{}, rng *rand.Rand) {
	processRecursiveWithPool(v, rng, nil, "", 0)
}

func registerInsertedDocument(pool *RecordPool, db *mongo.Database, col config.CollectionDefinition, doc map[string]interface{}) {
	if pool == nil || doc == nil {
		return
	}
	pool.Add(collectionNamespace(db, col), doc)
}

func registerInsertedDocuments(pool *RecordPool, db *mongo.Database, col config.CollectionDefinition, docs []interface{}) {
	if pool == nil {
		return
	}
	namespace := collectionNamespace(db, col)
	for _, raw := range docs {
		if doc, ok := raw.(map[string]interface{}); ok {
			pool.Add(namespace, doc)
		}
	}
}

func registerFastBatchIDs(pool *RecordPool, db *mongo.Database, col config.CollectionDefinition, patchKey string, cmdRaw []byte, offsets []int) {
	if pool == nil || patchKey == "" {
		return
	}
	namespace := collectionNamespace(db, col)
	for _, offset := range offsets {
		if offset < 0 || offset+8 > len(cmdRaw) {
			continue
		}
		id := int64(binary.LittleEndian.Uint64(cmdRaw[offset:]))
		pool.Add(namespace, map[string]interface{}{patchKey: id})
	}
}

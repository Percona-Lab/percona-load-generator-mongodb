package mongo

import (
	"math/rand"
	"sort"
	"strconv"
	"strings"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/datagen"
	"github.com/brianvoe/gofakeit/v6"
)

// resolveGeneratedValues returns update with every config.GeneratedValue
// replaced by a value generated from col's field at that path, drawing from
// rng in sorted key order. An update without the marker is returned as is, so
// it is sent exactly as before and draws nothing from rng.
func resolveGeneratedValues(update map[string]interface{}, col config.CollectionDefinition, rng *rand.Rand) map[string]interface{} {
	if !containsGenerated(update) {
		return update
	}
	faker := &gofakeit.Faker{Rand: rng}
	out := make(map[string]interface{}, len(update))
	for _, k := range sortedMapKeys(update) {
		if strings.HasPrefix(k, "$") {
			// Operator: its keys are field paths.
			out[k] = generateUnder(update[k], "", col, faker)
		} else {
			out[k] = generateAt(update[k], k, col, faker)
		}
	}
	return out
}

func generateUnder(v interface{}, prefix string, col config.CollectionDefinition, faker *gofakeit.Faker) interface{} {
	m, ok := v.(map[string]interface{})
	if !ok {
		return v
	}
	out := make(map[string]interface{}, len(m))
	for _, k := range sortedMapKeys(m) {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		out[k] = generateAt(m[k], path, col, faker)
	}
	return out
}

func generateAt(v interface{}, path string, col config.CollectionDefinition, faker *gofakeit.Faker) interface{} {
	if s, ok := v.(string); ok && s == config.GeneratedValue {
		return datagen.RandomValueWithFaker(fieldAtPath(col, path), faker)
	}
	if m, ok := v.(map[string]interface{}); ok && containsGenerated(m) {
		return generateUnder(m, path, col, faker)
	}
	return v
}

// fieldAtPath is the definition of the field at a dotted path; numeric
// segments step into array items. An undefined path is a plain string.
func fieldAtPath(col config.CollectionDefinition, path string) config.CollectionField {
	fields := col.Fields
	var cur *config.CollectionField
	for _, seg := range strings.Split(path, ".") {
		if cur != nil && cur.Items != nil {
			if _, err := strconv.Atoi(seg); err == nil {
				cur = cur.Items
				fields = cur.Fields
				continue
			}
		}
		f, ok := fields[seg]
		if !ok {
			return config.CollectionField{Type: "string"}
		}
		cur = &f
		fields = f.Fields
	}
	if cur == nil {
		return config.CollectionField{Type: "string"}
	}
	return *cur
}

func containsGenerated(v interface{}) bool {
	switch t := v.(type) {
	case string:
		return t == config.GeneratedValue
	case map[string]interface{}:
		for _, x := range t {
			if containsGenerated(x) {
				return true
			}
		}
	}
	return false
}

func sortedMapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

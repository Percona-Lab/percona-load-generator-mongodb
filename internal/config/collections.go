package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/resources"
)

type CollectionField struct {
	Type      string        `json:"type"`
	Provider  string        `json:"provider,omitempty"`
	MaxLength int           `json:"maxLength,omitempty"`
	MinLength int           `json:"minLength,omitempty"`
	Min       *int          `json:"min,omitempty"`
	Max       *int          `json:"max,omitempty"`
	Enum      []interface{} `json:"enum,omitempty"`
	// Template is a simple pattern expander for string fields. The characters
	// '#' (random digit), '?' (uppercase letter) and '^' (lowercase letter) are
	// replaced with random values; all other characters are emitted literally.
	// Example: "??###" might produce "DL482".
	Template  string                     `json:"template,omitempty"`
	Items     *CollectionField           `json:"items,omitempty"`
	Fields    map[string]CollectionField `json:"fields,omitempty"`
	ArraySize int                        `json:"arraySize,omitempty"`
	// MaxAgeSeconds, for a date field, generates dates at most this many
	// seconds before now (for example within a TTL index's lifetime) instead
	// of within the last year.
	MaxAgeSeconds int `json:"maxAgeSeconds,omitempty"`
}

type ShardConfig struct {
	Key    IndexKeys `json:"key"`
	Unique bool      `json:"unique,omitempty"`
}

type CollectionDefinition struct {
	DatabaseName string                     `json:"database"`
	Name         string                     `json:"collection"`
	Fields       map[string]CollectionField `json:"fields"`
	Indexes      []IndexDefinition          `json:"indexes,omitempty"`
	ShardConfig  *ShardConfig               `json:"shardConfig,omitempty"`
	// DocumentsCount, when set, is how many documents seeding inserts into
	// this collection instead of the run's documents_count (0 seeds none).
	DocumentsCount *int `json:"documentsCount,omitempty"`
	// Weight is how often the collection is picked for an operation relative
	// to the others. When no collection sets it, every collection is equally
	// likely; when some do, a missing weight counts as 1.
	Weight int `json:"weight,omitempty"`
	// OperationMix, when set, is the operation type mix of this collection,
	// used instead of the run's mix for operations that are not transactions
	// and for the operations inside a transaction. Such a collection sends
	// every insert and find individually (no optimized batches).
	OperationMix *OperationMix `json:"operationMix,omitempty"`
	// Sequence, when set, gives the collection an integer key that grows
	// with insertion: seeding writes 1..N, run-time inserts continue at
	// N+1, and finds, updates and deletes pick a key from the whole range.
	// Such a collection sends every insert and find individually.
	Sequence *SequenceConfig `json:"sequence,omitempty"`
}

// DefaultSequenceDateWindowSeconds is the date window of a sequence's
// dateField when dateWindowSeconds is not set (one year).
const DefaultSequenceDateWindowSeconds = 365 * 24 * 3600

// SequenceConfig is a collection's insertion-ordered integer key.
type SequenceConfig struct {
	// Field is the top-level field holding the key.
	Field string `json:"field"`
	// DateField, when set, is a top-level date field that follows the key:
	// seeded documents get dates spread evenly over DateWindowSeconds ending
	// at the wall-clock start of the seed (key 1 is the oldest), and
	// run-time inserts get the wall-clock time of the insert.
	DateField string `json:"dateField,omitempty"`
	// DateWindowSeconds is the age of the first seeded key; 0 means
	// DefaultSequenceDateWindowSeconds.
	DateWindowSeconds int64 `json:"dateWindowSeconds,omitempty"`
}

// DateWindow is the configured date window, or the default.
func (s SequenceConfig) DateWindow() time.Duration {
	if s.DateWindowSeconds > 0 {
		return time.Duration(s.DateWindowSeconds) * time.Second
	}
	return DefaultSequenceDateWindowSeconds * time.Second
}

func (s SequenceConfig) validate(fields map[string]CollectionField) error {
	field := strings.TrimSpace(s.Field)
	if field == "" {
		return fmt.Errorf("sequence needs a field")
	}
	if field != s.Field || strings.ContainsAny(field, ".$") {
		return fmt.Errorf("sequence field %q must be a top-level field name", s.Field)
	}
	if f, ok := fields[field]; ok {
		switch strings.ToLower(f.Type) {
		case "int", "integer", "int32", "long", "int64":
		default:
			return fmt.Errorf("sequence field %q is declared as %q; it must be an int or long", field, f.Type)
		}
	}
	if s.DateField != "" {
		if strings.TrimSpace(s.DateField) != s.DateField || strings.ContainsAny(s.DateField, ".$") {
			return fmt.Errorf("sequence dateField %q must be a top-level field name", s.DateField)
		}
		if s.DateField == field {
			return fmt.Errorf("sequence dateField must differ from the sequence field")
		}
		if f, ok := fields[s.DateField]; ok {
			switch strings.ToLower(f.Type) {
			case "date", "datetime":
			default:
				return fmt.Errorf("sequence dateField %q is declared as %q; it must be a date", s.DateField, f.Type)
			}
		}
	}
	if s.DateWindowSeconds < 0 {
		return fmt.Errorf("sequence has a negative dateWindowSeconds")
	}
	return nil
}

// OperationMix is an operation type mix in percent (summing to 100).
type OperationMix struct {
	Find      int `json:"find,omitempty"`
	Update    int `json:"update,omitempty"`
	Delete    int `json:"delete,omitempty"`
	Insert    int `json:"insert,omitempty"`
	Aggregate int `json:"aggregate,omitempty"`
}

func (m OperationMix) validate() error {
	for _, v := range []int{m.Find, m.Update, m.Delete, m.Insert, m.Aggregate} {
		if v < 0 {
			return fmt.Errorf("operationMix percentages must not be negative")
		}
	}
	if total := m.Find + m.Update + m.Delete + m.Insert + m.Aggregate; total != 100 {
		return fmt.Errorf("operationMix percentages must sum to 100, got %d", total)
	}
	return nil
}

// SeedTotal is how many documents seeding inserts into cols in all.
func SeedTotal(cols []CollectionDefinition, documentsCount int) int {
	total := 0
	for _, c := range cols {
		total += c.SeedCount(documentsCount)
	}
	return total
}

// SeedCount is how many documents seeding inserts into the collection: its
// own documentsCount when set, otherwise the run's documents_count.
func (c CollectionDefinition) SeedCount(documentsCount int) int {
	if c.DocumentsCount != nil {
		return *c.DocumentsCount
	}
	return documentsCount
}

type CollectionsFile struct {
	Collections []CollectionDefinition `json:"collections"`
}

// LoadCollections filters files based on the 'loadDefault' flag.
// - If loadDefault is TRUE: Load ONLY 'default.json'.
// - If loadDefault is FALSE: Load ALL files EXCEPT 'default.json'.
// - Single file paths are always loaded.
func LoadCollections(path string, loadDefault bool) (*CollectionsFile, error) {
	if path == "" {
		return &CollectionsFile{}, nil
	}

	// 1. Try to access the folder on disk
	info, err := os.Stat(path)

	// 2. Fallback Logic: If folder/file not found, use Embedded Default
	if os.IsNotExist(err) {
		fmt.Printf("Warning: Collections path '%s' not found. Using embedded default.json.\n", path)
		return loadEmbeddedCollection("collections/default.json")
	}

	if err != nil {
		return nil, fmt.Errorf("stat path %s: %w", path, err)
	}

	var allCollections []CollectionDefinition

	// 3. Normal Disk Loading Logic
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("read collections dir: %w", err)
		}

		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				continue
			}

			isDefault := strings.EqualFold(entry.Name(), "default.json")

			if loadDefault {
				if !isDefault {
					continue
				}
			} else {
				if isDefault {
					continue
				}
			}

			fullPath := filepath.Join(path, entry.Name())
			loaded, err := loadCollectionsFromFile(fullPath)
			if err != nil {
				return nil, fmt.Errorf("error loading collection file %s: %w", entry.Name(), err)
			}
			allCollections = append(allCollections, loaded.Collections...)
		}
	} else {
		// Single file path provided by user
		loaded, err := loadCollectionsFromFile(path)
		if err != nil {
			return nil, err
		}
		allCollections = append(allCollections, loaded.Collections...)
	}

	if err := ValidateCollectionDefinitions(allCollections); err != nil {
		return nil, err
	}

	return &CollectionsFile{Collections: allCollections}, nil
}

// loadEmbeddedCollection reads a specific file from the embedded FS
func loadEmbeddedCollection(embedPath string) (*CollectionsFile, error) {
	b, err := resources.Defaults.ReadFile(embedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read embedded file %s: %w", embedPath, err)
	}
	return parseCollectionsBytes(b)
}

func loadCollectionsFromFile(path string) (*CollectionsFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read collections file: %w", err)
	}
	return parseCollectionsBytes(b)
}

func parseCollectionsBytes(b []byte) (*CollectionsFile, error) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var wrapped CollectionsFile
		if err := json.Unmarshal(trimmed, &wrapped); err != nil {
			return nil, fmt.Errorf("invalid collections format: %w", err)
		}
		if len(wrapped.Collections) > 0 {
			return &wrapped, nil
		}
	} else if len(trimmed) > 0 && trimmed[0] == '[' {
		var arr []CollectionDefinition
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, fmt.Errorf("invalid collections format: %w", err)
		}
		if len(arr) > 0 {
			return &CollectionsFile{Collections: arr}, nil
		}
	}

	return nil, fmt.Errorf("invalid collections format")
}

func ParseCollectionsBytes(b []byte) (*CollectionsFile, error) {
	return parseCollectionsBytes(b)
}

func ValidateCollectionDefinitions(cols []CollectionDefinition) error {
	seenNamespaces := make(map[string]int, len(cols))

	for i, col := range cols {
		if strings.TrimSpace(col.DatabaseName) == "" || strings.TrimSpace(col.Name) == "" {
			return fmt.Errorf("loaded collection at index %d has empty 'database' or 'collection' name. Check your JSON keys: must be 'database' and 'collection' (lowercase)", i)
		}

		nsKey := strings.ToLower(strings.TrimSpace(col.DatabaseName)) + "." + strings.ToLower(strings.TrimSpace(col.Name))
		if prev, ok := seenNamespaces[nsKey]; ok {
			return fmt.Errorf("duplicate namespace %q at index %d (already declared at index %d)", col.DatabaseName+"."+col.Name, i, prev)
		}
		seenNamespaces[nsKey] = i

		if err := validateIndexes(col.Indexes); err != nil {
			return fmt.Errorf("collection %q: %w", col.DatabaseName+"."+col.Name, err)
		}
		if col.ShardConfig != nil && len(col.ShardConfig.Key) > 0 {
			if err := validateShardKey(col.ShardConfig.Key); err != nil {
				return fmt.Errorf("collection %q has invalid shardConfig: %w", col.DatabaseName+"."+col.Name, err)
			}
		}
		if col.DocumentsCount != nil && *col.DocumentsCount < 0 {
			return fmt.Errorf("collection %q has a negative documentsCount", col.DatabaseName+"."+col.Name)
		}
		if col.Weight < 0 {
			return fmt.Errorf("collection %q has a negative weight", col.DatabaseName+"."+col.Name)
		}
		if col.OperationMix != nil {
			if err := col.OperationMix.validate(); err != nil {
				return fmt.Errorf("collection %q: %w", col.DatabaseName+"."+col.Name, err)
			}
		}
		if col.Sequence != nil {
			if err := col.Sequence.validate(col.Fields); err != nil {
				return fmt.Errorf("collection %q: %w", col.DatabaseName+"."+col.Name, err)
			}
		}
		if err := validateFieldConstraints(col.Fields, ""); err != nil {
			return fmt.Errorf("collection %q field validation failed: %w", col.DatabaseName+"."+col.Name, err)
		}
	}

	return nil
}

func validateFieldConstraints(fields map[string]CollectionField, prefix string) error {
	for name, field := range fields {
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if field.Min != nil && field.Max != nil && *field.Min > *field.Max {
			return fmt.Errorf("field %q has invalid min/max: min (%d) is greater than max (%d)", path, *field.Min, *field.Max)
		}
		if field.MaxAgeSeconds < 0 {
			return fmt.Errorf("field %q has a negative maxAgeSeconds", path)
		}
		if field.MinLength > 0 && field.MaxLength > 0 && field.MinLength > field.MaxLength {
			return fmt.Errorf("field %q has invalid minLength/maxLength: minLength (%d) is greater than maxLength (%d)", path, field.MinLength, field.MaxLength)
		}
		if len(field.Fields) > 0 {
			if err := validateFieldConstraints(field.Fields, path); err != nil {
				return err
			}
		}
		if field.Items != nil {
			if err := validateFieldConstraints(map[string]CollectionField{"[]": *field.Items}, path); err != nil {
				return err
			}
		}
	}
	return nil
}

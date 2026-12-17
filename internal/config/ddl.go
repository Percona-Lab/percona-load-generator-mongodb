package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// DDLWorkloadConfig is the ddl_workload section: DDL statements from a
// definition file run during the timed workload, on their own schedule.
// AppConfig holds it as a pointer so a config without the section (and the
// /api/config output) stays unchanged.
type DDLWorkloadConfig struct {
	Enabled        bool   `yaml:"enabled"`
	DDLPath        string `yaml:"ddl_path"`
	Schedule       string `yaml:"schedule"`
	Interval       string `yaml:"interval"`
	Jitter         string `yaml:"jitter"`
	Count          int    `yaml:"count"`
	StartAfter     string `yaml:"start_after"`
	StopBefore     string `yaml:"stop_before"`
	Order          string `yaml:"order"`
	MaxConcurrent  int    `yaml:"max_concurrent"`
	Timeout        string `yaml:"timeout"`
	OnError        string `yaml:"on_error"`
	AtEnd          string `yaml:"at_end"`
	RenameMode     string `yaml:"rename_mode"`
	Cleanup        *bool  `yaml:"cleanup"`
	RecoverRenames bool   `yaml:"recover_renames"`
}

// DDL schedule, order, error, end and rename settings.
const (
	DDLScheduleInterval = "interval"
	DDLScheduleCount    = "count"
	DDLOrderSequential  = "sequential"
	DDLOrderRandom      = "random"
	DDLOnErrorContinue  = "continue"
	DDLOnErrorStop      = "stop"
	DDLAtEndWait        = "wait"
	DDLAtEndAbandon     = "abandon"
	DDLRenameCoord      = "coordinated"
	DDLRenameLive       = "live"
	DDLSeqPlaceholder   = "<seq>"
	DefaultDDLPath      = "resources/ddl"
	defaultDDLInterval  = "60s"
	defaultDDLStart     = "30s"
	defaultDDLStop      = "30s"
	defaultDDLTimeout   = "30m"
)

// DDL operations.
const (
	DDLCreateIndex      = "createIndex"
	DDLDropIndex        = "dropIndex"
	DDLCreateCollection = "createCollection"
	DDLCreateView       = "createView"
	DDLCollMod          = "collMod"
	DDLRenameCollection = "renameCollection"
	DDLDropCollection   = "dropCollection"
)

// DDLEnabled reports whether the run has DDL during the workload.
func (c *AppConfig) DDLEnabled() bool {
	return c != nil && c.DDLWorkload != nil && c.DDLWorkload.Enabled
}

// CleanupEnabled is cleanup with its default (true).
func (d DDLWorkloadConfig) CleanupEnabled() bool {
	return d.Cleanup == nil || *d.Cleanup
}

// ApplyDDLDefaults fills unset ddl_workload settings. Nothing happens
// without the section.
func ApplyDDLDefaults(cfg *AppConfig) {
	d := cfg.DDLWorkload
	if d == nil {
		return
	}
	if d.DDLPath == "" {
		d.DDLPath = DefaultDDLPath
	}
	if d.Schedule == "" {
		d.Schedule = DDLScheduleInterval
	}
	if d.Interval == "" {
		d.Interval = defaultDDLInterval
	}
	if d.Jitter == "" {
		d.Jitter = "0s"
	}
	if d.StartAfter == "" {
		d.StartAfter = defaultDDLStart
	}
	if d.StopBefore == "" {
		d.StopBefore = defaultDDLStop
	}
	if d.Order == "" {
		d.Order = DDLOrderSequential
	}
	if d.MaxConcurrent == 0 {
		d.MaxConcurrent = 1
	}
	if d.Timeout == "" {
		d.Timeout = defaultDDLTimeout
	}
	if d.OnError == "" {
		d.OnError = DDLOnErrorContinue
	}
	if d.AtEnd == "" {
		d.AtEnd = DDLAtEndWait
	}
	if d.RenameMode == "" {
		d.RenameMode = DDLRenameCoord
	}
}

// DDLTiming is the parsed schedule of ddl_workload.
type DDLTiming struct {
	Interval   time.Duration
	Jitter     time.Duration
	StartAfter time.Duration
	StopBefore time.Duration
	Timeout    time.Duration
}

// Timing parses the duration settings.
func (d DDLWorkloadConfig) Timing() (DDLTiming, error) {
	var t DDLTiming
	for _, f := range []struct {
		name string
		v    string
		out  *time.Duration
	}{
		{"interval", d.Interval, &t.Interval},
		{"jitter", d.Jitter, &t.Jitter},
		{"start_after", d.StartAfter, &t.StartAfter},
		{"stop_before", d.StopBefore, &t.StopBefore},
		{"timeout", d.Timeout, &t.Timeout},
	} {
		v, err := time.ParseDuration(strings.TrimSpace(f.v))
		if err != nil {
			return t, fmt.Errorf("ddl_workload.%s: invalid duration %q", f.name, f.v)
		}
		if v < 0 {
			return t, fmt.Errorf("ddl_workload.%s must not be negative", f.name)
		}
		*f.out = v
	}
	return t, nil
}

// ValidateDDLWorkload checks the ddl_workload settings and the features they
// cannot be combined with yet. It does nothing when the section is off.
func ValidateDDLWorkload(cfg *AppConfig) error {
	if !cfg.DDLEnabled() {
		return nil
	}
	d := cfg.DDLWorkload
	t, err := d.Timing()
	if err != nil {
		return err
	}
	switch d.Schedule {
	case DDLScheduleInterval:
		if t.Interval <= 0 {
			return fmt.Errorf("ddl_workload.interval must be greater than 0")
		}
	case DDLScheduleCount:
		if d.Count <= 0 {
			return fmt.Errorf("ddl_workload.count must be greater than 0 with schedule: count")
		}
	default:
		return fmt.Errorf("ddl_workload.schedule must be interval or count, got %q", d.Schedule)
	}
	if d.Count < 0 {
		return fmt.Errorf("ddl_workload.count must not be negative")
	}
	if d.Order != DDLOrderSequential && d.Order != DDLOrderRandom {
		return fmt.Errorf("ddl_workload.order must be sequential or random, got %q", d.Order)
	}
	if d.MaxConcurrent < 1 {
		return fmt.Errorf("ddl_workload.max_concurrent must be at least 1")
	}
	if t.Timeout <= 0 {
		return fmt.Errorf("ddl_workload.timeout must be greater than 0")
	}
	if d.OnError != DDLOnErrorContinue && d.OnError != DDLOnErrorStop {
		return fmt.Errorf("ddl_workload.on_error must be continue or stop, got %q", d.OnError)
	}
	if d.AtEnd != DDLAtEndWait && d.AtEnd != DDLAtEndAbandon {
		return fmt.Errorf("ddl_workload.at_end must be wait or abandon, got %q", d.AtEnd)
	}
	switch d.RenameMode {
	case DDLRenameCoord, DDLRenameLive:
	default:
		return fmt.Errorf("ddl_workload.rename_mode must be coordinated or live, got %q", d.RenameMode)
	}
	if strings.TrimSpace(d.DDLPath) == "" {
		return fmt.Errorf("ddl_workload.ddl_path is required")
	}
	dur, err := time.ParseDuration(strings.TrimSpace(cfg.Duration))
	if err != nil || dur <= 0 {
		return fmt.Errorf("ddl_workload needs a run duration greater than 0")
	}
	if t.StartAfter+t.StopBefore >= dur {
		return fmt.Errorf("ddl_workload: start_after (%s) + stop_before (%s) must be shorter than the duration (%s)", t.StartAfter, t.StopBefore, dur)
	}
	switch {
	case cfg.WorkloadReplayEnabled:
		return fmt.Errorf("ddl_workload cannot be combined with workload replay: a replay repeats the DDL its recording holds (turn ddl_workload off; replay in timed mode)")
	case cfg.RawInjector.Enabled:
		return fmt.Errorf("ddl_workload cannot be combined with the raw injector")
	}
	return nil
}

// DDLDefinition is one statement of a DDL definition file.
type DDLDefinition struct {
	Label      string          `json:"label,omitempty"`
	Database   string          `json:"database"`
	Collection string          `json:"collection"`
	Operation  string          `json:"operation"`
	Keys       IndexKeys       `json:"keys,omitempty"`
	Name       string          `json:"name,omitempty"`
	To         string          `json:"to,omitempty"`
	Options    json.RawMessage `json:"options,omitempty"`
	Weight     int             `json:"weight,omitempty"`
	Revert     *DDLRevert      `json:"revert,omitempty"`

	// SourceFile and Index locate the statement in its file.
	SourceFile string `json:"-"`
	Index      int    `json:"-"`
}

// DDLRevert undoes a statement After its end (or at the end of the
// iteration, whichever comes first).
type DDLRevert struct {
	After string `json:"after"`
}

// AfterDuration parses After (0: right after the statement). Validated by
// ValidateDDLDefinitions.
func (r DDLRevert) AfterDuration() time.Duration {
	d, _ := time.ParseDuration(strings.TrimSpace(r.After))
	return d
}

// OptionsDoc decodes options (Extended JSON allowed), keeping field order.
func (d DDLDefinition) OptionsDoc() (bson.D, error) {
	if len(bytes.TrimSpace(d.Options)) == 0 || string(bytes.TrimSpace(d.Options)) == "null" {
		return bson.D{}, nil
	}
	var doc bson.D
	if err := bson.UnmarshalExtJSON(d.Options, false, &doc); err != nil {
		return nil, fmt.Errorf("options must be a JSON object: %w", err)
	}
	return doc, nil
}

// Namespace is database.collection as written (the logical name).
func (d DDLDefinition) Namespace() string { return d.Database + "." + d.Collection }

// DisplayLabel is the label, or the operation and namespace.
func (d DDLDefinition) DisplayLabel() string {
	if strings.TrimSpace(d.Label) != "" {
		return d.Label
	}
	return d.Operation + " " + d.Namespace()
}

// IndexName is the name createIndex uses or dropIndex drops: name, then
// options.name, then the generated name of keys.
func (d DDLDefinition) IndexName() string {
	if strings.TrimSpace(d.Name) != "" {
		return d.Name
	}
	if opts, err := d.OptionsDoc(); err == nil {
		for _, e := range opts {
			if e.Key == "name" {
				if s, ok := e.Value.(string); ok && s != "" {
					return s
				}
			}
		}
	}
	return d.Keys.GeneratedName()
}

// HasSeq reports whether s holds the <seq> placeholder.
func HasSeq(s string) bool { return strings.Contains(s, DDLSeqPlaceholder) }

// SeqPattern matches the names a pattern with <seq> expands to.
func SeqPattern(pattern string) *regexp.Regexp {
	parts := strings.Split(pattern, DDLSeqPlaceholder)
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	return regexp.MustCompile("^" + strings.Join(parts, `[0-9]+`) + "$")
}

// DDLFile is a DDL definition file: [...] or {"ddl":[...]}.
type DDLFile struct {
	DDL []DDLDefinition `json:"ddl"`
}

// LoadDDL reads a DDL definition file, or every .json file of a directory in
// name order. Unlike query files there is no embedded fallback: running DDL
// the user did not write is never right.
func LoadDDL(path string) ([]DDLDefinition, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("ddl_workload.ddl_path is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("ddl_workload.ddl_path %s: %w", path, err)
	}
	var files []string
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("read DDL dir: %w", err)
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
		sort.Strings(files)
	} else {
		files = []string{path}
	}
	var out []DDLDefinition
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("read DDL file: %w", err)
		}
		defs, err := ParseDDLBytes(b)
		if err != nil {
			return nil, fmt.Errorf("DDL file %s: %w", filepath.Base(f), err)
		}
		for i := range defs {
			defs[i].SourceFile = filepath.Base(f)
			defs[i].Index = i
		}
		out = append(out, defs...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ddl_workload.ddl_path %s has no DDL statements", path)
	}
	return out, nil
}

// ParseDDLBytes decodes [...] or {"ddl":[...]}. Unknown fields are refused,
// so a misspelled field fails instead of being ignored.
func ParseDDLBytes(b []byte) ([]DDLDefinition, error) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var f DDLFile
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
		if len(f.DDL) == 0 {
			return nil, fmt.Errorf(`expected [{...}] or {"ddl":[...]} with at least one statement`)
		}
		return f.DDL, nil
	}
	var defs []DDLDefinition
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&defs); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if len(defs) == 0 {
		return nil, fmt.Errorf(`expected [{...}] or {"ddl":[...]} with at least one statement`)
	}
	return defs, nil
}

var ddlOperations = map[string]string{
	"createindex":      DDLCreateIndex,
	"dropindex":        DDLDropIndex,
	"createcollection": DDLCreateCollection,
	"create":           DDLCreateCollection,
	"createview":       DDLCreateView,
	"collmod":          DDLCollMod,
	"renamecollection": DDLRenameCollection,
	"rename":           DDLRenameCollection,
	"dropcollection":   DDLDropCollection,
}

var refusedDDL = map[string]string{
	"dropdatabase":    "dropDatabase is never run",
	"drop":            "use dropCollection (only for collections this DDL workload creates)",
	"dropindexes":     "use dropIndex with one index name",
	"runcommand":      "arbitrary commands are not run",
	"command":         "arbitrary commands are not run",
	"shardcollection": "sharding is set up from the collection definitions",
}

// ValidateDDLDefinitions normalizes the operations and applies the rules
// that keep the workload running: no drop of a workload collection, no
// destructive rename, no drop of a workload index. It returns warnings for
// statements that are allowed but can disturb the workload.
func ValidateDDLDefinitions(defs []DDLDefinition, cols []CollectionDefinition) ([]string, error) {
	workload := map[string]CollectionDefinition{}
	for _, c := range cols {
		workload[c.DatabaseName+"."+c.Name] = c
	}
	// Collections the file creates, by database and pattern as written.
	created := map[string]bool{}
	for i := range defs {
		op := ddlOperations[strings.ToLower(strings.TrimSpace(defs[i].Operation))]
		if op == DDLCreateCollection || op == DDLCreateView {
			created[defs[i].Database+"."+defs[i].Collection] = true
		}
	}
	renameSources := map[string]bool{}
	for i := range defs {
		if ddlOperations[strings.ToLower(strings.TrimSpace(defs[i].Operation))] == DDLRenameCollection {
			renameSources[defs[i].Database+"."+defs[i].Collection] = true
		}
	}
	var warnings []string
	for i := range defs {
		d := &defs[i]
		where := fmt.Sprintf("DDL statement %d", i)
		if d.SourceFile != "" {
			where = fmt.Sprintf("DDL statement %d in %s", d.Index, d.SourceFile)
		}
		raw := strings.ToLower(strings.TrimSpace(d.Operation))
		if why, ok := refusedDDL[raw]; ok {
			return nil, fmt.Errorf("%s: operation %q is refused: %s", where, d.Operation, why)
		}
		op, ok := ddlOperations[raw]
		if !ok {
			return nil, fmt.Errorf("%s: unknown operation %q (allowed: createIndex, dropIndex, createCollection, createView, collMod, renameCollection, dropCollection)", where, d.Operation)
		}
		d.Operation = op
		if strings.TrimSpace(d.Database) == "" || strings.TrimSpace(d.Collection) == "" {
			return nil, fmt.Errorf("%s: database and collection are required", where)
		}
		if strings.HasPrefix(d.Collection, "system.") || strings.ContainsAny(d.Collection, "$\x00") || strings.ContainsAny(d.Database, "./\\ \"$\x00") {
			return nil, fmt.Errorf("%s: invalid database or collection name", where)
		}
		if d.Weight < 0 {
			return nil, fmt.Errorf("%s: weight must not be negative", where)
		}
		opts, err := d.OptionsDoc()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		ns := d.Namespace()
		_, isWorkload := workload[ns]
		isCreated := created[ns]
		if HasSeq(d.Collection) && !isCreated {
			return nil, fmt.Errorf("%s: %s is only allowed in the name of a collection the file creates", where, DDLSeqPlaceholder)
		}
		if d.To != "" && op != DDLRenameCollection {
			return nil, fmt.Errorf("%s: 'to' is only used by renameCollection", where)
		}
		if d.Revert != nil {
			after, err := time.ParseDuration(strings.TrimSpace(d.Revert.After))
			if err != nil || after < 0 {
				return nil, fmt.Errorf("%s: revert.after must be a duration such as 2m", where)
			}
			switch op {
			case DDLCreateIndex, DDLCreateCollection, DDLCreateView, DDLRenameCollection:
			default:
				return nil, fmt.Errorf("%s: %s cannot be reverted", where, op)
			}
		}
		switch op {
		case DDLCreateIndex:
			if !isWorkload && !isCreated {
				return nil, fmt.Errorf("%s: createIndex only applies to workload collections and collections the file creates (%s is neither)", where, ns)
			}
			if err := validateIndexKeys(d.Keys); err != nil {
				return nil, fmt.Errorf("%s: %w", where, err)
			}
			if optHas(opts, "key") {
				return nil, fmt.Errorf("%s: give the index keys in 'keys', not in options", where)
			}
			if col, ok := workload[ns]; ok {
				if protectedIndexNames(col)[d.IndexName()] {
					return nil, fmt.Errorf("%s: index %q belongs to the collection definition; give the DDL index another name", where, d.IndexName())
				}
			}
		case DDLDropIndex:
			if !isWorkload && !isCreated {
				return nil, fmt.Errorf("%s: dropIndex only applies to workload collections and collections the file creates (%s is neither)", where, ns)
			}
			if len(d.Keys) > 0 {
				if err := validateIndexKeys(d.Keys); err != nil {
					return nil, fmt.Errorf("%s: %w", where, err)
				}
			}
			name := d.IndexName()
			if name == "" || name == "*" {
				return nil, fmt.Errorf("%s: dropIndex needs one index name (or keys)", where)
			}
			if name == "_id_" {
				return nil, fmt.Errorf("%s: the _id index cannot be dropped", where)
			}
			if col, ok := workload[ns]; ok && protectedIndexNames(col)[name] {
				return nil, fmt.Errorf("%s: index %q belongs to the collection definition (or is its shard key or sequence index) and is not dropped", where, name)
			}
		case DDLCreateCollection:
			if isWorkload {
				return nil, fmt.Errorf("%s: %s is a workload collection; createCollection is for other collections", where, ns)
			}
			if optHas(opts, "viewOn") {
				return nil, fmt.Errorf("%s: use createView for views", where)
			}
		case DDLCreateView:
			if isWorkload {
				return nil, fmt.Errorf("%s: %s is a workload collection; a view needs another name", where, ns)
			}
			viewOn, _ := optValue(opts, "viewOn").(string)
			if strings.TrimSpace(viewOn) == "" {
				return nil, fmt.Errorf("%s: createView needs options.viewOn", where)
			}
			if p := optValue(opts, "pipeline"); p != nil {
				if _, ok := p.(bson.A); !ok {
					return nil, fmt.Errorf("%s: options.pipeline must be an array", where)
				}
			}
			if renameSources[d.Database+"."+viewOn] {
				warnings = append(warnings, fmt.Sprintf("%s: view %s is on %s, which the file renames; the view is created on its current name and MongoDB does not update views when a collection is renamed", where, ns, viewOn))
			}
		case DDLCollMod:
			if !isWorkload && !isCreated {
				return nil, fmt.Errorf("%s: collMod only applies to workload collections and collections the file creates (%s is neither)", where, ns)
			}
			if len(opts) == 0 {
				return nil, fmt.Errorf("%s: collMod needs options", where)
			}
			if optHas(opts, "validator") {
				level, _ := optValue(opts, "validationLevel").(string)
				action, _ := optValue(opts, "validationAction").(string)
				if level != "off" && action != "warn" {
					warnings = append(warnings, fmt.Sprintf("%s: the validator rejects documents that do not match it; generated inserts and updates may fail", where))
				}
			}
		case DDLRenameCollection:
			if !isWorkload {
				return nil, fmt.Errorf("%s: renameCollection only applies to workload collections (%s is not one)", where, ns)
			}
			to := strings.TrimSpace(d.To)
			if to == "" {
				return nil, fmt.Errorf("%s: renameCollection needs 'to'", where)
			}
			if strings.Contains(to, ".") {
				return nil, fmt.Errorf("%s: 'to' is a collection name in the same database; renaming to another database is refused", where)
			}
			if strings.HasPrefix(to, "system.") || strings.ContainsAny(to, "$\x00") {
				return nil, fmt.Errorf("%s: invalid 'to' name", where)
			}
			if to == d.Collection {
				return nil, fmt.Errorf("%s: 'to' is the collection's own name", where)
			}
			for wns := range workload {
				if wns == d.Database+"."+to || (HasSeq(to) && strings.HasPrefix(wns, d.Database+".") && SeqPattern(to).MatchString(strings.TrimPrefix(wns, d.Database+"."))) {
					return nil, fmt.Errorf("%s: 'to' %q is another workload collection", where, to)
				}
			}
			if v := optValue(opts, "dropTarget"); v == true {
				return nil, fmt.Errorf("%s: dropTarget would drop an existing collection and is refused", where)
			}
			for _, e := range opts {
				if e.Key != "dropTarget" {
					return nil, fmt.Errorf("%s: renameCollection option %q is not supported", where, e.Key)
				}
			}
			if col := workload[ns]; col.ShardConfig != nil {
				warnings = append(warnings, fmt.Sprintf("%s: %s is sharded in its definition; renaming a sharded collection needs MongoDB 5.0 or later", where, ns))
			}
		case DDLDropCollection:
			if isWorkload {
				return nil, fmt.Errorf("%s: dropping workload collection %s is refused; it would break the workload", where, ns)
			}
			if !isCreated {
				return nil, fmt.Errorf("%s: dropCollection only drops collections this DDL workload creates (no createCollection or createView for %s in the file)", where, ns)
			}
		}
	}
	return warnings, nil
}

// protectedIndexNames are the indexes the workload depends on: _id, the
// collection definition's indexes, the sequence index, and the shard key.
func protectedIndexNames(col CollectionDefinition) map[string]bool {
	out := map[string]bool{"_id_": true}
	for _, idx := range col.Indexes {
		out[idx.EffectiveName()] = true
	}
	if col.Sequence != nil {
		out[IndexKeys{{Field: col.Sequence.Field, Value: int32(1)}}.GeneratedName()] = true
	}
	if col.ShardConfig != nil && len(col.ShardConfig.Key) > 0 {
		out[col.ShardConfig.Key.GeneratedName()] = true
	}
	return out
}

func optHas(d bson.D, key string) bool {
	for _, e := range d {
		if e.Key == key {
			return true
		}
	}
	return false
}

func optValue(d bson.D, key string) interface{} {
	for _, e := range d {
		if e.Key == key {
			return e.Value
		}
	}
	return nil
}

// applyDDLEnvOverrides applies PLGM_DDL_* variables. Any of them creates the
// section when the file has none.
func applyDDLEnvOverrides(cfg *AppConfig) {
	section := func() *DDLWorkloadConfig {
		if cfg.DDLWorkload == nil {
			cfg.DDLWorkload = &DDLWorkloadConfig{}
		}
		return cfg.DDLWorkload
	}
	str := func(name string, set func(d *DDLWorkloadConfig, v string)) {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			set(section(), v)
		}
	}
	boolean := func(name string, set func(d *DDLWorkloadConfig, v bool)) {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				set(section(), b)
			}
		}
	}
	integer := func(name string, set func(d *DDLWorkloadConfig, v int)) {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				set(section(), n)
			}
		}
	}
	boolean("PLGM_DDL_ENABLED", func(d *DDLWorkloadConfig, v bool) { d.Enabled = v })
	str("PLGM_DDL_PATH", func(d *DDLWorkloadConfig, v string) { d.DDLPath = v })
	str("PLGM_DDL_SCHEDULE", func(d *DDLWorkloadConfig, v string) { d.Schedule = v })
	str("PLGM_DDL_INTERVAL", func(d *DDLWorkloadConfig, v string) { d.Interval = v })
	str("PLGM_DDL_JITTER", func(d *DDLWorkloadConfig, v string) { d.Jitter = v })
	integer("PLGM_DDL_COUNT", func(d *DDLWorkloadConfig, v int) { d.Count = v })
	str("PLGM_DDL_START_AFTER", func(d *DDLWorkloadConfig, v string) { d.StartAfter = v })
	str("PLGM_DDL_STOP_BEFORE", func(d *DDLWorkloadConfig, v string) { d.StopBefore = v })
	str("PLGM_DDL_ORDER", func(d *DDLWorkloadConfig, v string) { d.Order = v })
	integer("PLGM_DDL_MAX_CONCURRENT", func(d *DDLWorkloadConfig, v int) { d.MaxConcurrent = v })
	str("PLGM_DDL_TIMEOUT", func(d *DDLWorkloadConfig, v string) { d.Timeout = v })
	str("PLGM_DDL_ON_ERROR", func(d *DDLWorkloadConfig, v string) { d.OnError = v })
	str("PLGM_DDL_AT_END", func(d *DDLWorkloadConfig, v string) { d.AtEnd = v })
	str("PLGM_DDL_RENAME_MODE", func(d *DDLWorkloadConfig, v string) { d.RenameMode = v })
	boolean("PLGM_DDL_CLEANUP", func(d *DDLWorkloadConfig, v bool) { d.Cleanup = &v })
	boolean("PLGM_DDL_RECOVER_RENAMES", func(d *DDLWorkloadConfig, v bool) { d.RecoverRenames = v })
}

// CheckDDLSyntax checks a DDL file on its own, without the collection
// definitions it will run with (the definition library stores it before a
// run picks its collections): every statement that needs a workload
// collection is checked as if its collection were one. The run checks the
// file again against its real collections.
func CheckDDLSyntax(defs []DDLDefinition) ([]string, error) {
	created := map[string]bool{}
	for _, d := range defs {
		switch ddlOperations[strings.ToLower(strings.TrimSpace(d.Operation))] {
		case DDLCreateCollection, DDLCreateView:
			created[d.Database+"."+d.Collection] = true
		}
	}
	seen := map[string]bool{}
	var cols []CollectionDefinition
	for _, d := range defs {
		switch ddlOperations[strings.ToLower(strings.TrimSpace(d.Operation))] {
		case DDLRenameCollection, DDLCreateIndex, DDLDropIndex, DDLCollMod:
			ns := d.Database + "." + d.Collection
			if !created[ns] && !seen[ns] && strings.TrimSpace(d.Database) != "" && strings.TrimSpace(d.Collection) != "" {
				seen[ns] = true
				cols = append(cols, CollectionDefinition{DatabaseName: d.Database, Name: d.Collection})
			}
		}
	}
	return ValidateDDLDefinitions(defs, cols)
}

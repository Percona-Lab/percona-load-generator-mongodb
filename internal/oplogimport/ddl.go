package oplogimport

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Bounds of the DDL file: schema changes kept from the oplog, and refusals
// listed in the report (all are counted).
const (
	maxDDLEntries  = 1000
	maxDDLRefusals = 100
)

// DDLNote replaces Note when the import writes a DDL file.
const DDLNote = "No customer values are stored: the definitions hold field names, types, generators, and placeholders taken from the oplog; every value is generated when the workload runs. The oplog's schema changes (DDL) that PLGM can repeat are in the DDL file and run during the workload (ddl_workload); indexes the oplog builds are created by that file, not with the collections. Validators and view pipelines hold values and are not written."

// DDLReport says what became of the oplog's schema changes when the import
// writes a DDL file.
type DDLReport struct {
	Written      int          `json:"written"`
	Refused      []DDLRefusal `json:"refused,omitempty"`
	RefusedTotal int          `json:"refused_total,omitempty"`
	// NotKept counts schema changes beyond the first maxDDLEntries.
	NotKept uint64 `json:"not_kept,omitempty"`
	// OptionsNotKept lists, by statement, the options left out (values
	// from the oplog or options PLGM does not set).
	OptionsNotKept []string `json:"options_not_kept,omitempty"`
}

// DDLRefusal is a schema change that is not in the DDL file, and why.
type DDLRefusal struct {
	Command   string `json:"command"`
	Namespace string `json:"namespace"`
	Reason    string `json:"reason"`
}

// ddlEntry is one schema change of a selected namespace, in oplog order.
type ddlEntry struct {
	ns, db, cmd string
	o           bson.Raw
}

// Commands that are steps of another schema change, not changes to repeat:
// commitIndexBuild carries the indexes of a two-phase build.
var ddlSteps = map[string]bool{"startIndexBuild": true, "abortIndexBuild": true}

func (c *collector) logDDL(ns, db, cmd string, o bson.Raw) {
	if !c.wantDDL || ddlSteps[cmd] {
		return
	}
	if len(c.ddlLog) >= maxDDLEntries {
		c.ddlOver++
		return
	}
	c.ddlLog = append(c.ddlLog, ddlEntry{ns: ns, db: db, cmd: cmd, o: append(bson.Raw(nil), o...)})
}

// ddlIndexSpecs are the index specs a createIndexes or commitIndexBuild
// entry builds.
func ddlIndexSpecs(e ddlEntry) []bson.Raw {
	switch e.cmd {
	case "createIndexes":
		return []bson.Raw{e.o}
	case "commitIndexBuild":
		arr, ok := e.o.Lookup("indexes").ArrayOK()
		if !ok {
			return nil
		}
		vals, _ := arr.Values()
		var out []bson.Raw
		for _, v := range vals {
			if spec, ok := v.DocumentOK(); ok {
				out = append(out, spec)
			}
		}
		return out
	}
	return nil
}

// ddlBuiltIndexes are the index names the oplog builds, by namespace: with
// a DDL file the run starts without them and the file builds them.
func (c *collector) ddlBuiltIndexes() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, e := range c.ddlLog {
		for _, spec := range ddlIndexSpecs(e) {
			if name, _ := spec.Lookup("name").StringValueOK(); name != "" {
				if out[e.ns] == nil {
					out[e.ns] = map[string]bool{}
				}
				out[e.ns][name] = true
			}
		}
	}
	return out
}

// markDDLIndexes makes the generators of ns respect the unique and TTL
// indexes the DDL file builds, as they do for the collection's own.
func (c *collector) markDDLIndexes(b *builder) {
	for _, e := range c.ddlLog {
		if e.ns != b.ns {
			continue
		}
		for _, spec := range ddlIndexSpecs(e) {
			name, _ := spec.Lookup("name").StringValueOK()
			if def, _, ok := b.convertIndex(rawIndex{name: name, spec: spec}); ok {
				b.markUnique(def)
			}
		}
	}
}

// Options kept by createCollection and collMod: none of them holds a value
// from the documents.
var (
	ddlCreateOptions = map[string]bool{"capped": true, "size": true, "max": true, "collation": true, "clusteredIndex": true, "timeseries": true, "expireAfterSeconds": true, "changeStreamPreAndPostImages": true}
	ddlCollModKeep   = map[string]bool{"validationLevel": true, "validationAction": true, "index": true, "expireAfterSeconds": true, "changeStreamPreAndPostImages": true}
)

// Fields of a command entry that are not options of the change.
var ddlIgnoredOptions = map[string]bool{"idIndex": true, "autoIndexId": true, "$db": true, "lsid": true, "writeConcern": true, "v": true}

type ddlCandidate struct {
	def     config.DDLDefinition
	cmd, ns string
	refused string
	dropped []string
}

// buildDDL turns the logged schema changes into DDL statements. Each is
// checked with the rules of a DDL file, against the collections of the
// workload and the statements before it; a refused one is listed, not
// written.
func (c *collector) buildDDL(builders map[string]*builder, cols []config.CollectionDefinition) ([]config.DDLDefinition, *DDLReport) {
	rep := &DDLReport{NotKept: c.ddlOver}
	var accepted []config.DDLDefinition
	workload := map[string]bool{}
	for _, col := range cols {
		workload[col.DatabaseName+"."+col.Name] = true
	}
	refuse := func(cmd, ns, reason string) {
		rep.RefusedTotal++
		if len(rep.Refused) < maxDDLRefusals {
			rep.Refused = append(rep.Refused, DDLRefusal{Command: cmd, Namespace: ns, Reason: reason})
		}
	}
	for _, e := range c.ddlLog {
		for _, cand := range c.ddlCandidates(e, builders, workload) {
			if cand.refused != "" {
				refuse(cand.cmd, cand.ns, cand.refused)
				continue
			}
			trial := append(append([]config.DDLDefinition(nil), accepted...), cand.def)
			if _, err := config.ValidateDDLDefinitions(trial, cols); err != nil {
				msg := err.Error()
				if _, rest, ok := strings.Cut(msg, ": "); ok && strings.HasPrefix(msg, "DDL statement ") {
					msg = rest
				}
				refuse(cand.cmd, cand.ns, msg)
				continue
			}
			accepted = append(accepted, trial[len(trial)-1])
			if len(cand.dropped) > 0 {
				rep.OptionsNotKept = append(rep.OptionsNotKept, fmt.Sprintf("%s: %s", cand.def.DisplayLabel(), strings.Join(cand.dropped, ", ")))
			}
		}
	}
	rep.Written = len(accepted)
	return accepted, rep
}

func (c *collector) ddlCandidates(e ddlEntry, builders map[string]*builder, workload map[string]bool) []ddlCandidate {
	_, coll, _ := strings.Cut(e.ns, ".")
	base := config.DDLDefinition{Database: e.db, Collection: coll}
	one := func(op string, opts bson.D, dropped []string) []ddlCandidate {
		d := base
		d.Operation = op
		d.Label = fmt.Sprintf("oplog %s %s", op, e.ns)
		if len(opts) > 0 {
			j, err := bson.MarshalExtJSON(opts, false, false)
			if err != nil {
				return []ddlCandidate{{cmd: e.cmd, ns: e.ns, refused: "options cannot be written: " + err.Error()}}
			}
			d.Options = json.RawMessage(j)
		}
		return []ddlCandidate{{def: d, cmd: e.cmd, ns: e.ns, dropped: dropped}}
	}
	refused := func(reason string) []ddlCandidate {
		ns := e.ns
		if ns == "" {
			ns = e.db
		}
		return []ddlCandidate{{cmd: e.cmd, ns: ns, refused: reason}}
	}
	if e.ns == "" {
		if e.cmd == "dropDatabase" {
			return refused("dropDatabase is never run")
		}
		return refused("database-level command; not a statement of a DDL file")
	}
	switch e.cmd {
	case "createIndexes", "commitIndexBuild":
		b := builders[e.ns]
		if b == nil {
			b = &builder{ns: e.ns, tree: c.ns[e.ns].tree, unique: map[string]bool{}, ttl: map[string]int{}}
		}
		var out []ddlCandidate
		for _, spec := range ddlIndexSpecs(e) {
			name, _ := spec.Lookup("name").StringValueOK()
			def, all, ok := b.convertIndex(rawIndex{name: name, spec: spec})
			var dropped []string
			for _, k := range all {
				if k != "createIndexes" && !ddlIgnoredOptions[k] {
					dropped = append(dropped, k)
				}
			}
			if !ok {
				out = append(out, ddlCandidate{cmd: e.cmd, ns: e.ns, refused: fmt.Sprintf("index %q uses key types or options PLGM does not create", name)})
				continue
			}
			var opts bson.D
			if def.Unique {
				opts = append(opts, bson.E{Key: "unique", Value: true})
			}
			if def.Sparse {
				opts = append(opts, bson.E{Key: "sparse", Value: true})
			}
			if def.Hidden {
				opts = append(opts, bson.E{Key: "hidden", Value: true})
			}
			if def.ExpireAfterSeconds != nil {
				opts = append(opts, bson.E{Key: "expireAfterSeconds", Value: *def.ExpireAfterSeconds})
			}
			if len(def.PartialFilterExpression) > 0 {
				var pf bson.D
				if err := bson.UnmarshalExtJSON(def.PartialFilterExpression, false, &pf); err == nil {
					opts = append(opts, bson.E{Key: "partialFilterExpression", Value: pf})
				}
			}
			cand := one(config.DDLCreateIndex, opts, dropped)
			cand[0].def.Keys, cand[0].def.Name = def.Keys, def.Name
			cand[0].def.Label = fmt.Sprintf("oplog createIndex %s %s", e.ns, def.Name)
			out = append(out, cand...)
		}
		return out
	case "dropIndexes", "deleteIndexes":
		name, ok := e.o.Lookup("index").StringValueOK()
		if !ok || name == "" || name == "*" {
			return refused("dropIndexes without one index name")
		}
		cand := one(config.DDLDropIndex, nil, nil)
		cand[0].def.Name = name
		cand[0].def.Label = fmt.Sprintf("oplog dropIndex %s %s", e.ns, name)
		return cand
	case "create":
		if workload[e.ns] {
			return refused("a workload collection: the run creates it before the workload starts")
		}
		if _, ok := e.o.Lookup("viewOn").StringValueOK(); ok {
			return refused("views are not written: their pipelines hold values from the oplog")
		}
		opts, dropped := keepOptions(e.o, ddlCreateOptions)
		return one(config.DDLCreateCollection, opts, dropped)
	case "drop":
		return one(config.DDLDropCollection, nil, nil)
	case "renameCollection":
		to, _ := e.o.Lookup("to").StringValueOK()
		toDB, toColl, _ := strings.Cut(to, ".")
		if toDB != e.db {
			return refused("renaming to another database is refused")
		}
		var opts bson.D
		if b, ok := e.o.Lookup("dropTarget").BooleanOK(); ok && b {
			opts = bson.D{{Key: "dropTarget", Value: true}}
		}
		cand := one(config.DDLRenameCollection, opts, nil)
		cand[0].def.To = toColl
		return cand
	case "collMod":
		opts, dropped := keepOptions(e.o, ddlCollModKeep)
		if len(opts) == 0 {
			return refused("nothing to repeat without values from the oplog (validators are not written)")
		}
		return one(config.DDLCollMod, opts, dropped)
	}
	return refused(fmt.Sprintf("%s is not an operation of a DDL file", e.cmd))
}

// keepOptions copies the options of a command entry that keep lists; the
// first element (the command itself) is skipped. dropped names the rest.
func keepOptions(o bson.Raw, keep map[string]bool) (bson.D, []string) {
	elems, _ := o.Elements()
	var opts bson.D
	var dropped []string
	for i, el := range elems {
		if i == 0 {
			continue
		}
		if !keep[el.Key()] {
			if !ddlIgnoredOptions[el.Key()] {
				dropped = append(dropped, el.Key())
			}
			continue
		}
		var v interface{}
		if err := el.Value().Unmarshal(&v); err != nil {
			dropped = append(dropped, el.Key())
			continue
		}
		opts = append(opts, bson.E{Key: el.Key(), Value: v})
	}
	return opts, dropped
}

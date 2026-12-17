package oplogimport

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func ddlOps(defs []config.DDLDefinition) []string {
	var out []string
	for _, d := range defs {
		s := d.Operation + " " + d.Namespace()
		if d.Name != "" {
			s += " " + d.Name
		}
		if d.To != "" {
			s += " -> " + d.To
		}
		out = append(out, s)
	}
	return out
}

func TestAnalyzeWritesTheOplogDDL(t *testing.T) {
	res, err := Analyze(fixture(t, "oplog.bson"), Options{Namespaces: []string{"shop.*"}, DDL: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"createIndex shop.orders customer_email_1",
		"createIndex shop.orders status_created_partial",
		"createIndex shop.orders created_ttl",
		"createIndex shop.orders total_partial_range",
		"renameCollection shop.tmp -> tmp2",
		"collMod shop.customers",
	}
	if got := ddlOps(res.DDL); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("DDL statements:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The written file passes the rules of a DDL file against the written
	// collections, as the run will check it.
	if _, err := config.ValidateDDLDefinitions(append([]config.DDLDefinition(nil), res.DDL...), res.Collections); err != nil {
		t.Fatalf("the DDL file does not validate: %v", err)
	}
	// The run starts as the oplog does: the indexes it builds are not
	// created with the collections.
	for _, c := range res.Collections {
		if len(c.Indexes) != 0 {
			t.Fatalf("%s keeps the oplog's indexes: %+v", c.Name, c.Indexes)
		}
	}
	rep := res.Report.DDL
	if rep == nil || rep.Written != 6 || rep.RefusedTotal != 4 || res.Report.Note != DDLNote {
		t.Fatalf("report %+v note %q", rep, res.Report.Note)
	}
	reasons := map[string]string{}
	for _, r := range rep.Refused {
		reasons[r.Command+" "+r.Namespace] = r.Reason
	}
	if !strings.Contains(reasons["create shop.orders"], "the run creates it") || !strings.Contains(reasons["drop shop.tmp2"], "only drops collections this DDL workload creates") {
		t.Fatalf("refusals %+v", rep.Refused)
	}
	if len(rep.OptionsNotKept) != 1 || !strings.Contains(rep.OptionsNotKept[0], "total_partial_range: partialFilterExpression") {
		t.Fatalf("options not kept %v", rep.OptionsNotKept)
	}
	// No value from the oplog: partial filters are rewritten or left out.
	b, _ := json.Marshal(res.DDL)
	for _, v := range []string{"canary_pending", "987654"} {
		if strings.Contains(string(b), v) {
			t.Fatalf("the DDL file holds the oplog value %q: %s", v, b)
		}
	}
	if !strings.Contains(string(b), `"unique":true`) || !strings.Contains(string(b), `"expireAfterSeconds":3600`) {
		t.Fatalf("index options lost: %s", b)
	}

	// Without the option nothing changes: indexes stay with the collections.
	plain, err := Analyze(fixture(t, "oplog.bson"), Options{Namespaces: []string{"shop.*"}})
	if err != nil {
		t.Fatal(err)
	}
	if plain.DDL != nil || plain.Report.DDL != nil || plain.Report.Note != Note {
		t.Fatalf("plain import: ddl %v report %v", plain.DDL, plain.Report.DDL)
	}
	for _, c := range plain.Collections {
		if c.Name == "orders" && len(c.Indexes) == 0 {
			t.Fatal("a plain import must keep the oplog's indexes with the collection")
		}
	}
}

func cmdEntry(ns string, sec uint32, o bson.D) bson.D {
	return bson.D{{Key: "op", Value: "c"}, {Key: "ns", Value: ns}, {Key: "ts", Value: ts(sec)}, {Key: "o", Value: o}}
}

func TestAnalyzeDDLEdgeCases(t *testing.T) {
	in := entries(t,
		insert("app.users", 1, 10),
		cmdEntry("app.$cmd", 11, bson.D{{Key: "createIndexes", Value: "users"}, {Key: "v", Value: int32(2)}, {Key: "key", Value: bson.D{{Key: "v", Value: int32(1)}}}, {Key: "name", Value: "v_1"}, {Key: "collation", Value: bson.D{{Key: "locale", Value: "fr"}}}}),
		cmdEntry("app.$cmd", 12, bson.D{{Key: "dropIndexes", Value: "users"}, {Key: "index", Value: "v_1"}}),
		cmdEntry("app.$cmd", 13, bson.D{{Key: "dropIndexes", Value: "users"}, {Key: "index", Value: "*"}}),
		cmdEntry("app.$cmd", 14, bson.D{{Key: "create", Value: "scratch"}, {Key: "capped", Value: true}, {Key: "size", Value: int64(4096)}, {Key: "validator", Value: bson.D{{Key: "secret", Value: "s3cr3t-value"}}}, {Key: "idIndex", Value: bson.D{{Key: "key", Value: bson.D{{Key: "_id", Value: 1}}}}}}),
		cmdEntry("app.$cmd", 15, bson.D{{Key: "drop", Value: "scratch"}}),
		cmdEntry("app.$cmd", 16, bson.D{{Key: "create", Value: "v"}, {Key: "viewOn", Value: "users"}, {Key: "pipeline", Value: bson.A{bson.D{{Key: "$match", Value: bson.D{{Key: "v", Value: "s3cr3t-value"}}}}}}}),
		cmdEntry("app.$cmd", 17, bson.D{{Key: "collMod", Value: "users"}, {Key: "validator", Value: bson.D{{Key: "v", Value: "s3cr3t-value"}}}}),
		cmdEntry("app.$cmd", 18, bson.D{{Key: "renameCollection", Value: "app.users"}, {Key: "to", Value: "other.users"}}),
		cmdEntry("app.$cmd", 19, bson.D{{Key: "renameCollection", Value: "app.users"}, {Key: "to", Value: "app.users_old"}, {Key: "dropTarget", Value: true}}),
		cmdEntry("app.$cmd", 20, bson.D{{Key: "drop", Value: "users"}}),
		cmdEntry("app.$cmd", 21, bson.D{{Key: "dropDatabase", Value: int32(1)}}),
		cmdEntry("app.$cmd", 22, bson.D{{Key: "convertToCapped", Value: "users"}, {Key: "size", Value: int64(1 << 20)}}),
		cmdEntry("app.$cmd", 23, bson.D{{Key: "startIndexBuild", Value: "users"}}),
		insert("app.users", 2, 30),
	)
	res, err := Analyze(in, Options{Namespaces: []string{"app.*"}, DDL: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"createIndex app.users v_1", "dropIndex app.users v_1", "createCollection app.scratch", "dropCollection app.scratch"}
	if got := ddlOps(res.DDL); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statements %v, want %v", got, want)
	}
	b, _ := json.Marshal(res.DDL)
	if strings.Contains(string(b), "s3cr3t") || !strings.Contains(string(b), `"capped":true`) {
		t.Fatalf("DDL file %s", b)
	}
	rep := res.Report.DDL
	got := map[string]string{}
	for _, r := range rep.Refused {
		got[r.Command] += r.Reason + "|"
	}
	for cmd, reason := range map[string]string{
		"dropIndexes":      "without one index name",
		"create":           "views are not written",
		"collMod":          "validators are not written",
		"renameCollection": "another database",
		"drop":             "dropping workload collection app.users is refused",
		"dropDatabase":     "never run",
		"convertToCapped":  "not an operation of a DDL file",
	} {
		if !strings.Contains(got[cmd], reason) {
			t.Errorf("%s refused with %q, want %q", cmd, got[cmd], reason)
		}
	}
	if !strings.Contains(got["renameCollection"], "dropTarget") {
		t.Errorf("rename with dropTarget not refused: %q", got["renameCollection"])
	}
	if strings.Contains(fmt.Sprint(rep.Refused), "startIndexBuild") {
		t.Error("index build steps are not schema changes to list")
	}
	notKept := strings.Join(rep.OptionsNotKept, ";")
	if !strings.Contains(notKept, "v_1: collation") || !strings.Contains(notKept, "app.scratch: validator") || strings.Contains(notKept, "idIndex") {
		t.Fatalf("options not kept %q", notKept)
	}

	// A given index the oplog builds is built by the DDL file, not by setup.
	specs := map[string][]IndexSpec{"app.users": {
		{Spec: mustRaw(t, bson.D{{Key: "key", Value: bson.D{{Key: "v", Value: int32(1)}}}, {Key: "name", Value: "v_1"}}), Source: "source"},
		{Spec: mustRaw(t, bson.D{{Key: "key", Value: bson.D{{Key: "w", Value: int32(1)}}}, {Key: "name", Value: "w_1"}}), Source: "source"},
	}}
	res, err = Analyze(entries(t, insert("app.users", 1, 10), cmdEntry("app.$cmd", 11, bson.D{{Key: "createIndexes", Value: "users"}, {Key: "key", Value: bson.D{{Key: "v", Value: int32(1)}}}, {Key: "name", Value: "v_1"}})),
		Options{Namespaces: []string{"app.users"}, IndexSpecs: specs, DDL: true})
	if err != nil {
		t.Fatal(err)
	}
	if ix := res.Collections[0].Indexes; len(ix) != 1 || ix[0].Name != "w_1" {
		t.Fatalf("collection indexes %+v, want only w_1", ix)
	}
	if got := ddlOps(res.DDL); len(got) != 1 || got[0] != "createIndex app.users v_1" {
		t.Fatalf("statements %v", got)
	}
}

func mustRaw(t *testing.T, d bson.D) bson.Raw {
	t.Helper()
	b, err := bson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAnalyzeDDLKeepsAtMostMaxEntries(t *testing.T) {
	docs := []bson.D{insert("app.users", 1, 1)}
	for i := 0; i < maxDDLEntries+5; i++ {
		docs = append(docs, cmdEntry("app.$cmd", 2, bson.D{{Key: "collMod", Value: "users"}, {Key: "validationLevel", Value: "moderate"}}))
	}
	start := time.Now()
	res, err := Analyze(entries(t, docs...), Options{Namespaces: []string{"app.users"}, DDL: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Report.DDL.Written != maxDDLEntries || res.Report.DDL.NotKept != 5 {
		t.Fatalf("report %+v", res.Report.DDL)
	}
	t.Logf("%d statements checked in %s", maxDDLEntries, time.Since(start))
}

package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestSeedCount(t *testing.T) {
	zero, five := 0, 5
	cols := []CollectionDefinition{{Name: "a"}, {Name: "b", DocumentsCount: &zero}, {Name: "c", DocumentsCount: &five}}
	if got := cols[0].SeedCount(100); got != 100 {
		t.Fatalf("unset = %d", got)
	}
	if got := cols[1].SeedCount(100); got != 0 {
		t.Fatalf("explicit 0 = %d", got)
	}
	if got := SeedTotal(cols, 100); got != 105 {
		t.Fatalf("total = %d", got)
	}
	if got := SeedTotal(cols[:1], 0); got != 0 {
		t.Fatalf("total without seeding = %d", got)
	}
}

func TestDocumentsCountJSON(t *testing.T) {
	file, err := ParseCollectionsBytes([]byte(`[{"database":"d","collection":"a","fields":{},"documentsCount":0},{"database":"d","collection":"b","fields":{}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if c := file.Collections[0].DocumentsCount; c == nil || *c != 0 {
		t.Fatalf("explicit 0 lost: %v", c)
	}
	if file.Collections[1].DocumentsCount != nil {
		t.Fatal("absent documentsCount set")
	}
	out, _ := json.Marshal(file.Collections[1])
	if strings.Contains(string(out), "documentsCount") {
		t.Fatalf("absent documentsCount written: %s", out)
	}
	neg := -1
	if err := ValidateCollectionDefinitions([]CollectionDefinition{{DatabaseName: "d", Name: "a", DocumentsCount: &neg}}); err == nil {
		t.Fatal("negative documentsCount accepted")
	}
}

func TestQueryWeight(t *testing.T) {
	qs, err := ParseQueriesBytes([]byte(`[{"collection":"a","operation":"update","filter":{},"update":{"$set":{"x":"<generated>"}},"weight":7}]`))
	if err != nil {
		t.Fatal(err)
	}
	if err := NormalizeAndValidateQueries(qs.Queries); err != nil {
		t.Fatal(err)
	}
	if qs.Queries[0].Weight != 7 {
		t.Fatalf("weight = %d", qs.Queries[0].Weight)
	}
	out, _ := json.Marshal(QueryDefinition{Collection: "a", Operation: "find", Filter: map[string]interface{}{}})
	if strings.Contains(string(out), "weight") {
		t.Fatalf("absent weight written: %s", out)
	}
	bad := []QueryDefinition{{Collection: "a", Operation: "find", Filter: map[string]interface{}{}, Weight: -1}}
	if err := NormalizeAndValidateQueries(bad); err == nil {
		t.Fatal("negative weight accepted")
	}
}

func TestCollectionWeightAndMix(t *testing.T) {
	file, err := ParseCollectionsBytes([]byte(`[{"database":"d","collection":"a","fields":{},"weight":3,"operationMix":{"insert":40,"update":60}}]`))
	if err != nil {
		t.Fatal(err)
	}
	c := file.Collections[0]
	if c.Weight != 3 || c.OperationMix == nil || c.OperationMix.Insert != 40 || c.OperationMix.Update != 60 {
		t.Fatalf("collection = %+v", c)
	}
	if err := ValidateCollectionDefinitions(file.Collections); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(CollectionDefinition{DatabaseName: "d", Name: "b"})
	if strings.Contains(string(out), "weight") || strings.Contains(string(out), "operationMix") {
		t.Fatalf("absent fields written: %s", out)
	}
	bad := map[string]CollectionDefinition{
		"negative weight": {DatabaseName: "d", Name: "a", Weight: -1},
		"sum not 100":     {DatabaseName: "d", Name: "a", OperationMix: &OperationMix{Insert: 50}},
		"negative share":  {DatabaseName: "d", Name: "a", OperationMix: &OperationMix{Insert: 110, Update: -10}},
	}
	for name, col := range bad {
		if err := ValidateCollectionDefinitions([]CollectionDefinition{col}); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestStatusRefreshRateDefault(t *testing.T) {
	path := t.TempDir() + "/c.yaml"
	if err := os.WriteFile(path, []byte("concurrency: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAppConfig(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StatusRefreshRateSec != 1 {
		t.Fatalf("status_refresh_rate_sec = %d, want 1 when the file omits it", cfg.StatusRefreshRateSec)
	}
}

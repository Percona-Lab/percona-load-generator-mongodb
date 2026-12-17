package config

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The sample DDL files in resources/ddl/samples are what users copy: each
// must load and pass the DDL rules against the collection file it is named
// after, and together they show every supported operation.
func TestDDLSamplesMatchTheirCollectionFiles(t *testing.T) {
	resources := filepath.Join("..", "..", "resources")
	collectionFiles, err := filepath.Glob(filepath.Join(resources, "collections", "*.json"))
	if err != nil || len(collectionFiles) == 0 {
		t.Fatalf("collection files: %v %v", collectionFiles, err)
	}
	ops := map[string]bool{}
	for _, colFile := range collectionFiles {
		name := filepath.Base(colFile)
		t.Run(name, func(t *testing.T) {
			sample := filepath.Join(resources, "ddl", "samples", name)
			if _, err := os.Stat(sample); err != nil {
				t.Fatalf("no sample DDL file for collections/%s: %v", name, err)
			}
			cols, err := LoadCollections(colFile, false)
			if err != nil {
				t.Fatalf("LoadCollections: %v", err)
			}
			defs, err := LoadDDL(sample)
			if err != nil {
				t.Fatalf("LoadDDL: %v", err)
			}
			if _, err := ValidateDDLDefinitions(defs, cols.Collections); err != nil {
				t.Fatalf("ValidateDDLDefinitions: %v", err)
			}
			if _, err := CheckDDLSyntax(defs); err != nil {
				t.Fatalf("CheckDDLSyntax: %v", err)
			}
			for _, d := range defs {
				ops[d.Operation] = true
			}
		})
	}
	var missing []string
	for _, op := range []string{DDLCreateIndex, DDLDropIndex, DDLCreateCollection, DDLCreateView, DDLCollMod, DDLRenameCollection, DDLDropCollection} {
		if !ops[op] {
			missing = append(missing, op)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("no sample shows %s", strings.Join(missing, ", "))
	}
}

// The default ddl_path is the resources/ddl directory: its samples folder
// must not be loaded with it, since the samples target other collections.
func TestDefaultDDLPathIgnoresTheSamplesFolder(t *testing.T) {
	defs, err := LoadDDL(filepath.Join("..", "..", DefaultDDLPath))
	if err != nil {
		t.Fatalf("LoadDDL: %v", err)
	}
	for _, d := range defs {
		if d.SourceFile != "default.json" {
			t.Fatalf("statement from %s loaded with the default path", d.SourceFile)
		}
	}
}

package stats

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestWriteDDLSummary(t *testing.T) {
	c := NewCollector()
	c.RecordDDL(DDLEvent{Kind: DDLKindStatement, Label: "idx", Operation: "createIndex", Namespace: "a.f", Duration: 2 * time.Second, OK: true})
	c.RecordDDL(DDLEvent{Kind: DDLKindStatement, Label: "idx", Operation: "createIndex", Namespace: "a.f", Duration: 4 * time.Second, Error: "IndexOptionsConflict"})
	c.RecordDDL(DDLEvent{Kind: DDLKindStatement, Label: "swap", Operation: "renameCollection", Namespace: "a.f", Target: "a.f_1", Offset: 90 * time.Second, Duration: 5 * time.Millisecond, Pause: 12 * time.Millisecond, OK: true})
	c.RecordDDL(DDLEvent{Kind: DDLKindRevert, Label: "swap", Operation: "renameCollection", Namespace: "a.f", Target: "a.f", OK: true})
	c.RecordDDL(DDLEvent{Kind: DDLKindStatement, Label: "drop tmp", Operation: "dropCollection", Namespace: "a.t_<seq>", Skipped: true, Error: "none"})
	c.RecordDDL(DDLEvent{Kind: DDLKindCleanup, Operation: "dropIndex", Target: "a.f ddl_x", OK: true})
	var out bytes.Buffer
	c.printDDLSummary(&out)
	s := out.String()
	for _, want := range []string{
		"DDL DURING THE WORKLOAD",
		"idx            createIndex       2     1   1       0        2s   4s",
		"swap (revert)",
		"a.f (revert) -> a.f",
		"First error of idx: IndexOptionsConflict",
		"+1m30s  a.f -> a.f_1 (traffic paused 12ms)",
		"drop tmp",
		"dropIndex a.f ddl_x: ok",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
	var empty bytes.Buffer
	NewCollector().printDDLSummary(&empty)
	if empty.Len() != 0 {
		t.Fatalf("no DDL, no section: %q", empty.String())
	}
}

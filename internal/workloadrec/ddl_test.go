package workloadrec

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func ddlHeader() Header {
	h := testHeader(1)
	h.DDL = &DDLRecording{Definitions: json.RawMessage(`{"ddl":[{"database":"db","collection":"c","operation":"renameCollection","to":"c2"}]}`), RenameMode: "coordinated", MaxConcurrent: 1, Timeout: "30m", OnError: "continue", AtEnd: "wait", Cleanup: true}
	return h
}

func TestRecordingWithDDLRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rec.ndjson")
	r, err := NewRecorder(path, Options{}, ddlHeader())
	if err != nil {
		t.Fatal(err)
	}
	r.Record(Entry{Worker: 1, NS: "db.c", Op: "find", OK: true, Command: bson.D{{Key: "filter", Value: bson.D{}}}, Offset: time.Second})
	r.RecordDDL(DDLLine{OffsetUS: 1_500_000, Index: 0, Label: "swap", Op: "renameCollection", NS: "db.c"})
	r.Record(Entry{Worker: 1, NS: "db.c", Op: "find", OK: true, Command: bson.D{{Key: "filter", Value: bson.D{}}}, Offset: 2 * time.Second})
	res := r.Close()
	if res.Status != StatusComplete || res.Ops != 2 {
		t.Fatalf("result = %+v", res)
	}

	info, err := Scan(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Format != FormatVersionDDL || info.Header.DDL == nil || info.Header.DDL.RenameMode != "coordinated" {
		t.Fatalf("header = %+v", info.Header)
	}
	if len(info.DDL) != 1 || info.DDL[0].Label != "swap" || info.DDL[0].OffsetUS != 1_500_000 || info.DDL[0].Type != LineDDL || info.DDL[0].DDLIteration() != 1 {
		t.Fatalf("ddl lines = %+v", info.DDL)
	}
	if info.Ops != 2 || info.Trailer.DDLStatements != 1 {
		t.Fatalf("ops %d, trailer %+v", info.Ops, info.Trailer)
	}
	// DDL lines are not operations: Stream and the commands hash skip them.
	n := 0
	if err := Stream(context.Background(), path, func(*OpLine) error { n++; return nil }); err != nil || n != 2 {
		t.Fatalf("streamed %d ops, err %v", n, err)
	}
	s, err := PeekRecording(path)
	if err != nil || s.Header.DDL == nil {
		t.Fatalf("peek: %v %+v", err, s)
	}
}

func TestRecordingWithoutDDLKeepsFormatOneAndIgnoresDDL(t *testing.T) {
	r, path := newTestRecorder(t, 0, 16, 1)
	r.RecordDDL(DDLLine{Index: 0, Op: "createIndex", NS: "db.c"})
	r.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, FormatVersion+`"`) || strings.Contains(text, `"ddl`) {
		t.Fatalf("a recording without DDL changed:\n%s", text)
	}
}

func TestScanRejectsInconsistentDDL(t *testing.T) {
	r, path := newTestRecorder(t, 0, 16, 1)
	r.Close()
	raw, _ := os.ReadFile(path)
	lines := strings.SplitN(string(raw), "\n", 2)
	write := func(content string) string {
		p := filepath.Join(t.TempDir(), "bad.ndjson")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ddlLine := `{"type":"ddl","offset_us":1,"index":0,"op":"createIndex","ns":"db.c"}` + "\n"
	cases := map[string]struct{ content, want string }{
		"ddl line in format 1":     {lines[0] + "\n" + ddlLine + lines[1], "recording without DDL"},
		"format 2 without a block": {strings.Replace(lines[0], FormatVersion, FormatVersionDDL, 1) + "\n" + lines[1], "does not match its ddl block"},
		"unknown format":           {strings.Replace(lines[0], FormatVersion, "plgm-workload-record/9", 1) + "\n" + lines[1], "unsupported workload recording format"},
	}
	for name, tc := range cases {
		if _, err := Scan(write(tc.content)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}

	// The trailer's DDL count must match the lines.
	path2 := filepath.Join(t.TempDir(), "rec.ndjson")
	r2, err := NewRecorder(path2, Options{}, ddlHeader())
	if err != nil {
		t.Fatal(err)
	}
	r2.RecordDDL(DDLLine{Index: 0, Op: "renameCollection", NS: "db.c"})
	r2.Close()
	raw2, _ := os.ReadFile(path2)
	cut := strings.Replace(string(raw2), `{"type":"ddl"`, `{"type":"x"`, 1)
	if _, err := Scan(write(cut)); err == nil {
		t.Error("an unknown line type was accepted")
	}
	parts := strings.Split(strings.TrimSpace(string(raw2)), "\n")
	dropped := parts[0] + "\n" + parts[2] + "\n"
	if _, err := Scan(write(dropped)); err == nil || !strings.Contains(err.Error(), "1 DDL statements but the file has 0") {
		t.Errorf("missing ddl line: err = %v", err)
	}
}

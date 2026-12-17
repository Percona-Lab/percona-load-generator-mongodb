package webui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/definitions"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/oplogimport"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/report"
)

// Oplog workloads: an uploaded oplog is scanned (namespace table), then the
// selected namespaces become a collection and a query definition in the
// definition library plus a saved oplog workload that a run (operation_mode
// oplog) uses. Uploads are kept as 0600 temp files only until the workload is
// created, for at most oplogUploadTTL, and never after the UI shuts down.

const oplogUploadTTL = time.Hour

// oplogUpload is a scanned upload waiting for "Create workload".
type oplogUpload struct {
	dir     string
	files   []string // server paths
	names   []string // uploaded file names
	expires time.Time
}

// OplogWorkload is a saved workload: the definitions it created and its
// report (counts and names only).
type OplogWorkload struct {
	ID                     string   `json:"id"`
	Name                   string   `json:"name"`
	CreatedAt              string   `json:"created_at"`
	Files                  []string `json:"files"`
	Namespaces             []string `json:"namespaces"`
	CollectionDefinitionID string   `json:"collection_definition_id"`
	QueryDefinitionID      string   `json:"query_definition_id"`
	// DDLDefinitionID is the DDL definition made from the oplog's schema
	// changes ("Run the oplog's schema changes"), DDLStatements its size.
	DDLDefinitionID string               `json:"ddl_definition_id,omitempty"`
	DDLStatements   int                  `json:"ddl_statements,omitempty"`
	Settings        oplogimport.Settings `json:"settings"`
	Report          *oplogimport.Report  `json:"report"`
	// Queries lists the update and delete shapes (one per shape) for the
	// summary: field names and how often each ran, never values.
	Queries []OplogQuery `json:"queries"`
}

// OplogQuery is one update or delete shape of a saved workload.
type OplogQuery struct {
	Collection string `json:"collection"`
	Operation  string `json:"operation"`
	Label      string `json:"label"`
	Weight     int    `json:"weight"`
}

// oplogState holds the uploads and the saved workloads file.
type oplogState struct {
	mu        sync.Mutex
	uploads   map[string]*oplogUpload
	storePath string
}

func defaultOplogStorePath() string {
	return filepath.Join(filepath.Dir(definitions.DefaultStorePath()), "oplog_workloads.json")
}

func (s *WebServer) oplog() *oplogState {
	s.oplogOnce.Do(func() {
		if s.oplogState == nil {
			s.oplogState = &oplogState{storePath: defaultOplogStorePath()}
		}
		if s.oplogState.uploads == nil {
			s.oplogState.uploads = map[string]*oplogUpload{}
		}
	})
	return s.oplogState
}

func (o *oplogState) load() ([]OplogWorkload, error) {
	b, err := os.ReadFile(o.storePath)
	if os.IsNotExist(err) {
		return []OplogWorkload{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []OplogWorkload
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("read %s: %w", o.storePath, err)
	}
	return out, nil
}

func (o *oplogState) save(list []OplogWorkload) error {
	if err := os.MkdirAll(filepath.Dir(o.storePath), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := o.storePath + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, o.storePath)
}

// sweep removes expired uploads. Callers hold o.mu.
func (o *oplogState) sweep(now time.Time) {
	for token, u := range o.uploads {
		if now.After(u.expires) {
			_ = os.RemoveAll(u.dir)
			delete(o.uploads, token)
		}
	}
}

// removeOplogUploads deletes every upload (UI shutdown).
func (s *WebServer) removeOplogUploads() {
	o := s.oplog()
	o.mu.Lock()
	defer o.mu.Unlock()
	for token, u := range o.uploads {
		_ = os.RemoveAll(u.dir)
		delete(o.uploads, token)
	}
}

// oplogWorkload returns a saved workload whose definitions still exist.
func (s *WebServer) oplogWorkload(id string) (*OplogWorkload, error) {
	list, err := s.oplogWorkloads()
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("oplog workload %q not found (its definitions may have been deleted)", id)
}

// oplogWorkloads lists saved workloads, newest first, leaving out those
// whose definitions were deleted from the library.
func (s *WebServer) oplogWorkloads() ([]OplogWorkload, error) {
	o := s.oplog()
	o.mu.Lock()
	list, err := o.load()
	o.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := []OplogWorkload{}
	for _, w := range list {
		if s.DefinitionStore == nil {
			break
		}
		if _, err := s.DefinitionStore.Get(definitions.KindCollection, w.CollectionDefinitionID); err != nil {
			continue
		}
		if _, err := s.DefinitionStore.Get(definitions.KindQuery, w.QueryDefinitionID); err != nil {
			continue
		}
		out = append(out, w)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

func (s *WebServer) handleOplogScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "upload one or more oplog files (oplog_file): " + err.Error()})
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["oplog_file"]
	if len(files) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "upload one or more oplog files (oplog_file)"})
		return
	}
	dir, err := os.MkdirTemp("", "plgm-oplog-*")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	up := &oplogUpload{dir: dir, expires: time.Now().Add(oplogUploadTTL)}
	fail := func(status int, msg string) {
		_ = os.RemoveAll(dir)
		writeJSON(w, status, map[string]string{"error": msg})
	}
	for i, fh := range files {
		src, err := fh.Open()
		if err != nil {
			fail(http.StatusBadRequest, "read "+fh.Filename+": "+err.Error())
			return
		}
		dst := filepath.Join(dir, fmt.Sprintf("oplog-%d", i))
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err == nil {
			_, err = io.Copy(out, src)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}
		src.Close()
		if err != nil {
			fail(http.StatusInternalServerError, "store "+fh.Filename+": "+err.Error())
			return
		}
		up.files = append(up.files, dst)
		up.names = append(up.names, filepath.Base(fh.Filename))
	}
	rep, err := scanOplogFiles(up)
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	token := newComparisonID()
	o := s.oplog()
	o.mu.Lock()
	o.sweep(time.Now())
	o.uploads[token] = up
	o.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"token": token, "scan": rep})
}

func openOplogUpload(up *oplogUpload) ([]oplogimport.Input, func(), error) {
	var opened []*os.File
	closeAll := func() {
		for _, f := range opened {
			f.Close()
		}
	}
	var inputs []oplogimport.Input
	for i, p := range up.files {
		f, err := os.Open(p)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		opened = append(opened, f)
		inputs = append(inputs, oplogimport.Input{Name: up.names[i], R: f})
	}
	return inputs, closeAll, nil
}

func scanOplogFiles(up *oplogUpload) (*oplogimport.ScanReport, error) {
	inputs, closeAll, err := openOplogUpload(up)
	if err != nil {
		return nil, err
	}
	defer closeAll()
	return oplogimport.Scan(inputs)
}

func (s *WebServer) handleOplogWorkloads(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.oplogWorkloads()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"workloads": list})
	case http.MethodPost:
		s.createOplogWorkload(w, r)
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
			return
		}
		if err := s.deleteOplogWorkload(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET, POST, or DELETE"})
	}
}

func (s *WebServer) createOplogWorkload(w http.ResponseWriter, r *http.Request) {
	if s.DefinitionStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the definition library is not available"})
		return
	}
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	defer r.MultipartForm.RemoveAll()
	token := strings.TrimSpace(r.FormValue("token"))
	var namespaces []string
	for _, v := range r.MultipartForm.Value["namespace"] {
		if v = strings.TrimSpace(v); v != "" {
			namespaces = append(namespaces, v)
		}
	}
	if len(namespaces) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "select at least one namespace"})
		return
	}
	o := s.oplog()
	o.mu.Lock()
	o.sweep(time.Now())
	up := o.uploads[token]
	o.mu.Unlock()
	if up == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the uploaded oplog is no longer available (uploads are kept for one hour); scan it again"})
		return
	}
	specs := map[string][]oplogimport.IndexSpec{}
	if f, _, err := r.FormFile("index_file"); err == nil {
		b, rerr := io.ReadAll(io.LimitReader(f, 32<<20))
		f.Close()
		if rerr == nil {
			rerr = oplogimport.ParseIndexSpecs(b, "file", specs)
		}
		if rerr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "index definitions: " + rerr.Error()})
			return
		}
	}
	inputs, closeAll, err := openOplogUpload(up)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	withDDL := formOn(r.FormValue("ddl"))
	res, err := oplogimport.Analyze(inputs, oplogimport.Options{Namespaces: namespaces, IndexSpecs: specs, DDL: withDDL})
	closeAll()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	now := time.Now().UTC()
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "Oplog " + strings.TrimSuffix(up.names[0], filepath.Ext(up.names[0])) + " " + now.Format("2006-01-02 15:04")
	}
	colContent, _ := json.Marshal(res.Collections)
	queryContent, _ := json.Marshal(res.Queries)
	desc := "Derived from an oplog (" + strings.Join(namespaces, ", ") + "). No values from the oplog."
	colDef, err := s.saveDerivedDefinition(definitions.KindCollection, name+" (collections)", desc, string(colContent))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save collection definition: " + err.Error()})
		return
	}
	queryDef, err := s.saveDerivedDefinition(definitions.KindQuery, name+" (queries)", desc, string(queryContent))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save query definition: " + err.Error()})
		return
	}
	wl := OplogWorkload{
		ID: newComparisonID(), Name: name, CreatedAt: now.Format(time.RFC3339), Files: up.names, Namespaces: namespaces,
		CollectionDefinitionID: colDef.ID, QueryDefinitionID: queryDef.ID, Settings: res.Settings, Report: res.Report,
		Queries: []OplogQuery{},
	}
	if len(res.DDL) > 0 {
		ddlContent, _ := json.Marshal(res.DDL)
		ddlDef, err := s.saveDerivedDefinition(definitions.KindDDL, name+" (DDL)", "Schema changes from an oplog ("+strings.Join(namespaces, ", ")+"), in oplog order. No values from the oplog.", string(ddlContent))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save DDL definition: " + err.Error()})
			return
		}
		wl.DDLDefinitionID, wl.DDLStatements = ddlDef.ID, len(res.DDL)
	}
	for _, q := range res.Queries {
		// Each shape is an updateOne/updateMany (deleteOne/deleteMany) pair.
		if q.Operation == "updateOne" || q.Operation == "deleteOne" {
			op := strings.TrimSuffix(q.Operation, "One")
			wl.Queries = append(wl.Queries, OplogQuery{Collection: q.Database + "." + q.Collection, Operation: op, Label: strings.TrimSuffix(q.Label, " (from oplog)"), Weight: q.Weight})
		}
	}
	o.mu.Lock()
	list, err := o.load()
	if err == nil {
		list = append(list, wl)
		err = o.save(list)
	}
	// The upload is no longer needed: the definitions hold everything.
	_ = os.RemoveAll(up.dir)
	delete(o.uploads, token)
	o.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save oplog workload: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"workload": wl})
}

// saveDerivedDefinition stores a definition, reusing one with identical
// content and making the name unique.
func (s *WebServer) saveDerivedDefinition(kind definitions.Kind, name, desc, content string) (definitions.Definition, error) {
	canonical, err := definitions.ValidateContent(kind, []byte(content))
	if err != nil {
		return definitions.Definition{}, err
	}
	existing, err := s.DefinitionStore.List(kind)
	if err != nil {
		return definitions.Definition{}, err
	}
	names := map[string]bool{}
	for _, d := range existing {
		full, err := s.DefinitionStore.Get(kind, d.ID)
		if err == nil && full.Content == canonical {
			return full, nil
		}
		names[strings.ToLower(d.Name)] = true
	}
	unique := name
	for i := 2; names[strings.ToLower(unique)]; i++ {
		unique = fmt.Sprintf("%s %d", name, i)
	}
	return s.DefinitionStore.Create(kind, definitions.Input{Name: unique, Description: desc, Content: content, Format: "json", SourceFilename: unique + ".json"})
}

// oplogRunSummary is what a run's report, Download Summary, and stored run
// say about its oplog workload: names and counts only.
type oplogRunSummary struct {
	Name           string            `json:"name"`
	Files          []string          `json:"files"`
	Namespaces     []string          `json:"namespaces"`
	Mix            string            `json:"mix"`
	Seeded         []string          `json:"documents_seeded"`
	IndexesApplied int               `json:"indexes_applied"`
	DDLNotUsed     map[string]uint64 `json:"ddl_not_used"`
	QueryShapes    int               `json:"query_shapes"`
}

func newOplogRunSummary(wl *OplogWorkload) oplogRunSummary {
	st := wl.Settings
	mix := fmt.Sprintf("insert %d%%, update %d%%, delete %d%%", st.InsertPercent, st.UpdatePercent, st.DeletePercent)
	if st.UseTransactions {
		mix += fmt.Sprintf(", transactions %d%% (1 to %d operations each)", st.TransactionPercent, st.MaxTransactionOps)
	}
	sum := oplogRunSummary{Name: wl.Name, Files: wl.Files, Namespaces: wl.Namespaces, Mix: mix, Seeded: []string{}, DDLNotUsed: map[string]uint64{}, QueryShapes: len(wl.Queries)}
	if wl.Report != nil {
		for _, n := range wl.Report.Namespaces {
			sum.Seeded = append(sum.Seeded, fmt.Sprintf("%s %d", n.Namespace, n.DocumentsToSeed))
			sum.IndexesApplied += len(n.Indexes)
		}
		for k, v := range wl.Report.DDLNotUsed {
			sum.DDLNotUsed[k] = v
		}
	}
	return sum
}

// storedOplogRunSummary reads the summary a stored run kept in its config.
func storedOplogRunSummary(cfg map[string]any) (oplogRunSummary, bool) {
	v, ok := cfg["oplog_workload"]
	if !ok || v == nil {
		return oplogRunSummary{}, false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return oplogRunSummary{}, false
	}
	var sum oplogRunSummary
	if json.Unmarshal(b, &sum) != nil || sum.Name == "" {
		return oplogRunSummary{}, false
	}
	return sum, true
}

func (sum oplogRunSummary) reportItems() ([]report.KV, []string) {
	ddl := "none"
	if len(sum.DDLNotUsed) > 0 {
		keys := make([]string, 0, len(sum.DDLNotUsed))
		for k := range sum.DDLNotUsed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = fmt.Sprintf("%s %d", k, sum.DDLNotUsed[k])
		}
		ddl = strings.Join(parts, ", ")
	}
	items := []report.KV{
		{Key: "Workload", Value: sum.Name},
		{Key: "Oplog files", Value: strings.Join(sum.Files, ", ")},
		{Key: "Namespaces", Value: strings.Join(sum.Namespaces, ", ")},
		{Key: "Operation mix (from the oplog)", Value: sum.Mix},
		{Key: "Documents seeded", Value: strings.Join(sum.Seeded, ", ")},
		{Key: "Indexes created during setup", Value: fmt.Sprint(sum.IndexesApplied)},
		{Key: "Update and delete shapes", Value: fmt.Sprint(sum.QueryShapes)},
		{Key: "Schema changes (DDL) not run", Value: ddl},
	}
	notes := []string{
		oplogimport.Note,
		"Operations follow the mix derived from the oplog, not its exact order, and run as fast as the server allows; an oplog holds no reads.",
	}
	return items, notes
}

// deleteOplogWorkload removes a saved workload and the definitions it
// created, unless another saved workload still uses them.
func (s *WebServer) deleteOplogWorkload(id string) error {
	o := s.oplog()
	o.mu.Lock()
	defer o.mu.Unlock()
	list, err := o.load()
	if err != nil {
		return err
	}
	var gone *OplogWorkload
	kept := list[:0]
	for i := range list {
		if list[i].ID == id && gone == nil {
			w := list[i]
			gone = &w
			continue
		}
		kept = append(kept, list[i])
	}
	if gone == nil {
		return fmt.Errorf("oplog workload %q not found", id)
	}
	if err := o.save(kept); err != nil {
		return err
	}
	if s.DefinitionStore == nil {
		return nil
	}
	used := map[string]bool{}
	for _, w := range kept {
		used[w.CollectionDefinitionID] = true
		used[w.QueryDefinitionID] = true
		used[w.DDLDefinitionID] = true
	}
	if gone.DDLDefinitionID != "" && !used[gone.DDLDefinitionID] {
		_ = s.DefinitionStore.Delete(definitions.KindDDL, gone.DDLDefinitionID)
	}
	if !used[gone.CollectionDefinitionID] {
		_ = s.DefinitionStore.Delete(definitions.KindCollection, gone.CollectionDefinitionID)
	}
	if !used[gone.QueryDefinitionID] {
		_ = s.DefinitionStore.Delete(definitions.KindQuery, gone.QueryDefinitionID)
	}
	return nil
}

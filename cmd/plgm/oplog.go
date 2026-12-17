package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/oplogimport"
	"go.mongodb.org/mongo-driver/v2/bson"
	mongodrv "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const oplogUsage = `Usage: %[1]s oplog scan [--json] FILE...
       %[1]s oplog import --namespaces NS[,NS...] [flags] FILE...

Builds a workload from the writes in an oplog. The workload runs like any
custom workload: PLGM seeds generated data and sends generated values. No value
from the oplog is stored; database, collection, and field names are kept.

Export an oplog with mongodump (BSON), for example:
  mongodump -d local -c oplog.rs --out dump
then use dump/local/oplog.rs.bson. Extended JSON (bsondump, mongoexport;
NDJSON or one array) and gzip/zstd files work too. For a sharded cluster,
export each shard's oplog and pass all files.

scan     lists every namespace with its inserts, updates, deletes,
         transactions, and schema changes (DDL). It writes nothing.
import   writes, to --out: collections.json and queries.json (the
         definitions), settings.yaml (a complete run configuration), and
         report.json. Schema changes are not run; indexes the oplog creates
         are created with the collections. With --ddl, the schema changes
         PLGM can repeat go to ddl.json and run during the workload
         (ddl_workload, in oplog order); indexes the oplog builds are then
         built by ddl.json during the run. Refused changes are listed.

Run the result with:
  PLGM_URI=mongodb://... %[1]s --config OUT/settings.yaml

`

// runOplog implements "plgm oplog" and returns the exit code.
func runOplog(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, oplogUsage, os.Args[0])
		return 2
	}
	switch args[0] {
	case "scan":
		return runOplogScan(args[1:], stdout, stderr)
	case "import":
		return runOplogImport(args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		fmt.Fprintf(stdout, oplogUsage, os.Args[0])
		return 0
	}
	fmt.Fprintf(stderr, "oplog: unknown command %q\n", args[0])
	fmt.Fprintf(stderr, oplogUsage, os.Args[0])
	return 2
}

// parseFiles parses flags that may come before or after the file arguments.
func parseFiles(fs *flag.FlagSet, args []string) ([]string, int) {
	var files []string
	for {
		if err := fs.Parse(args); err != nil {
			if err == flag.ErrHelp {
				return nil, 0
			}
			return nil, 2
		}
		if fs.NArg() == 0 {
			break
		}
		files = append(files, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(files) == 0 {
		fs.Usage()
		return nil, 2
	}
	return files, -1
}

// openInputs opens the oplog files; close closes them.
func openInputs(files []string) (inputs []oplogimport.Input, closeAll func(), err error) {
	var opened []*os.File
	closeAll = func() {
		for _, f := range opened {
			f.Close()
		}
	}
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		opened = append(opened, f)
		inputs = append(inputs, oplogimport.Input{Name: p, R: f})
	}
	return inputs, closeAll, nil
}

func runOplogScan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("oplog scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Print the scan as JSON")
	fs.Usage = func() {
		fmt.Fprintf(stderr, oplogUsage, os.Args[0])
		fmt.Fprintln(stderr, "Flags of scan:")
		fs.PrintDefaults()
	}
	files, code := parseFiles(fs, args)
	if code >= 0 {
		return code
	}
	inputs, closeAll, err := openInputs(files)
	if err != nil {
		fmt.Fprintf(stderr, "oplog scan: %v\n", err)
		return 1
	}
	defer closeAll()
	rep, err := oplogimport.Scan(inputs)
	if err != nil {
		fmt.Fprintf(stderr, "oplog scan: %v\n", err)
		return 1
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	fmt.Fprintf(stdout, "%d entries in %d file(s) (%s), spanning %s.\n\n", rep.Entries, len(rep.Files), strings.Join(rep.Formats, ", "), spanText(rep.SpanSeconds))
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "NAMESPACE\tINSERTS\tUPDATES\tDELETES\tTRANSACTIONS\tDDL NOT USED\t")
	for _, s := range rep.Namespaces {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%s\t\n", s.Namespace, s.Inserts, s.Updates, s.Deletes, s.Transactions, countsText(s.DDL))
	}
	tw.Flush()
	if len(rep.DDLByCommand) > 0 {
		fmt.Fprintf(stdout, "\nSchema changes (DDL) are not run: %s.\n", countsText(rep.DDLByCommand))
	}
	if len(rep.SkippedByReason) > 0 {
		fmt.Fprintf(stdout, "Skipped entries: %s.\n", countsText(rep.SkippedByReason))
	}
	for _, w := range rep.Warnings {
		fmt.Fprintf(stdout, "Warning: %s\n", w)
	}
	fmt.Fprintf(stdout, "\nImport the namespaces you want with: %s oplog import --namespaces db.collection,db.* --out DIR FILE...\n", os.Args[0])
	return 0
}

// Files written by "oplog import".
const (
	oplogCollectionsFile = "collections.json"
	oplogQueriesFile     = "queries.json"
	oplogSettingsFile    = "settings.yaml"
	oplogReportFile      = "report.json"
	oplogDDLFile         = "ddl.json"
)

func runOplogImport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("oplog import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	namespaces := fs.String("namespaces", "", "Namespaces to build the workload from, comma-separated: db.collection or db.* (required)")
	out := fs.String("out", "plgm_oplog_workload", "Directory to write the workload to (created; an existing directory may hold only these files)")
	indexes := fs.String("indexes", "", "JSON file of index specs by namespace, for indexes created before the oplog starts: {\"db.coll\": [getIndexes() output], ...}")
	ddl := fs.Bool("ddl", false, "Also write ddl.json: the oplog's schema changes PLGM can repeat, run during the workload in oplog order (ddl_workload); indexes the oplog builds are built by it during the run, not before")
	sourceURI := fs.String("source-uri", "", "Read the index definitions of the selected namespaces from this server (listCollections and listIndexes only; documents are never read)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, oplogUsage, os.Args[0])
		fmt.Fprintln(stderr, "Flags of import:")
		fs.PrintDefaults()
	}
	files, code := parseFiles(fs, args)
	if code >= 0 {
		return code
	}
	sel := splitList(*namespaces)
	if len(sel) == 0 {
		fmt.Fprintln(stderr, "oplog import: --namespaces is required (run \"oplog scan\" to list them)")
		return 2
	}
	if err := checkOutDir(*out); err != nil {
		fmt.Fprintf(stderr, "oplog import: %v\n", err)
		return 1
	}
	specs := map[string][]oplogimport.IndexSpec{}
	if *indexes != "" {
		if err := readIndexFile(*indexes, specs); err != nil {
			fmt.Fprintf(stderr, "oplog import: %s: %v\n", *indexes, err)
			return 1
		}
	}
	if *sourceURI != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		err := readSourceIndexes(ctx, *sourceURI, sel, specs)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "oplog import: read indexes from the source server: %v\n", err)
			return 1
		}
	}
	inputs, closeAll, err := openInputs(files)
	if err != nil {
		fmt.Fprintf(stderr, "oplog import: %v\n", err)
		return 1
	}
	defer closeAll()
	res, err := oplogimport.Analyze(inputs, oplogimport.Options{Namespaces: sel, IndexSpecs: specs, DDL: *ddl})
	if err != nil {
		fmt.Fprintf(stderr, "oplog import: %v\n", err)
		return 1
	}
	paths, err := writeOplogWorkload(*out, files, res)
	if err != nil {
		fmt.Fprintf(stderr, "oplog import: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, oplogimport.SummaryText(res.Report))
	fmt.Fprintf(stdout, "\nWrote %s.\n", strings.Join(paths, ", "))
	fmt.Fprintf(stdout, "Run it with: PLGM_URI=mongodb://... %s --config %s\n", os.Args[0], paths[2])
	fmt.Fprintln(stdout, "Each run drops and re-creates the selected collections on that server, then seeds them.")
	return 0
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// checkOutDir refuses a path that is a file or a directory holding files
// other than an earlier import's.
func checkOutDir(dir string) error {
	info, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("--out %s is a file, not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	ours := map[string]bool{oplogCollectionsFile: true, oplogQueriesFile: true, oplogSettingsFile: true, oplogReportFile: true, oplogDDLFile: true}
	for _, e := range entries {
		if !ours[e.Name()] {
			return fmt.Errorf("--out %s holds other files (%s); use an empty or new directory", dir, e.Name())
		}
	}
	return nil
}

// readIndexFile reads {"db.coll": [index spec, ...], ...} in Extended JSON.
func readIndexFile(path string, specs map[string][]oplogimport.IndexSpec) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return oplogimport.ParseIndexSpecs(b, "file", specs)
}

// indexLister reads collection names and index specs from a server.
type indexLister interface {
	collections(ctx context.Context, db string) ([]string, error)
	indexes(ctx context.Context, db, coll string) ([]bson.Raw, error)
	close(ctx context.Context)
}

var newIndexLister = func(ctx context.Context, uri string) (indexLister, error) {
	client, err := mongodrv.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx, nil); err != nil {
		client.Disconnect(ctx)
		return nil, err
	}
	return driverLister{client}, nil
}

type driverLister struct{ client *mongodrv.Client }

func (d driverLister) collections(ctx context.Context, db string) ([]string, error) {
	return d.client.Database(db).ListCollectionNames(ctx, bson.D{{Key: "type", Value: "collection"}})
}

func (d driverLister) indexes(ctx context.Context, db, coll string) ([]bson.Raw, error) {
	cur, err := d.client.Database(db).Collection(coll).Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []bson.Raw
	for cur.Next(ctx) {
		out = append(out, append(bson.Raw(nil), cur.Current...))
	}
	return out, cur.Err()
}

func (d driverLister) close(ctx context.Context) { d.client.Disconnect(ctx) }

// readSourceIndexes adds the index specs of the selected namespaces. A
// db.* pattern lists that database's collections. Collections missing on the
// server are skipped.
func readSourceIndexes(ctx context.Context, uri string, patterns []string, specs map[string][]oplogimport.IndexSpec) error {
	l, err := newIndexLister(ctx, uri)
	if err != nil {
		return err
	}
	defer l.close(ctx)
	seen := map[string]bool{}
	for _, p := range patterns {
		db, coll, ok := strings.Cut(p, ".")
		if !ok {
			continue // Analyze reports the bad pattern
		}
		colls := []string{coll}
		if coll == "*" {
			if colls, err = l.collections(ctx, db); err != nil {
				return fmt.Errorf("list collections of %s: %w", db, err)
			}
			sort.Strings(colls)
		}
		for _, c := range colls {
			ns := db + "." + c
			if seen[ns] || strings.HasPrefix(c, "system.") {
				continue
			}
			seen[ns] = true
			list, err := l.indexes(ctx, db, c)
			if err != nil {
				var cmdErr mongodrv.CommandError
				if errors.As(err, &cmdErr) && cmdErr.Code == 26 { // NamespaceNotFound
					continue
				}
				return fmt.Errorf("list indexes of %s: %w", ns, err)
			}
			for _, spec := range list {
				specs[ns] = append(specs[ns], oplogimport.IndexSpec{Spec: spec, Source: "source"})
			}
		}
	}
	return nil
}

// writeOplogWorkload writes the definitions, settings, and report; it
// returns their paths (collections, queries, settings, report, then ddl.json
// when the import has DDL statements). A ddl.json of an earlier import is
// removed otherwise.
func writeOplogWorkload(dir string, files []string, res *oplogimport.Result) ([]string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	paths := []string{
		filepath.Join(abs, oplogCollectionsFile), filepath.Join(abs, oplogQueriesFile),
		filepath.Join(abs, oplogSettingsFile), filepath.Join(abs, oplogReportFile),
	}
	cols, err := json.MarshalIndent(res.Collections, "", "  ")
	if err != nil {
		return nil, err
	}
	queries, err := json.MarshalIndent(res.Queries, "", "  ")
	if err != nil {
		return nil, err
	}
	report, err := json.MarshalIndent(res.Report, "", "  ")
	if err != nil {
		return nil, err
	}
	ddlPath := filepath.Join(abs, oplogDDLFile)
	contents := [][]byte{append(cols, '\n'), append(queries, '\n'), nil, append(report, '\n')}
	if len(res.DDL) > 0 {
		ddl, err := json.MarshalIndent(res.DDL, "", "  ")
		if err != nil {
			return nil, err
		}
		paths = append(paths, ddlPath)
		contents = append(contents, append(ddl, '\n'))
		contents[2] = []byte(oplogSettings(paths[0], paths[1], ddlPath, files, res))
	} else {
		if err := os.Remove(ddlPath); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		contents[2] = []byte(oplogSettings(paths[0], paths[1], "", files, res))
	}
	for i, p := range paths {
		if err := os.WriteFile(p, contents[i], 0o600); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// oplogSettings is a complete run configuration for the workload: a loaded
// config file starts from zero values, so every setting a run needs is here.
func oplogSettings(collections, queries, ddl string, files []string, res *oplogimport.Result) string {
	s := res.Settings
	q := func(v string) string { b, _ := json.Marshal(v); return string(b) }
	maxTxn := s.MaxTransactionOps
	if maxTxn <= 0 {
		maxTxn = 5
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# PLGM oplog workload, generated by \"plgm oplog import\" on %s\n", time.Now().UTC().Format("2006-01-02 15:04 UTC"))
	fmt.Fprintf(&b, "# from %s.\n", strings.Join(files, ", "))
	b.WriteString("# The definitions hold field names, types, and generators; no value from the oplog.\n")
	b.WriteString("# Edit anything below; it runs like any custom workload.\n\n")
	b.WriteString("# Connection: set uri here or the PLGM_URI environment variable.\n")
	b.WriteString("uri: \"mongodb://localhost:27017\"\n\n")
	b.WriteString("default_workload: false\n")
	fmt.Fprintf(&b, "collections_path: %s\n", q(collections))
	fmt.Fprintf(&b, "queries_path: %s\n\n", q(queries))
	b.WriteString("# Every run drops and re-creates the collections, creates their indexes, and\n")
	b.WriteString("# seeds the documents the oplog updated or deleted (documentsCount of each\n")
	b.WriteString("# collection; documents_count applies to collections without one).\n")
	b.WriteString("drop_collections: true\nskip_seed: false\ndocuments_count: 0\nseed_batch_size: 1000\nseed_concurrency: 1\n\n")
	b.WriteString("# No rate limit: operations run as fast as the server takes them.\n")
	b.WriteString("concurrency: 4\nduration: \"60s\"\niterations: 1\ninterval_delay: \"0s\"\n\n")
	b.WriteString("# Operation mix derived from the oplog (each collection also has its own\n")
	b.WriteString("# weight and mix in collections.json). An oplog holds no reads.\n")
	fmt.Fprintf(&b, "find_percent: %d\nupdate_percent: %d\ndelete_percent: %d\ninsert_percent: %d\nbulk_insert_percent: 0\naggregate_percent: %d\n",
		s.FindPercent, s.UpdatePercent, s.DeletePercent, s.InsertPercent, s.AggregatePercent)
	fmt.Fprintf(&b, "use_transactions: %t\ntransaction_percent: %d\nmax_transaction_ops: %d\n\n", s.UseTransactions, s.TransactionPercent, maxTxn)
	b.WriteString("# Every update and delete in an oplog hit an existing document, so filters\n")
	b.WriteString("# always take their values from seeded or inserted documents.\n")
	b.WriteString("existing_record_hit_rate: 100\n\n")
	b.WriteString("insert_batch_size: 10\ninsert_cache_size: 1000\nfind_batch_size: 10\nfind_limit: 5\nuse_findone_for_limit_one: true\n")
	b.WriteString("op_timeout_ms: 500\nretry_attempts: 2\nretry_backoff_ms: 5\nstatus_refresh_rate_sec: 1\n\n")
	b.WriteString("insights_enabled: true\ninsights_explain_enabled: true\n")
	if ddl != "" {
		b.WriteString("\n# Schema changes (DDL) from the oplog, in oplog order (ddl.json). Each runs once,\n")
		b.WriteString("# spread evenly between start_after and the last stop_before of the run, while\n")
		b.WriteString("# the workload runs. At the end renamed collections get their names back and\n")
		b.WriteString("# what the DDL created is dropped (cleanup). See docs/ddl-workloads.md.\n")
		fmt.Fprintf(&b, "ddl_workload:\n  enabled: true\n  ddl_path: %s\n  schedule: count\n  count: %d\n  start_after: \"10s\"\n  stop_before: \"10s\"\n  order: sequential\n", q(ddl), len(res.DDL))
	}
	return b.String()
}

func countsText(m map[string]uint64) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

func spanText(sec int64) string {
	return (time.Duration(sec) * time.Second).String()
}

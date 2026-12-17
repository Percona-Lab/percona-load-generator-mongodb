package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"strings"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/benchmark"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/db"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/logger"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/mongo"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/multitarget"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/stats"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/webui"
	"golang.org/x/term"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "compare-replays" {
		config.BuildVersion = version
		os.Exit(runCompareReplays(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "import-traffic" {
		config.BuildVersion = version
		os.Exit(runImportTraffic(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "oplog" {
		config.BuildVersion = version
		os.Exit(runOplog(os.Args[2:], os.Stdout, os.Stderr))
	}
	configFlag := flag.String("config", "config.yaml", "Path to the configuration file")
	versionFlag := flag.Bool("version", false, "Print version information and exit")
	webuiFlag := flag.Bool("webui", false, "Start the interactive Web UI")
	webuiPort := flag.Int("webui-port", 9999, "Port for the Web UI")
	webuiTLS := flag.Bool("webui-tls", false, "Serve the Web UI over HTTPS (default: HTTP on loopback, no cert warnings)")
	webuiCert := flag.String("webui-cert", "", "Path to a TLS certificate file for the Web UI (implies --webui-tls)")
	webuiKey := flag.String("webui-key", "", "Path to the TLS private key file for the Web UI (implies --webui-tls)")
	injectorFlag := flag.Bool("raw-injector", false, "Enable Raw BSON Injector (High Performance Mode)")
	injectorType := flag.String("raw-injector-type", "insert", "Operation: insert, upsert, update, delete, find, mixed")
	injectorSize := flag.Int("raw-injector-size", 1024, "Document size in bytes")
	injectorBatch := flag.Int("raw-injector-batch", 1000, "Bulk batch size (ops per network round trip)")
	injectorMaxDocs := flag.Int64("raw-injector-max-docs", 10000000, "Maximum number of documents to operate on")
	injectorDrop := flag.Bool("raw-injector-drop", false, "Drop the collection before starting")
	var replayTargets replayTargetFlags
	flag.Var(&replayTargets, "replay-target", "Multi-target replay: label=uri of one target (repeat for 2-8 targets; replaces workload_replay_targets)")
	replayTargetsMode := flag.String("replay-targets-mode", "", "Multi-target replay: sequential (default) or concurrent")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "\nplgm: Percona Load Generator for MongoDB Clusters\n")
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] [config_file]\n\n", os.Args[0])

		fmt.Fprintf(os.Stderr, "Examples:\n")
		fmt.Fprintf(os.Stderr, "  %s                    # Run with default 'config.yaml'\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s my_test.yaml       # Run with specific config file\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s --help             # Show this help message\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s compare-replays A B # Compare two replay/deterministic outcome files (see compare-replays --help)\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s import-traffic LOG  # Convert mongod logs / system.profile exports into a recording (see import-traffic --help)\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s oplog scan|import   # Build a workload from the writes in an oplog (see oplog --help)\n\n", os.Args[0])

		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()

		fmt.Fprintf(os.Stderr, "\nEnvironment Variables (Overrides):\n")

		fmt.Fprintf(os.Stderr, " [Connection]\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_URI", "Connection URI")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_USERNAME", "Database User")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_PASSWORD", "Database Password (Recommended: Use Prompt)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DIRECT_CONNECTION", "Force direct connection (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_REPLICASET_NAME", "Replica Set name")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_READ_PREFERENCE", "nearest")

		fmt.Fprintf(os.Stderr, "\n [Web UI]\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "--webui", "Flag: Start the interactive Web UI")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "--webui-port", "Flag: Port for the Web UI (default: 9999)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "--webui-tls", "Flag: Serve Web UI over HTTPS (default: HTTP on loopback)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "--webui-cert", "Flag: TLS certificate file for the Web UI (implies --webui-tls)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "--webui-key", "Flag: TLS private key file for the Web UI (implies --webui-tls)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WEBUI_TLS", "Serve Web UI over HTTPS (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WEBUI_TLS_CERT", "TLS certificate file path for the Web UI")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WEBUI_TLS_KEY", "TLS private key file path for the Web UI")

		fmt.Fprintf(os.Stderr, "\n [Workload Core]\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DEFAULT_WORKLOAD", "Use built-in workload (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_COLLECTIONS_PATH", "Path to collection JSON")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_QUERIES_PATH", "Path to query JSON")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DURATION", "Test duration (e.g. 60s, 5m)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_ITERATIONS", "Number of times to repeat the workload")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INTERVAL_DELAY", "Time to pause between iterations (e.g. 5s, 1m)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_CONCURRENCY", "Number of active workers")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DOCUMENTS_COUNT", "Initial seed document count")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DROP_COLLECTIONS", "Drop collections on start (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_SKIP_SEED", "Do not seed initial data on start (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_SEED_CONCURRENCY", "Number of concurrent seed writers (default: 1)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_SEED_BATCH_SIZE", "Number of documents to insert per batch during SEED phase")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DEBUG_MODE", "Enable verbose logic logs (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_PPROF_ENABLED", "Enable pprof server on localhost:6060 (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_USE_TRANSACTIONS", "Enable transactional workloads (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_MAX_TRANSACTION_OPS", "Maximum number of operations to group into a single transaction block")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_RANDOM_SEED", "Seed for reproducible data and operations (0 = random)")

		fmt.Fprintf(os.Stderr, "\n [Workload Record & Replay] (Off by default)\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_ENABLED", "Record every sent operation to an NDJSON file (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_PATH", "Recording file (default: plgm_workload_record.ndjson; holds literal values)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_MAX_BYTES", "Size cap, uncompressed; 0 = unlimited (default: 536870912)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_BACKPRESSURE", "fail (default: stop recording) or block (workers wait for the writer)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_COMPRESSION", "none (default), zstd, or gzip")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_OUTCOMES", "Store each op's latency, error code, and result summary (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_RECORD_RESULT_CHECKSUMS", "Add an order-sensitive result checksum to find/aggregate outcomes (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_ENABLED", "Replay a recording instead of generating operations (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_PATH", "Recording file to replay")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_MODE", "per_worker (default) or timed (keep recorded offsets)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_ALLOW_MISMATCH", "Replay even if definitions differ from the recording (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_OUTCOMES_PATH", "Replay outcome file (needs outcomes on)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_TARGETS", "Multi-target: label=uri;label=uri (2-8 targets; uri is then not used)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_TARGETS_MODE", "sequential (default) or concurrent")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_REPLAY_OPS", "all (default) or reads_only (skip and count writes)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_DATA_FINGERPRINT", "off (default), counts, or dbhash: starting-data check")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_DETERMINISTIC", "Same seed = same generated operations, no recording (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_OPERATIONS_PER_WORKER", "Ops per worker in one pass (required when deterministic); the run continues with further ops until duration ends")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_WORKLOAD_DETERMINISTIC_OUTCOMES_PATH", "Deterministic outcome file (needs outcomes on)")

		fmt.Fprintf(os.Stderr, "\n [Raw Injector Mode] (High Performance Hardware Test)\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR", "Enable Raw Injector mode (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_TYPE", "Operation: insert, upsert, update, delete, find, mixed")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_SIZE", "Document size in bytes")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_BATCH_SIZE", "Operations per network batch (default: 1000)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_MAX_DOCS", "Total documents to operate on (default: 10M)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_DROP", "Drop collection on start (true/false)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_DB", "Database name")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INJECTOR_COLLECTION", "Collection name")

		fmt.Fprintf(os.Stderr, "\n [Operation Ratios] (Must sum to ~100)\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_FIND_PERCENT", "% of ops that are FIND")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_UPDATE_PERCENT", "% of ops that are UPDATE")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INSERT_PERCENT", "% of ops that are INSERT")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_DELETE_PERCENT", "% of ops that are DELETE")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_AGGREGATE_PERCENT", "% of ops that are AGGREGATE")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_TRANSACTION_PERCENT", "% of ops that are TRANSACTIONAL")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_BULK_INSERT_PERCENT", "% of ops that are BULK INSERTS")

		fmt.Fprintf(os.Stderr, "\n [Performance Optimization]\n")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_FIND_BATCH_SIZE", "Docs returned per cursor batch")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INSERT_BATCH_SIZE", "Number of docs in batch bulk insert")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_FIND_LIMIT", "Max docs per Find query")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_INSERT_CACHE_SIZE", "Generator buffer size")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_OP_TIMEOUT_MS", "Soft timeout per DB op (ms)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_RETRY_ATTEMPTS", "Retry attempts for failures")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_RETRY_BACKOFF_MS", "Wait time between retries (ms)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "PLGM_STATUS_REFRESH_RATE_SEC", "Status report interval (sec)")
		fmt.Fprintf(os.Stderr, "  %-35s %s\n", "GOMAXPROCS", "Go Runtime CPU limit")
		fmt.Fprintf(os.Stderr, "\n")
	}

	flag.Parse()
	config.BuildVersion = version

	if *versionFlag {
		fmt.Printf("plgm v%s\n", version)
		os.Exit(0)
	}

	configPath := *configFlag
	if len(flag.Args()) > 0 {
		configPath = flag.Args()[0]
	}

	// Determine if the user is explicitly trying to start the Web UI
	webUIRequested := *webuiFlag || strings.ToLower(os.Getenv("PLGM_WEBUI_ENABLED")) == "true"

	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		// If running in CLI mode, strictly require the config file
		if !webUIRequested {
			fmt.Printf("Error: Configuration file '%s' not found.\n", configPath)
			fmt.Printf("To run the CLI workload, a config file is required. To run the interactive Web UI without a config, use the --webui flag.\n")
			os.Exit(1)
		}
		// If Web UI IS requested, we just log a warning and proceed with an empty/default config
		log.Printf("Warning: Configuration file '%s' not found. Starting Web UI with default settings.\n", configPath)
	} else if err != nil {
		fmt.Printf("Error checking config file '%s': %v\n", configPath, err)
		os.Exit(1)
	}

	ctx := context.Background()
	appCfg, err := config.LoadAppConfig(configPath, webUIRequested)
	if err != nil {
		log.Fatal("Failed to load application config:", err)
	}

	if appCfg.PprofEnabled {
		go func() {
			log.Println("PPROF server running on localhost:6060")
			log.Println(http.ListenAndServe("localhost:6060", nil))
		}()
	}

	if *webuiFlag || appCfg.WebUI.Enabled {
		port := appCfg.WebUI.Port
		// Explicit flags override the config file / environment.
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "webui-port":
				port = *webuiPort
			case "webui-tls":
				appCfg.WebUI.TLSEnabled = *webuiTLS
			case "webui-cert":
				appCfg.WebUI.TLSCertFile = *webuiCert
			case "webui-key":
				appCfg.WebUI.TLSKeyFile = *webuiKey
			}
		})
		// Supplying a cert/key implies TLS should be enabled.
		if appCfg.WebUI.TLSCertFile != "" && appCfg.WebUI.TLSKeyFile != "" {
			appCfg.WebUI.TLSEnabled = true
		}

		server := webui.NewServer(appCfg)
		if err := server.Start(port); err != nil {
			log.Fatalf("Failed to start Web UI: %v", err)
		}
		return // Exit main so we don't accidentally run the CLI workload
	}

	// Post-run explain exists only in the Web UI; capturing explain samples
	// in a CLI run would cost per-operation work for nothing.
	appCfg.InsightsExplainEnabled = false

	if len(replayTargets) > 0 || *replayTargetsMode != "" {
		if err := applyReplayTargetFlags(appCfg, replayTargets, *replayTargetsMode); err != nil {
			log.Fatal(err)
		}
	}
	disableTargetCompression(appCfg)

	if !strings.Contains(appCfg.URI, "compressors=") {
		if strings.Contains(appCfg.URI, "?") {
			appCfg.URI += "&compressors=none"
		} else {
			appCfg.URI += "?compressors=none"
		}
		logger.Info("Performance: Automatically disabled driver compression (compressors=none)")
	}

	if names := config.CredentialsOverriddenByURI(appCfg); len(names) > 0 {
		logger.Info("Credentials: the username and password in the URI of %s are used; the separate username and password are ignored there", strings.Join(names, ", "))
	}
	promptCredentials(appCfg, term.IsTerminal(int(os.Stdin.Fd())), os.Stdin, os.Stdout, func() ([]byte, error) {
		return term.ReadPassword(int(os.Stdin.Fd()))
	})

	// -----------------------------------------------------------------------
	// EXECUTION BRANCH 1: RAW INJECTOR MODE
	// -----------------------------------------------------------------------
	if *injectorFlag || appCfg.RawInjector.Enabled {
		appCfg.RawInjector.Enabled = true

		if *injectorType != "insert" {
			appCfg.RawInjector.Type = *injectorType
		}
		if *injectorSize != 1024 {
			appCfg.RawInjector.DocumentSize = *injectorSize
		}
		if *injectorBatch != 1000 {
			appCfg.RawInjector.BatchSize = *injectorBatch
		}
		if *injectorMaxDocs != 10000000 {
			appCfg.RawInjector.MaxDocs = *injectorMaxDocs
		}
		if *injectorDrop {
			appCfg.RawInjector.DropCollection = true
		}

		if appCfg.RawInjector.Type == "" {
			appCfg.RawInjector.Type = "insert"
		}
		if appCfg.RawInjector.DocumentSize == 0 {
			appCfg.RawInjector.DocumentSize = 200
		}
		if appCfg.RawInjector.BatchSize == 0 {
			appCfg.RawInjector.BatchSize = 1000
		}
		if appCfg.RawInjector.MaxDocs == 0 {
			appCfg.RawInjector.MaxDocs = 10000000
		}

		injectorDBName := appCfg.RawInjector.DBName
		if injectorDBName == "" {
			injectorDBName = "plgm_injector"
		}

		benchConn, err := db.Connect(ctx, appCfg, injectorDBName)
		if err != nil {
			log.Fatal(err)
		}
		defer benchConn.Disconnect(ctx)

		intervalDuration, _ := time.ParseDuration(appCfg.IntervalDelay)
		for i := 1; i <= appCfg.Iterations; i++ {
			log.Printf("Starting Raw Injector iteration %d of %d", i, appCfg.Iterations)
			if err := benchmark.RunRawInjector(ctx, benchConn.Database, appCfg); err != nil {
				log.Fatal(err)
			}
			if i < appCfg.Iterations && intervalDuration > 0 {
				log.Printf("Waiting %s before next iteration...", appCfg.IntervalDelay)
				time.Sleep(intervalDuration)
			}
		}
		return
	}

	// -----------------------------------------------------------------------
	// EXECUTION BRANCH 2: STANDARD WORKLOAD
	// -----------------------------------------------------------------------
	collectionsCfg, err := config.LoadCollections(appCfg.CollectionsPath, appCfg.DefaultWorkload)
	if err != nil {
		log.Fatal(err)
	}

	if len(collectionsCfg.Collections) == 0 {
		log.Fatal("No collections found")
	}

	queriesCfg, err := config.LoadQueries(appCfg.QueriesPath, appCfg.DefaultWorkload)
	if err != nil {
		log.Fatal(err)
	}

	if err := config.ValidateCollectionDefinitions(collectionsCfg.Collections); err != nil {
		log.Fatal(err)
	}

	if err := config.NormalizeAndValidateQueries(queriesCfg.Queries); err != nil {
		log.Fatal(err)
	}
	boundQueries, err := config.ValidateAndBindQueriesToCollections(queriesCfg.Queries, collectionsCfg.Collections)
	if err != nil {
		log.Fatal(err)
	}
	queriesCfg.Queries = boundQueries

	var ddlDefs []config.DDLDefinition
	if appCfg.DDLEnabled() {
		ddlDefs, err = config.LoadDDL(appCfg.DDLWorkload.DDLPath)
		if err != nil {
			log.Fatal(err)
		}
		warnings, err := config.ValidateDDLDefinitions(ddlDefs, collectionsCfg.Collections)
		if err != nil {
			log.Fatal(err)
		}
		for _, w := range warnings {
			logger.Info("[DDL] Warning: %s", w)
		}
	}
	// A replay repeats the DDL its recording holds, in timed mode only.
	replayDDL, err := mongo.CheckReplayDDL(appCfg)
	if err != nil {
		log.Fatal(err)
	}
	recoverRenames := appCfg.DDLWorkload != nil && appCfg.DDLWorkload.RecoverRenames
	leftoverDefs := ddlDefs
	if len(replayDDL) > 0 {
		leftoverDefs = replayDDL
	}

	dbName := collectionsCfg.Collections[0].DatabaseName
	stats.PrintConfiguration(appCfg, collectionsCfg.Collections, version)

	if multitarget.Enabled(appCfg) {
		mtCtx := ctx
		if len(ddlDefs) > 0 {
			mtCtx = mongo.WithDDLWorkload(ctx, ddlDefs)
		}
		os.Exit(runMultiTarget(mtCtx, appCfg, dbName, collectionsCfg.Collections, queriesCfg.Queries, os.Stdout, nil))
	}

	conn, err := db.Connect(ctx, appCfg, dbName)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Disconnect(ctx)

	if len(leftoverDefs) > 0 {
		if err := mongo.CheckDDLLeftovers(ctx, conn.Database.Client(), leftoverDefs, recoverRenames); err != nil {
			log.Fatal(err)
		}
	}

	initStart := time.Now()
	log.Printf("[Lifecycle] Phase=initializing: preparing collections, indexes, sharding setup, and optional seed data")
	log.Printf("[Lifecycle] Init Step 1/3: preparing collections")
	if err := mongo.CreateCollectionsFromConfig(ctx, conn.Database, collectionsCfg, appCfg.DropCollections); err != nil {
		log.Fatal(err)
	}
	totalIndexes := 0
	for _, col := range collectionsCfg.Collections {
		totalIndexes += len(col.Indexes)
	}
	log.Printf("[Lifecycle] Init Step 2/3: creating indexes (declared indexes=%d)", totalIndexes)
	if err := mongo.CreateIndexesFromConfig(ctx, conn.Database, collectionsCfg); err != nil {
		log.Fatal(err)
	}

	log.Printf("[Lifecycle] Init Step 3/3: optional seed (skip_seed=%v, documents_count=%d)", appCfg.SkipSeed, appCfg.DocumentsCount)
	if !appCfg.SkipSeed && config.SeedTotal(collectionsCfg.Collections, appCfg.DocumentsCount) > 0 {
		for _, col := range collectionsCfg.Collections {
			if err := mongo.InsertRandomDocuments(ctx, conn.Database, col, col.SeedCount(appCfg.DocumentsCount), appCfg); err != nil {
				log.Fatal(err)
			}
		}
	}
	initDuration := time.Since(initStart)
	log.Printf("[Lifecycle] Initialization completed in %s", initDuration.Round(10*time.Millisecond))
	log.Printf("[Lifecycle] Phase=running: execution timers now track query workload only")

	intervalDuration, _ := time.ParseDuration(appCfg.IntervalDelay)
	iterations := config.RunIterations(appCfg)
	runCtx, finishRecording := mongo.WithWorkloadRecordingSession(ctx)
	defer finishRecording()
	if len(ddlDefs) > 0 {
		runCtx = mongo.WithDDLWorkload(runCtx, ddlDefs)
	}
	for i := 1; i <= iterations; i++ {
		iterStart := time.Now()
		log.Printf("Starting Standard Workload iteration %d of %d", i, iterations)
		if err := mongo.RunWorkload(runCtx, conn.Database, collectionsCfg.Collections, queriesCfg.Queries, appCfg); err != nil {
			finishRecording()
			log.Fatal(err)
		}
		log.Printf("[Lifecycle] Iteration %d execution duration: %s", i, time.Since(iterStart).Round(10*time.Millisecond))
		if i < iterations && intervalDuration > 0 {
			log.Printf("Waiting %s before next iteration...", appCfg.IntervalDelay)
			time.Sleep(intervalDuration)
		}
	}
}

// promptCredentials asks only for what a URI without credentials needs (a
// URI with a username and password needs neither prompt), and only when a
// terminal can answer: a scripted run connects without them instead of
// waiting for input.
func promptCredentials(cfg *config.AppConfig, interactive bool, in io.Reader, out io.Writer, readPassword func() ([]byte, error)) {
	needUser, needPassword := config.SeparateCredentialsNeeded(cfg)
	needUser = needUser && cfg.ConnectionParams.Username == ""
	needPassword = needPassword && cfg.ConnectionParams.Password == ""
	if !interactive {
		if needUser {
			logger.Info("Credentials: no username in the URI or settings and no terminal to ask; connecting without authentication (set PLGM_USERNAME and PLGM_PASSWORD to authenticate)")
		} else if needPassword {
			logger.Info("Credentials: no password for user '%s' and no terminal to ask; set PLGM_PASSWORD", cfg.ConnectionParams.Username)
		}
		return
	}
	if needUser {
		fmt.Fprint(out, "Enter MongoDB Username: ")
		var inputUser string
		fmt.Fscanln(in, &inputUser)
		cfg.ConnectionParams.Username = inputUser
	}
	if needPassword && cfg.ConnectionParams.Username != "" {
		fmt.Fprintf(out, "Enter Password for user '%s': ", cfg.ConnectionParams.Username)
		bytePassword, _ := readPassword()
		cfg.ConnectionParams.Password = string(bytePassword)
		fmt.Fprintln(out)
	}
}

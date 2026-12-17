You are working in the Go repo percona-load-generator-mongodb (PLGM). Read AGENTS.md,
.cursor/rules/qa-workflow.mdc, and PROJECT_STATUS.md first and follow them: inspect existing
patterns before editing, smallest complete change, meaningful tests, no commits/pushes.

Run ONLY the phase(s) named in the request (e.g. "Run DDL PHASE 1"). Do not start any other
phase. Before starting, read the STATUS section at the end of this file:
- If a phase listed as a prerequisite is not DONE, stop and say so.
- If the requested phase is IN PROGRESS, resume from its "Next step" note instead of restarting.
At the end of the phase, run `make check` and `make test-ui` (plus `make test-race` when the
phase touches internal/mongo/runner.go or internal/stats collector code) and fix failures.
Then update the STATUS section and PROJECT_HISTORY_ARCHIVE.md, and stop.
Order: PHASE 1, PHASE 2, PHASE 3, PHASE 4.

The feature is OPT-IN (`ddl_workload.enabled: false` by default). Without it, behavior, API
output, stored files, and per-operation cost stay unchanged (prove this with the existing
fixtures and golden tests; no rename gate or name lookup cost when disabled).

==========================================================================================
FEATURE: DDL during the workload
==========================================================================================
Goal: users provide a DDL definition file (like collection and query definition files). Its
statements run DURING the timed workload, on their own schedule, while the workers keep
running. The point is to measure what DDL does to normal traffic.

Product decisions (agreed; do not change without asking):
1. DDL runs on its own scheduler goroutine started by RunWorkload, never as a share of the
   worker operation mix (`selectOperation`). Workers' CRUD percentages are unchanged.
2. Its own config section `ddl_workload` with `PLGM_DDL_*` env overrides.
3. DDL file format: a JSON array, like query definitions. Fixed list of allowed operations.
4. Destructive DDL that would break the workload is refused when the file loads:
   dropCollection of a workload collection, dropDatabase, renameCollection with
   `dropTarget: true`, cross-database rename, dropping indexes from the collection
   definitions or the shard-key index. No arbitrary runCommand.
5. dropCollection IS allowed for temporary collections the DDL workload created itself in the
   same run (via `revert` or cleanup).
6. renameCollection of workload collections IS allowed. The running workload follows the new
   name automatically (logical name -> current name map).
7. Default `rename_mode: coordinated`: traffic to the renamed collection pauses briefly while
   the rename runs; no errors, no stray collections. `live` is the opt-in alternative.
8. Cleanup at the end of the run (default on) renames every renamed collection back to its
   original name and removes objects the DDL workload created.
9. Stats stay under the logical collection name so trends and Compare Runs stay comparable.

------------------------------------------------------------------------------------------
Config (config.yaml, AppConfig.DDLWorkload)
------------------------------------------------------------------------------------------
ddl_workload:
  enabled: false
  ddl_path: "resources/ddl"     # file or directory, like queries_path. PLGM_DDL_PATH
  schedule: interval            # interval | count (count runs spread evenly over duration)
  interval: "60s"               # time between statement starts
  jitter: "0s"                  # uniform 0..jitter added to each interval
  count: 0                      # schedule: count
  start_after: "30s"            # warm-up so there is a baseline
  stop_before: "30s"            # no new DDL in the last part of the run
  order: sequential             # sequential | random (weighted by `weight`)
  max_concurrent: 1             # DDL statements running at the same time
  timeout: "30m"                # per statement; separate from op_timeout_ms
  on_error: continue            # continue | stop (stop ends the run with an error)
  at_end: wait                  # wait | abandon (in-flight DDL when the run ends)
  rename_mode: coordinated      # coordinated | live
  cleanup: true                 # rename back, drop created indexes/collections/views
  recover_renames: false        # at setup, rename back leftovers of a crashed run

Validation: durations parse; interval > 0 for interval; count > 0 for count;
start_after + stop_before < duration (duration must be > 0); max_concurrent >= 1. Not yet
combined with replay, deterministic traffic, recording, workload_replay_targets, raw injector.
(As implemented: unknown keys in the DDL FILE are refused; config.yaml keys are not strict,
like every other section.)

------------------------------------------------------------------------------------------
DDL definition file
------------------------------------------------------------------------------------------
[
  {"label":"build route idx","database":"airline","collection":"flights",
   "operation":"createIndex","keys":{"origin":1,"gate":1},"options":{"name":"ddl_route"},
   "weight":2,"revert":{"after":"2m"}},
  {"label":"drop route idx","database":"airline","collection":"flights",
   "operation":"dropIndex","name":"ddl_route"},
  {"label":"relax validation","database":"airline","collection":"flights",
   "operation":"collMod","options":{"validationLevel":"moderate"}},
  {"label":"temp coll","database":"airline","collection":"tmp_<seq>",
   "operation":"createCollection","revert":{"after":"1m"}},
  {"label":"swap flights","database":"airline","collection":"flights",
   "operation":"renameCollection","to":"flights_<seq>","revert":{"after":"2m"}}
]

Fields: database, collection (always the LOGICAL name for workload collections), operation,
label, weight, keys/name/options (per operation), to (rename), revert {after} (undo after a
delay: createIndex -> dropIndex, createCollection/createView -> drop, rename -> rename back,
collMod -> not supported, refused). `<seq>` = per-run counter so repeats get unique names.

Allowed operations and load-time rules:
| operation        | rule |
|------------------|------|
| createIndex      | allowed |
| dropIndex        | allowed, except indexes from collection definitions and the shard-key index |
| createCollection | allowed; the name must not be a workload collection |
| createView       | allowed; warn if its source is a collection that can be renamed |
| collMod          | allowed; warn on a strict validator (generated inserts may fail) |
| renameCollection | allowed: same database, dropTarget false, target not a workload collection and not existing; refused for time-series, and for sharded collections on servers < 5.0 (checked at run start) |
| dropCollection   | allowed ONLY for collections created by this DDL workload (createCollection entries / `<seq>` names it owns); refused otherwise |
| anything else    | refused (dropDatabase, raw commands, ...) |
Runtime guard too: dropCollection checks the name against the set of collections created by
the DDL workload in this run, not just the file.

------------------------------------------------------------------------------------------
Renames: logical -> current name map
------------------------------------------------------------------------------------------
- New `nsMap` (internal/mongo): logical "db.coll" -> current name, read with an atomic load.
  Built only when DDL is enabled and the file has a renameCollection; otherwise nil and
  handle code is unchanged.
- Every handle built for a workload operation resolves through it: getCollectionHandle
  (runner.go), executeQueryOnce, transaction inner ops, workload_targets.go, fast find/insert.
- Unchanged and keyed by the logical name: query matching (queryMatchesCollection), record
  pools, sequence/key ranges, insert caches, stats, insights shapes.
- Aggregation stages naming another collection ($lookup, $graphLookup, $unionWith, $out,
  $merge) get the current name at run time.
- coordinated (default): per renamed collection a gate (RWMutex). Workers hold the read lock
  for one operation on that collection (transactions: for the whole transaction, taking
  gates in a fixed order). The rename takes the write lock (drains in-flight ops), runs
  renameCollection, updates the map, releases. Wait time is measured as `rename_wait`.
- live: no gate. Map updated right after the command returns. Errors in the window are
  counted as rename-window errors. Collections implicitly created under the old name are
  detected (listCollections after each rename and at the end), reported, and dropped at
  cleanup only if they did not exist before the run.

------------------------------------------------------------------------------------------
Start and end of a run
------------------------------------------------------------------------------------------
- Setup: if a workload collection is missing and a collection named like a DDL rename target
  (`<name>_<n>` from the file's `to` pattern) exists, stop with a clear message; with
  recover_renames: true rename it back first.
- End of EACH ITERATION (as implemented; the next iteration's setup needs the original
  names): wait for/abandon in-flight DDL per at_end (renames are never abandoned); run pending
  reverts now; ALWAYS rename every renamed collection back; with cleanup: true drop the
  collections/views (first) and indexes the DDL workload created; cleanup: false keeps those
  and lists them. Runs also when the run is stopped or fails.

------------------------------------------------------------------------------------------
Metrics and reporting
------------------------------------------------------------------------------------------
- Each DDL: label, operation, namespace, start, duration, ok/error code, rename from -> to.
- Collector: DDL tracked as `ddl:<operation>`, excluded from CRUD throughput and the mix.
- CLI summary: DDL table (count, ok, errors, p50/max per label), names over time, rename_wait,
  cleanup result.
- Later phases: dashboard markers, report section comparing CRUD p95/p99 during DDL windows
  vs the rest of the run, recording/replay of DDL.

==========================================================================================
PHASES
==========================================================================================
PHASE 1 - Engine and CLI
- internal/config: DDLWorkloadConfig in AppConfig, defaults, env overrides, validation;
  `LoadDDL(path)` (file/dir, embedded fallback like LoadQueries) with the load-time rules.
- internal/mongo: scheduler goroutine in RunWorkload (interval/count, jitter, start_after,
  stop_before, order, max_concurrent, timeout, on_error, at_end); `executeDDL` in
  workload_exec.go (single execution path); nsMap + coordinated gate; revert queue;
  created-objects registry; cleanup; setup leftover detection/recovery.
- cmd/plgm: load the DDL file when enabled; summary output.
- config.yaml commented section; resources/ddl/default.json example (non-destructive).
- docs/ddl-workloads.md, docs/configuration-reference.md, CHANGELOG entry.
- Tests: config defaults/env/validation; every refuse rule; scheduler timing with a fake
  clock; nsMap resolution incl. $lookup rewrite; gate drains in-flight ops (race test);
  dropCollection runtime guard; cleanup renames back after stop/failure; disabled = golden
  output unchanged. Integration (mongod replica set): createIndex/dropIndex during a run,
  rename + rename back with traffic, no stray collection, data count preserved.
PHASE 2 - live rename mode and Web UI
- rename_mode live + stray-collection detection; Web UI "Schema changes (DDL)" card
  (enable, file/library, schedule settings, rename mode, cleanup), definition library entry,
  stored-run config, Completed Runs shows the DDL settings; uitest coverage.
PHASE 3 - Analysis
- Dashboard markers per DDL; HTML report / Download Summary DDL section; during-vs-outside
  DDL latency comparison.
PHASE 3B - Recording and replay of DDL (split from PHASE 3)
- Recording entries for DDL and renames; replay repeats them.
- DECIDED (user, 2026-12-17): DDL replays only in timed replay mode, at its recorded offset,
  among the same operations. A per_worker replay of a recording with DDL is refused with a
  clear message (CLI and Web UI); the Web UI explains this next to Replay Mode when the chosen
  recording holds DDL. Per_worker support may come later as an opt-in.
PHASE 4 - Multi-target and oplog
- One nsMap and scheduler per server on multi-target runs; `plgm oplog import` can write a
  DDL file from the oplog's DDL (refused operations listed, not written).

==========================================================================================
STATUS (update at the end of every phase; do not delete history)
==========================================================================================
| Phase | Prereqs | State       | Date | Verification | Notes / Next step |
|-------|---------|-------------|------|--------------|-------------------|
| 1     | none    | DONE        | 2026-12-17 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (213/213); `make test-integration` PASS against a temporary single-node replica set (mongod 8.0.4, port 27961; mongos and multi-target tests skip); new `TestDDLWorkloadIntegration` (index build/drop, temp collections, renames + reverts under traffic: only `flights` left, no stray collection) and `TestCheckDDLLeftoversIntegration`; mutation check (workers ignoring the name map) fails the integration test; CLI smoke run of the built binary with `resources/ddl/default.json` (shortened reverts) | `internal/config/ddl.go` (section, env, validation, `LoadDDL` without embedded fallback, load-time rules), `internal/mongo/ddl.go` (scheduler, name map + per-collection gates, reverts sharing `max_concurrent` slots, cleanup, `CheckDDLLeftovers`), `executeDDLCommand`/`executeGated` in workload_exec.go, `stats.DDLEvent` + CLI summary section, CLI passes defs via `mongo.WithDDLWorkload` (Web UI runs ignore DDL and log that). Renamed collections skip the fast path. Docs `docs/ddl-workloads.md`, CHANGELOG v7.6.0 (not tagged). Next: PHASE 2. |
| 2     | 1       | DONE        | 2026-12-17 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (218/218, new `ddl_workload.test.mjs`); `make test-integration` PASS against a temporary single-node replica set (mongod 8.0.4, port 27962; mongos and multi-target tests skip), incl. new `TestDDLWorkloadLiveIntegration` (strays created and dropped, only `flights` left) | Live mode in `internal/mongo/ddl.go` (no gates, `oldNames`, `dropStray`, `strays()`); `config.CheckDDLSyntax`; `definitions.KindDDL`; `internal/webui/ddl.go` (`applyDDLForm`, `loadRunDDL`, `DDLRunSummary`), handleStartRun wiring (validation 400, leftover check before setup, `WithDDLWorkload`); index.html card, Completed Runs line, Compare Runs row. The card checkbox overrides config.yaml (unchecked = no DDL). Next: PHASE 3. |
| 3     | 1       | DONE        | 2026-12-17 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (221/221); `make test-integration` PASS (temporary mongod 8.0.4 RS, port 27963; latency split + marker asserted); CLI smoke run; Web UI end-to-end run over the API (stats, markers, live + stored report) | Markers via `NoteChartEvent`; `stats.ddlLatency` (overlap-based during/outside split, busy time), `stats.DDLStatementRows`; CLI "LATENCY DURING DDL"; `/api/stats` + stored dashboards `ddl`; `report.DDLSection`; dashboard card; Download Summary `ddl`. Recording/replay moved to PHASE 3B. |
| 3B    | 3       | DONE        | 2026-12-17 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (224/224); `make test-integration` PASS (temporary mongod 8.0.4 RS, port 27964) incl. new `TestDDLRecordAndTimedReplayIntegration` (mutation: replay ops not following renames fails it); CLI smoke: record with DDL (format /2, 4 ddl lines), per_worker replay refused with the message, timed replay ran the 4 statements on the recorded clock, commands hash match, only `flights` left | Header `ddl` block + `ddl` lines (format /2 only with DDL), `Recorder.RecordDDL`, readers accept /1 and /2; `ddlRuntime.runPlan` (fixed plan) + `recordStart`; `mongo.CheckReplayDDL`/`RecordingDDL`; replay: one runtime per recorded iteration, `executeGated` for replayed ops; CLI + Web UI refuse per_worker before setup and run the leftover check on the renames in the recording; Web UI: recording list flag, Replay Mode tip, Use Timed, launch check; Record mode allows DDL. |
| 4     | 1       | DONE        | 2026-12-17 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (225/225); `make test-integration` PASS with three temporary mongod 8.0.4 replica sets (ports 27965-27967, so the multi-target tests ran) incl. new `TestMultiTargetDDLReplayIntegration` (concurrent timed replay on two targets: every statement on both, 0 failed ops, only `users` left); CLI smoke: `oplog import --ddl` on the fixture, then a 30s run ran the 6 statements in oplog order and cleanup restored the start state | Multi-target: `Plan.DDL` from `mongo.CheckReplayDDL`, `Deps.CheckDDLLeftovers` per target before Prepare (a target with leftovers fails, others run); the several-targets refusals are gone (CLI, Web UI launch check); each target already gets its own runtime in `runWorkloadReplay`. Oplog: `oplogimport.Options.DDL`, `internal/oplogimport/ddl.go` (log of selected schema changes, max 1000; conversion with the no-values rule of the import; each statement checked with `ValidateDDLDefinitions` against the collections and the statements before it; refusals listed), indexes the oplog builds move from collections.json to ddl.json; `plgm oplog import --ddl` writes ddl.json + `ddl_workload` (count = statements, sequential, 10s/10s). Not done: Web UI oplog import does not write a DDL file; DDL with deterministic traffic stays refused. |
| 4B    | 4       | DONE        | 2026-12-17 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (226/226); `make test-integration` PASS with three temporary mongod 8.0.4 RS (ports 27965-27967) incl. new `TestMultiTargetDeterministicDDLIntegration`; on the user's two-shard MongoDB 8.0.26 EKS lab cluster (port-forward, plgm_it_* DBs only): all DDL integration tests incl. new `TestDDLWorkloadShardedIntegration` (hashed shard key kept across renames, coordinated + live) PASS, multi-target DDL replay and deterministic DDL with B = sharded PASS, CLI oplog workload with --ddl PASS, Web UI oplog workload with its DDL over the API PASS (6 statements, 0 errors, start state restored) | Web UI oplog import: `ddl` option saves "<name> (DDL)" to the library, applied to the DDL card when the workload is chosen; any DDL file works with an oplog workload. Deterministic + DDL allowed (also several servers, seeded schedule per target, leftover check per target); fix: deterministic workers now go through `executeGated` and skip the fast path for renamed collections (before, reverts failed with NamespaceExists and renamed copies were left). Integration tests now disconnect after their database drop (they left plgm_it_* DBs). Not caused by this work, seen on EKS: fixed 3s budget tests fail over the port-forward; explain confidence medium on sharded. Follow-up: sample DDL files per collection file in `resources/ddl/samples` (tested by `TestDDLSamplesMatchTheirCollectionFiles`, each run on a local RS), docs screenshots. |

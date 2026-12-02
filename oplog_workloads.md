You are working in the Go repo percona-load-generator-mongodb (PLGM). Read AGENTS.md,
.cursor/rules/qa-workflow.mdc, and PROJECT_STATUS.md first and follow them: inspect existing
patterns before editing, smallest complete change, meaningful tests, no commits/pushes.

Run ONLY the phase(s) named in the request (e.g. "Run OPLOG PHASE 2"). Do not start any other
phase. Before starting, read the STATUS section at the end of this file:
- If a phase listed as a prerequisite is not DONE, stop and say so.
- If the requested phase is IN PROGRESS, resume from its "Next step" note instead of restarting.
At the end of the phase, run `make check` and `make test-ui` (plus `make test-race` when the
phase touches internal/mongo/runner.go or internal/stats collector code) and fix failures.
Then update the STATUS section and PROJECT_HISTORY_ARCHIVE.md, and stop.
Order: PHASE 1, PHASE 1B, PHASE 2, PHASE 3, PHASE 4.

The feature is OPT-IN. Without an oplog workload, behavior, API output, and stored files stay
unchanged (prove this with the existing fixtures and golden tests).

==========================================================================================
FEATURE: Oplog workloads
==========================================================================================
Goal: an oplog workload is a normal PLGM workload. The ONLY difference from a custom workload
is where the collection and query definitions come from: PLGM derives them from an uploaded
oplog instead of the user writing definition files. Seeding, workers, duration, operation
mix, transactions, dashboards, reports, trends, and Completed Runs all work exactly as they do
for every other workload.

Product decisions (agreed; do not change without asking):
1. Same engine as every other workload. No recording, no per-operation replay, no oplog data
   held in memory. The oplog is streamed once to derive definitions, then discarded.
2. The user picks the namespaces. Only operations on those namespaces become definitions.
3. Database and collection names are kept exactly as in the oplog. Never renamed; no option.
4. No customer values are stored. Definitions hold field names, types, generators, and
   placeholders (`<int>`, `<string>`, ...), never literal values from the oplog.
5. DDL is never run as part of the workload. Index definitions found in the oplog go into the
   collection definitions (created when collections are created, as today). The UI shows
   clearly which DDL was not used.
6. Runs go as fast as possible (no rate limit), like any workload with rate limiting off.
7. Transactions in the oplog become transactions in the workload (`use_transactions`,
   `transaction_percent`, `max_transaction_ops` derived from the oplog).
8. Seed only as many documents per collection as the oplog touched.
9. Available from the CLI and from a dedicated task in the Web UI.

Consequence to state in the docs: operations run in the derived mix, not in the oplog's exact
order, and target documents chosen the normal way (record pool / access pattern).

Current code to reuse (verify before editing):
- internal/schemainfer: derives collections, operation patterns, a suggested mix, and
  candidate `config.QueryDefinition`s from query logs. `Infer` reads the whole input as one
  string (64 MiB cap in the Web UI handler, server.go ~2440). `ForEachEntry` streams JSON
  entries. No BSON support.
- internal/config: `CollectionDefinition` (fields, indexes, shardConfig), `QueryDefinition`
  (operation, filter, update, upsert; no per-query weight), operation percents,
  `documents_count` (one value for all collections), transaction settings.
- internal/definitions FileStore: saved query/collection definitions used by the Web UI
  custom workload selectors.
- internal/mongo/recordpool.go: update/delete filters target seeded documents.
- index.html task cards (`.mode-card`, `data-mode`, `selectMode`), settings card map
  (`[title, modes, tier, group]` near line 10880), "Schema Inference from Query Logs" card.
- docs/web-ui-design-system.md.

==========================================================================================
PHASE 1: Oplog analysis (`internal/oplogimport`)
==========================================================================================
Prereqs: none.

Reader (streaming, bounded memory regardless of oplog size):
- Detect format from the first bytes: BSON (`mongodump -d local -c oplog.rs`), NDJSON,
  JSON array, canonical/relaxed Extended JSON (`bsondump`, `mongoexport`); plain, gzip, zstd
  (`workloadrec.Decompress`). Several files (one per shard) are read one after another;
  order between them does not matter because only aggregates are kept.
- Memory holds aggregates only: per namespace counters, per shape counters, per field
  statistics, and a HyperLogLog (fixed size) for distinct documents touched. Never a list of
  documents, `_id`s, or values. Uploads stream to a 0600 temp file, deleted after use.

Scan (all namespaces): inserts, updates, deletes, transactions, DDL by command, time span.
Used for the namespace picker. Skipped and counted: `fromMigrate`, `n` no-ops, internal
namespaces (admin, config, local, `system.*`), retryable-write image entries.

Analyze (selected namespaces only) -> definitions:
| Oplog | Becomes |
|---|---|
| `i` | field statistics for the collection definition; counts toward `insert_percent`; one `insert` query definition per namespace |
| `u` (`$v:1` operators, `$v:2` diff incl. nested and `a.N` paths) | one `updateOne` + one `updateMany` definition per distinct set of `$set`/`$unset` paths (array indexes as `0`), filter `{_id: "<generated>"}` (plus shard key fields when present in `o2`), `$set` values `"<generated>"` |
| `u` replacement | `update` with replacement document of placeholders |
| `d` | one `deleteOne` + one `deleteMany` definition per filter shape, filter `{_id: "<generated>"}` |
| `c` applyOps / `partialTxn` chains (committed only) | inner ops counted as above; transaction count, ops per transaction -> transaction settings |
| `c` createIndexes | index definition on the collection definition |
| other `c` DDL | not used; counted by command for the UI |

Collection definitions (one per selected namespace, names unchanged):
- Fields from inserts and update paths: type mix -> dominant type; strings get a provider
  matched from the field name where one fits (`email`, `first_name`, `city`, ...), otherwise
  a random string of the observed length range; numbers get min/max rounded to their order of
  magnitude; dates relative to now; arrays with observed length range; sub-documents nested.
- Low-cardinality fields (<= 50 distinct values) get a generated `enum` of the same size
  (`value_1` ... `value_n`), never the real values.
- `_id` type from the oplog (ObjectId, int, long, string, UUID).
- Indexes from createIndexes entries, plus optional user input (PHASE 2/3): `getIndexes()`
  JSON, or a read-only `listIndexes` on a source connection (never reads documents).
  Partial filter values become placeholders of the same type.
- Optional new field `documentsCount` = distinct documents the oplog touched (HyperLogLog).

Settings derived (written as a suggested settings block, applied when the workload is chosen):
- insert/update/delete percents from counts (`find_percent` and `aggregate_percent` 0: an
  oplog has no reads).
- `use_transactions`, `transaction_percent`, `max_transaction_ops` from applyOps.
- `drop_collections: true`, seeding on (so the counts above are created every run).

Config extensions needed (both optional; absent = current behavior, proven by tests):
- `CollectionDefinition.documentsCount`: per-collection seed count; falls back to
  `documents_count`.
- `QueryDefinition.weight`: relative frequency within its operation type, so the most common
  update shape runs most often; absent = current selection (verify how queries of one
  operation type are chosen today and keep that as the default).

`"<generated>"` (built in PHASE 1, `config.GeneratedValue`): in a filter it takes the existing
record's value at that path (any type) or generates one from the collection definition; in an
update it generates from the definition. Updates were sent literally before, and existing typed
placeholders (`<long>`, `<objectid>`, ...) must keep producing what they produce today (golden
test), so a new token was needed. Each shape gets both a one- and a many-document query because
the engine splits updates/deletes 90/10 into updateOne/updateMany and would otherwise send
generated fallback queries for the 10%.

Limits: at most 50 query shapes per namespace (most frequent kept, the rest counted and
reported).

Tests (fixtures in internal/oplogimport/testdata, generated from a real mongod):
- Format detection: BSON, NDJSON, array, canonical ExtJSON; gzip/zstd; several files.
- Each row of the table, `$v:2` nested/array diffs, partialTxn commit and abort, fromMigrate,
  internal namespaces, namespace filter (`db.coll`, `db.*`).
- No customer values: fixture documents contain unique canary strings, numbers, `_id`s, and
  enum values; the test fails if any appears in the definitions, report, or logs.
- Names: database, collection, and field names in the output equal the oplog's exactly.
- Memory: analyzing a large generated oplog stays under a fixed heap ceiling (benchmark).
- Derived mix, transaction settings, and documentsCount match the fixture's known counts.
- Config: `documentsCount` and `weight` absent -> existing golden tests unchanged.

==========================================================================================
PHASE 1B: Per-collection weight and mix
==========================================================================================
Prereqs: 1. Decided 2026-11-24 (user: yes to both engine fixes).

Problem: the runner picks the collection uniformly for every operation and draws the
operation type from one global mix, so several namespaces with different volume or mix do not
keep their oplog shares, and a collection gets updates/deletes it never had (generated
fallback queries). Inside a transaction, operations come from the global mix and the
`transaction` share becomes finds.

Requirements (both optional; absent = current behavior, proven by the golden tests):
- `CollectionDefinition.weight` (int >= 0): relative chance the collection is picked. None set
  = every collection equally likely, with the same single random draw as today. Some set = a
  missing weight counts as 1.
- `CollectionDefinition.operationMix` ({insert, update, delete, find, aggregate}, each >= 0,
  sum 100): the operation type of an operation on that collection. The run's global mix still
  decides whether an operation is a transaction (`transaction_percent`); otherwise the type is
  drawn again from the collection's mix. Inside a transaction, a collection with a mix draws
  from it, so no find is added.
- Same selection in the standard runner and the deterministic runner (main loop and
  transactions).
- Oplog analysis sets `weight` = the namespace's inserts + updates + deletes and
  `operationMix` = its own insert/update/delete split.

Tests: unchanged draws without the fields (golden tests); weighted collection picks;
per-collection mix never yields `transaction` or an operation the mix excludes; validation of
negative weights and mixes not summing to 100; fixture weights and mixes.

==========================================================================================
PHASE 2: CLI
==========================================================================================
Prereqs: 1, 1B.
- `plgm oplog scan FILE...`: namespace table (namespace, inserts, updates, deletes,
  transactions, DDL not used, span), `--json`. Writes nothing.
- `plgm oplog import FILE... --namespaces app.orders,app.* --out DIR`
  `[--indexes FILE.json] [--source-uri URI]`
  Writes `DIR/collections.json`, `DIR/queries.json`, `DIR/settings.yaml` (the derived settings)
  and prints the report: namespaces, query shapes, mix, transactions, documents to seed,
  indexes and their source, DDL not used, skipped entries, "No customer values are stored".
  Refuses to overwrite a directory that holds other files.
- Run it like any custom workload:
  `PLGM_URI=... plgm --config DIR/settings.yaml` (there is no --uri flag; settings point `collections_path` and
  `queries_path` at the generated files). The user can edit any setting or definition.
- Recommended for customer data: run `plgm oplog import` where the data lives and share the
  output directory; the oplog never leaves their systems.

Tests: cmd/plgm/oplog_test.go: scan output, unknown namespace error lists available ones,
overwrite refusal, `--source-uri` uses only listIndexes (fake client), the generated
settings run through config load without changes.

==========================================================================================
PHASE 3: Web UI
==========================================================================================
Prereqs: 1, 2.

Follow docs/web-ui-design-system.md: existing tokens and components, one primary action per
area, no new colors or libraries.

Start page:
- New task card `data-mode="oplog"`: **Run oplog workload**, "Build a workload from the
  writes in an oplog and run it against your server."
- The six task cards form the 3x2 grid (2x3 under 960px, 1x6 under 640px); "Open completed
  runs" becomes a full-width slim row under the grid. Compact switcher: 6 columns.

Oplog task settings. Basic tier, in order:
1. **Connection** (existing card).
2. **Oplog Source**: segmented control "Import an oplog" | "Use a saved oplog workload".
   - Import: file input (multiple; `.bson`, `.json`, `.ndjson`, `.gz`, `.zst`), **Scan**
     (secondary), progress line (`role="status"`).
   - Namespace table (`.run-history-table`): checkbox, Namespace, Inserts, Updates, Deletes,
     Transactions, DDL not used. Select all/none, filter box. Summary line
     "3 of 12 namespaces · 1,204,330 operations".
   - **Create workload** (primary): saves the definitions in the definitions store (named
     after the oplog file and date, editable) and selects them.
   - Saved: selector of saved oplog workloads (name, namespaces, created).
3. **Workload Summary** (read-only once a workload is selected):
   - Collections: name, documents seeded, indexes.
   - Queries: label, operation, share of its type (link opens the definition, existing viewer).
   - Mix: insert/update/delete %, transactions %.
   - "Not used from the oplog": `.status-chip` "DDL not used" with counts by command
     (`drop 2 · renameCollection 1 · collMod 4`) and help: "Schema changes in the oplog
     are not run. Indexes from the oplog are created with the collections."
   - "Data handling": "No customer values are stored. Field names, types, and query shapes
     come from the oplog; values are generated."
4. Existing **Run** settings (duration, workers/concurrency) exactly as for custom workloads.
- Advanced and Expert tiers show the same cards as a custom workload (operation mix,
  transactions, seeding, insights, explain, reports), pre-filled from the oplog, plus an
  "Index definitions" upload (getIndexes JSON) in the Oplog Source card.
- Launch bar summary: "Oplog workload · 3 collections · 9 queries · inserts 40% · updates 55%
  · deletes 5%".

Runs, dashboards, reports, Completed Runs, trends: unchanged engine; run type shows
"Oplog workload" and the report names the source oplog file and selected namespaces.

API (internal/webui/oplog_workload.go):
- `POST /api/oplog/scan` (multipart streamed to a 0600 temp file under a token; deleted after
  create, after 1 hour, or on UI shutdown) -> namespace table.
- `POST /api/oplog/workloads` (token, namespaces, optional index definitions) -> report,
  definitions saved in the definitions store.
- `GET /api/oplog/workloads` (saved list).

Tests (`internal/webui/uitest/oplog_workload.test.mjs` + Go handler tests):
- Start page: 6 cards, history row, all three widths, keyboard radiogroup.
- Oplog task shows only its cards; other tasks unchanged; switching restores values.
- Scan -> select -> create -> summary with a fixture; DDL chip counts; names unchanged.
- No workload selected -> field error on Oplog Source.
- Large upload is streamed (handler test with a body larger than the multipart memory limit).
- Existing UI tests pass unchanged.

==========================================================================================
PHASE 4: Integration, docs, finish
==========================================================================================
Prereqs: 1-3.
- Integration (single-node replica set): run a custom workload with inserts, updates (nested
  and array paths), deletes, and transactions; `mongodump` the oplog; import; run the oplog
  workload on a fresh database: no errors, mix within 2 points of the source, transactions
  run, indexes exist, canary values absent from the generated definitions.
- docs/oplog-workloads.md (Web UI steps, CLI, exporting an oplog with `mongodump -d local -c
  oplog.rs` and a `--query` time window, per shard for sharded clusters), README index entry,
  TESTING.md feature map, config.yaml, CHANGELOG.
- Limitations: an oplog holds writes only (no reads); every update/delete filters on `_id`
  (plus shard key); `$inc`/`$push` appear as `$set` of the result; operations follow the
  derived mix, not the oplog's exact order; seeded collections hold only the documents the
  oplog touched, so they are smaller than production and fit in cache more easily; generated
  values match types and ranges, not content.

==========================================================================================
Engine limits found in PHASE 1
==========================================================================================
- Collection share/mix and finds inside transactions: fixed by PHASE 1B.
- `executeQueryOnce` (run each query once) does not resolve `"<generated>"` in updates.

==========================================================================================
STATUS (update at the end of every phase; do not delete history)
==========================================================================================
| Phase | Prereqs | State       | Date | Verification | Notes / Next step |
|-------|---------|-------------|------|--------------|-------------------|
| 1     | none    | DONE        | 2026-11-24 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (198/198); `go test -race ./internal/mongo/` PASS after the last change; `BenchmarkAnalyzeMemory -benchtime=1x` heap 4.5 MiB (100k entries) / 4.7 MiB (400k); `make test-integration` NOT RUN (no integration test in this phase) | New `internal/oplogimport` (`Scan`, `Analyze`): BSON/NDJSON/array/ExtJSON, gzip/zstd; transactions held until commit (partialTxn, prepared, aborts, incomplete); MongoDB 8.0 batched inserts (`multiOpType`) are not transactions; skips fromMigrate/noop/internal namespaces; per-field stats with hashes only, HyperLogLog seed counts, data-as-key sub-documents dropped. Engine: `documentsCount` (all seeding sites), query `weight`, `"<generated>"` in filters and updates (runner, transactions, deterministic, sample capture). Fixture from a real mongod 8.0 (`testdata/gen_fixture.sh`); canary test proves no values reach the output. Next: PHASE 2 (CLI). |
| 1B    | 1       | DONE        | 2026-11-24 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (198/198) | `CollectionDefinition.weight` and `operationMix` (validated: >= 0, mix sums to 100); `pickCollection`, `nextOperation` (global mix decides transactions, then the collection's mix), `innerOperation` (collection mix inside transactions, no added finds) in the standard and deterministic runners; without the fields the draws are identical (test against the old sequence; golden tests unchanged). Oplog analysis sets weight = inserts+updates+deletes and the namespace's own mix. Next: PHASE 2 (CLI). |
| 2     | 1, 1B   | DONE        | 2026-11-24 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (198/198); smoke run of the built binary against a temporary mongod 8.0 replica set (port 27941): import of shop.orders+shop.customers, 10 s run: 100% update match and delete hit, mix 51.6/42.9/3.4/2.0 vs derived 52/43/3/2, no cross-collection documents, TTL-indexed documents kept | `plgm oplog scan` (table/`--json`) and `plgm oplog import` (`--namespaces`, `--out`, `--indexes` file, `--source-uri` listCollections/listIndexes only) write collections.json, queries.json, report.json, and a complete settings.yaml (0600). Unknown namespace lists those with writes; scans list only namespaces with writes. Fixed from the smoke run: (1) existing bug: one insert-document cache shared by all collections put documents into the wrong collection; now one cache per collection (affects every multi-collection workload, for the better); (2) collections with an `operationMix` skip the optimized 10-document insert batches; (3) date fields under a TTL index get `maxAgeSeconds` (new optional field) = half the TTL so seeded documents are not expired; (4) settings include `status_refresh_rate_sec` (missing key panics any run: existing bug, not fixed generally) and `existing_record_hit_rate: 100`. Note: the CLI asks for a username when the URI has none (existing behavior). Next: PHASE 3 (Web UI). |
| 3     | 1, 2    | DONE        | 2026-11-24 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (204/204, new `uitest/oplog_workload.test.mjs`); Go handler tests incl. `TestUIFixturesMatchAPIOplog` (fixture `testdata/ui/oplog.json` from real API output); built UI checked in headless Chrome at 1360, 900, and 390 px (no horizontal page scroll) | Task card "Run an oplog workload" (6 cards 3x2/2x3/1x6, Completed runs a full-width row; 6-column switcher). Cards on the workload tab: Oplog Source (Import an oplog / Use a saved workload; scan, filterable namespace table, Select all/none, name, optional index file (advanced), Create workload) and Oplog Workload Summary (source, mix, indexes applied during setup, `DDL not used` chip with counts, data handling, collections and shape tables, skipped entries, warnings). Other cards are the custom workload's, pre-filled (mix, transactions, drop, seed); the run-wide seed count is hidden in this task. Server: `POST /api/oplog/scan` (0600 temp files under a token; removed on create, after 1 h, on UI shutdown), `GET/POST /api/oplog/workloads` (definitions saved in the library, identical content reused; workloads in `oplog_workloads.json` next to the library; workloads whose definitions were deleted are hidden). `operation_mode=oplog` + `oplog_workload_id`: the server takes the definitions from the workload (form definition IDs ignored), `existing_record_hit_rate` 100, label "Oplog workload", stored-run config has `oplog_workload` (name, files, namespaces). Launch validates the selection and confirms the drop/seed with the namespaces. Also fixed (existing): `status_refresh_rate_sec` defaults to 1 (and the monitor guards 0); the CLI asks for credentials only on a terminal. Not done: a dedicated Oplog section in the HTML report / Download Summary (the run config carries the workload); no delete button for saved workloads (deleting their definitions hides them). Next: PHASE 4. |
| 4     | 1-3     | DONE        | 2026-11-24 | `make check` PASS; `make test-race` PASS; `make test-ui` PASS (206/206); `go vet -tags=integration` (mongo, webui, multitarget) PASS; `make test-integration` PASS against a temporary single-node replica set (mongod 8.0, port 27951; mongos and multi-target tests skipped: need mongos / two more servers); `TestOplogWorkloadIntegration`: updates matched 1648/1648, mix 52.5/37.4/5.9/4.2 vs derived 53/38/5/4 | Carried over from PHASE 3: HTML report and Download Summary Oplog Workload section (live and stored runs, `oplogRunSummary`), DELETE `/api/oplog/workloads?id=` + Delete button (definitions removed unless another workload uses them), Completed Runs Mode column shows task names. Task titles without articles (Run generic workload, ..., Run oplog workload), settings headings and links renamed, docs updated, `images/start_tasks.png` retaken. Integration test `TestOplogWorkloadIntegration` (internal/mongo). Fixed: `intPtr` redeclared in the integration build since PHASE 1. Docs: `docs/oplog-workloads.md`, README, web-ui, workloads (new fields), cli, reports-and-exports, TESTING.md, CHANGELOG (v7.3.0). Not done: other screenshots that show the compact task switcher still have the old names; no new config.yaml keys (none were added). All phases done. |

States: NOT STARTED | IN PROGRESS | DONE | BLOCKED (reason)
Verification: exact commands with PASS/FAIL/NOT RUN (reason).
If a phase stops early, set it to IN PROGRESS and write the exact next step.

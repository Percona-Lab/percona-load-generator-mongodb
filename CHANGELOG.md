# Changelog

This file is intended to mirror the release notes you publish on GitHub.
For each new release, add a new `## vX.Y.Z` section at the top. The release workflow will use the first versioned section as the GitHub Release body when you push a `v*` tag.

---

## v7.6.0 - DDL during the workload

**New: `ddl_workload`**
- A DDL definition file (`ddl_path`, like the collection and query definition files) lists `createIndex`, `dropIndex`, `createCollection`, `createView`, `collMod`, and `renameCollection` statements. They run while the workers run, on their own schedule (`interval` + `jitter`, or `count` spread evenly, between `start_after` and `stop_before`), not as part of the operation mix.
- Statements that would break the workload are refused when the file loads: dropping a workload collection, `dropDatabase`, renames with `dropTarget` or to another database, dropping the collection definition's indexes. `dropCollection` only drops collections the DDL workload created in the same run.
- Renames of workload collections are allowed: the running workload follows the new name. Traffic to the collection pauses briefly while it is renamed (`rename_mode: coordinated`), so no operation fails or creates a stray collection under the old name.
- `revert` undoes a statement after a delay. At the end of each iteration renamed collections are renamed back and, with `cleanup: true` (default), created indexes, collections, and views are dropped, also when the run is stopped or fails.
- `max_concurrent`, `timeout`, `on_error`, `at_end`, `order` (sequential or weighted random), `recover_renames` for collections a killed run left renamed. `PLGM_DDL_*` environment overrides.
- The CLI summary has a DDL section: runs, errors, and durations per statement, renames with how long they paused traffic, and cleanup. DDL is not counted in throughput or latency.
- Latency during DDL: operations that overlapped a running statement or scheduled revert are compared with the rest of the run (ops, avg, p95, p99, p99 change per operation type), with the share of the workload time DDL ran. In the CLI summary, the Web UI, the HTML report, and Download Summary.

**Notes**
- `rename_mode: live` renames without pausing traffic: operations that still use the old name fail (counted), and collections they create under it (strays) are counted with their documents and dropped at the end, before the collection gets its name back.
- Web UI: **Schema Changes (DDL)** card (Advanced level; Generic, Custom, Record, Oplog), DDL files in the definition library (`/api/ddl-definitions`, checked on upload), the leftover check before setup, and a DDL line in Completed Runs (statements, failures, renames, strays, p99 change during DDL); Compare Runs lists the DDL settings.
- The live charts mark each DDL statement (failures in red); a **Schema changes (DDL)** card under the charts and a **Schema Changes (DDL)** section in the HTML report show the statements and the latency comparison, also for stored runs.
- Recording with `ddl_workload` on keeps the DDL in the recording (format `plgm-workload-record/2`; recordings without DDL stay `/1`). A replay repeats it only in timed mode (`workload_replay_mode: timed`), each statement at its recorded time among the same operations; a `per_worker` replay of such a recording is refused before setup with a message that says so. The Web UI marks these recordings, explains the behavior under Replay Mode, offers **Use Timed**, and blocks Launch until Timed is chosen.
- Multi-target replay of a recording with DDL: each target replays it with its own name map and scheduler, on the recorded clock, after its own leftover check.
- `plgm oplog import --ddl` writes `ddl.json` from the oplog's schema changes (in oplog order, run once each during the workload by a generated `ddl_workload` section); indexes the oplog builds are built during the run. Refused changes and those holding values (validators, view pipelines) are listed, not written.
- Web UI oplog import: **Run the Oplog's Schema Changes During the Workload** saves the oplog's DDL to the library and turns on Schema Changes (DDL) with it when the workload is chosen; any DDL file can also run with an oplog workload.
- Deterministic traffic with DDL, also on several servers: every server runs the same seeded DDL schedule with its own name map; each is checked for leftovers before setup. Deterministic workers pause for coordinated renames and never use the fast path on a renamed collection.
- Sample DDL files for every collection file in `resources/collections` (`resources/ddl/samples`, with `resources/ddl/README.md` on the format and where to put a file); screenshots of the Schema Changes (DDL) card and the oplog import option in the docs.
- Tested on a two-shard MongoDB 8.0 cluster (renames of sharded collections keep their shard key).

---

## v7.5.0 - Set the share of traffic to recent and historical data

Choose how much of the traffic reaches recent data and how much reaches history ([#6](https://github.com/Percona-Lab/percona-load-generator-mongodb/issues/6), requested by [@zelmario](https://github.com/zelmario)).

**New: `recent` access pattern**
- `access_pattern.kind: recent` sends `recent_traffic_percent` (default 95) of finds, updates, and deletes to a window measured from the newest record, and the rest to the older records.
- `recent_window` is a duration (`30d`, `2w`, `1y`, `12h`) on a collection `sequence` with a `dateField`, a key count (`500000`), or a percent of the records (`2.7%`). Default `30d`.
- `recent_kind` and `history_kind` pick keys inside and outside the window: `uniform` (default) or `latest` (with `latest_theta`).
- In the Web UI as **Recent window**, and as `PLGM_ACCESS_PATTERN_RECENT_WINDOW`, `PLGM_ACCESS_PATTERN_RECENT_TRAFFIC_PERCENT`, `PLGM_ACCESS_PATTERN_RECENT_KIND`, `PLGM_ACCESS_PATTERN_HISTORY_KIND`.
- Completed Runs, Compare Runs, and trend baselines store the share and window (`recent 95% in 30d`), so two runs with different shares show the difference.

**Improved: faster seeding of sharded collections**
- Seed batches are now unordered. Through mongos, an ordered batch on a hashed shard key was split into hundreds of small sequential writes; an unordered batch goes to each shard as one write, in parallel. On a 2-shard lab cluster with a hashed key, seeding went from about 940 to about 45,000 documents per second (8 writers). A failed document still fails the seed.

**Fixed: indexes on new hashed-sharded collections**
- PLGM skipped index creation on any sharded collection with more than one chunk. A new collection with a hashed shard key is split into several chunks while still empty, so its declared indexes (and a sequence collection's key index) were never created, and a sequence run timed out reading the key range. PLGM now always sends the declared indexes: existing ones are left alone and only missing ones are built (logged when the collection already holds documents, with no 30 s timeout).

**Notes**
- A duration window needs dates: on a collection without a sequence `dateField`, PLGM logs a warning and picks its records uniformly.

---

## v7.4.0 - Recency-skewed access over the whole collection

Benchmark workloads where the newest data gets most of the traffic, such as a tiering proxy that keeps recent documents on fast storage ([#5](https://github.com/Percona-Lab/percona-load-generator-mongodb/issues/5), requested by [@zelmario](https://github.com/zelmario)).

**New: Sequence keys**
- A collection can declare `"sequence": {"field": "seq", "dateField": "created_at", "dateWindowSeconds": 94608000}`. Seeding writes keys 1..N; run-time inserts continue at N+1, N+2, ..., shared by all workers.
- `"<int>"`, `"<long>"`, or `"<generated>"` on the key field picks a key between the lowest key and the highest acknowledged key, so finds, updates, and deletes reach every document without holding any in memory. Without queries for the collection, PLGM generates them on the key.
- The date field follows the key: seeded dates are spread evenly over the window, ending at the wall-clock start of the seed; run-time inserts get the wall-clock time. This also holds with `random_seed`.
- The share of picked keys older than 30, 90, and 365 days is shown in the CLI summary, on the dashboard (**Key age**), in the HTML report, in **Completed Runs**, and in **Compare Runs**.
- PLGM creates an index on the key unless one is declared, and a run that cannot read the key range stops with an error.

**New: `latest` access pattern**
- `access_pattern.kind: latest` (YCSB's `requestdistribution=latest`): zipfian from the newest record, with `latest_theta` (default 0.99). Available in the Web UI and as `PLGM_ACCESS_PATTERN_LATEST_THETA`.

**New: Relative dates in queries**
- `"<now>"`, `"<now-7d>"`, `"<now+1h>"` in a filter become the wall-clock time when the operation is sent.

**Notes**
- A sequence collection sends inserts and finds individually (no optimized batches) and is not supported with deterministic traffic.

---

## v7.3.0 - Oplog workloads

Build a workload from the writes in an oplog and run it against any server, without keeping any value from the oplog. PLGM keeps your collection and field names and how often each insert, update, delete, and transaction ran, generates every value, and runs it as fast as the server allows.

**Highlights**

**New: Run oplog workload**
- A new task on the start page. Upload an oplog export (a mongodump of `local.oplog.rs`, or Extended JSON from bsondump or mongoexport; plain, gzip, or zstd), click **Scan**, choose the namespaces, and click **Create workload**. For a sharded cluster, add every shard's oplog.
- PLGM keeps database, collection, and field names (never renamed), field types and sizes, the update shapes, and how often each operation ran per collection. No value, `_id`, or timestamp from the oplog is stored; every value is generated when the workload runs.
- Schema changes in the oplog (create, drop, rename, collMod, and so on) are not run. The summary lists them under **DDL not used**. Indexes the oplog creates are created with the collections, before the timed run.
- **Oplog Workload Summary** shows each collection's share of the operations, the documents it seeds, its indexes, the update and delete shapes, and the operation mix. The mix, transaction, drop, and seed settings are filled in from the oplog and stay editable.
- Saved oplog workloads are listed under **Use a saved workload**, newest first, and can be deleted. The uploaded oplog is kept on the PLGM server only until the workload is created (at most one hour, never after the UI shuts down).

**New: Runs that follow the oplog**
- Every run drops and re-creates the selected collections, creates their indexes, and seeds each one with the documents the oplog updated or deleted there.
- Each collection is picked as often as it was written in the oplog and keeps its own insert/update/delete mix. Transactions run at the oplog's share and size. Every update and delete targets an existing document.
- Operations run as fast as the server allows. They follow the oplog's mix, not its exact order. An oplog holds no reads, so the workload has none.

**New: Oplog workloads from the command line**
- `plgm oplog scan FILE...` lists the namespaces with their inserts, updates, deletes, transactions, and the schema changes that will not be run.
- `plgm oplog import --namespaces db.coll,db.* --out DIR FILE...` writes `collections.json`, `queries.json`, `report.json`, and a ready `settings.yaml`. Run it with `PLGM_URI=... plgm --config DIR/settings.yaml`.
- `--indexes FILE` (getIndexes output by namespace) and `--source-uri URI` (runs only listCollections and listIndexes) add indexes created before the oplog starts.
- Run the import where the data lives and share only the output directory: the oplog never leaves those systems, and the directory holds no value from it.

**New: Oplog workloads in reports**
- The HTML report has an **Oplog Workload** section: workload, oplog files, namespaces, mix, documents seeded, indexes created during setup, update and delete shapes, and the schema changes not run. **Download Summary** includes the same details under `oplog_workload`.
- Dashboards and stored runs are labelled **Oplog workload**, and the Completed Runs **Mode** column shows each run's task name.

**New: Optional definition fields** (usable by any custom workload)
- Collections: `documentsCount` (documents to seed), `weight` (how often the collection is picked), and `operationMix` (its own insert/update/delete/find/aggregate split).
- Queries: `weight` (how often the query is picked among its operation's queries).
- Date fields: `maxAgeSeconds` (dates within that many seconds of now, for example under a TTL index).
- Updates and filters: `"<generated>"`, a value generated from the collection definition's field at that path.
- Without these fields, workloads behave exactly as before.

**Changed: Task names**
- The start page tasks drop the article: **Run generic workload**, **Run custom workload**, **Stress test**, **Record workload**, **Replay recorded workload**, and the new **Run oplog workload**. The settings headings follow (**Record workload**, **Replay recording**).
- The six task cards fill a 3x2 grid (2x3 or one column on smaller screens), and **Open completed runs** is a full-width row under them.

**Changed: No credential prompt without a terminal**
- When the CLI runs from a script or CI (no terminal), it no longer waits for a username or password. It connects without them and logs how to set `PLGM_USERNAME` and `PLGM_PASSWORD`. In a terminal it still asks.

**Fixed: Inserts into the wrong collection**
- With several collections, an insert could send a document generated for another collection. Each collection now has its own pre-generated documents.

**Fixed: Crash when the refresh rate is not set**
- A config file without `status_refresh_rate_sec` made every run panic at start. It now defaults to 1 second.

See [Oplog Workloads](./docs/oplog-workloads.md).

## v7.2.1 - Compare Runs: Clear resets the whole tab

**Fixed: Clear left graphs and settings behind**
- **Clear** on the Compare Runs tab now resets everything on that tab: the selected lines, the tail latency percentile (back to p99), the hover highlight, and the sweep result cards with their charts. Before, it only emptied the line selection, so the sweep charts stayed on screen.
- The sweep cards return when you tick a server, click **Latest two runs**, click **Show on charts**, or open a run from Completed Runs.

**Changed: Latest two runs and Clear are buttons, at the top**
- Both are now buttons instead of link-style text, and sit right under the Compare Runs description, above the run picker.

## v7.2.0 - Clearer comparison charts for sweeps and multi-run comparisons

Compare Runs is easier to read when several runs are on the charts, and a concurrency sweep now shows how throughput grows with the number of workers.

**Highlights**

**Changed: Compare Runs lines are easier to tell apart**
- With more than one run selected, every line has its own color, so two runs never look alike. Before, the same server in two runs shared a color and only the dash differed. With one run, color is still the server, and the dash still follows the run.
- Each line has a label at its right end (`4w`, `8w`, ... for a sweep run, the run label otherwise; with several servers the host follows).
- Hover a label or a legend entry to dim every other line and compare one run against the rest. Keyboard focus on a legend entry does the same.
- While a sweep is running, its live run is named like the other runs of it (`Sweep 2026-11-05 14:57 - 32 workers`, label `32w`) instead of "This run" or "Running now".

**New: Sweep results charts**
- Under the results table, each stored sweep now shows **Throughput by worker count**: one bar per count with its ops/s and the gain over the previous count (`+93%`). The first bar shows only its value.
- **Throughput and p95 latency** draws both on one worker axis, in two panels (no dual axis), and shades the counts where adding workers stopped helping, meaning a count that added less than 10% over the one before.
- A short note says where it happens, for example "More workers stop helping after 8. Going from 8 to 16 workers gives only 3% more throughput (2,152 to 2,218 ops/s), while p95 latency rises 3.0×", or "Still scaling" when every count kept growing.
- Counts without a stored throughput are left out; with fewer than two counts the charts and note are not shown.

**Fixed: Read preference for the optimized find**
- The optimized `$in` find (`fast find on <patch key>`) now follows `read_preference` (or `readPreference` in the MongoDB URI). It ignored it before, because the driver's `RunCommand` always reads from the primary, so with `read_preference: secondary` every fast find still went to the primary. Generated, deterministic, and replayed fast finds are all covered, and with no read preference set nothing changes.
- In a check on a local 3-node replica set, 200 fast finds with `secondary` landed 102 and 98 on the two secondaries and none on the primary. Deterministic outcome files from secondary reads can differ from primary reads because of replication lag.
- Thanks to Ivan Groenewold ([@igroene](https://github.com/igroene)) for finding, fixing, and testing this ([#4](https://github.com/Percona-Lab/percona-load-generator-mongodb/pull/4)).

**Limits**
- The charts are a view of the stored runs: they do not change how a sweep runs or what is stored.
- If throughput is flat across counts, as when the server or the client is saturated, the charts show that flat line. They report what happened.

---

## v7.1.1 - Sweep with deterministic traffic, and a settings level note

**Changed: Concurrency sweep**
- The **Sweep** load profile now works with **Deterministic traffic**. Each worker count is its own deterministic run with its own traffic fingerprint, so you can run 4, 8, 16, 32 workers on each server version and compare the same count across them. Every worker sends the same operations at any count (8 workers send what 4 workers sent, plus 4 more workers' operations).
- A sweep with Deterministic traffic needs a blank **Deterministic Outcome File**, so every count writes its own file; PLGM refuses the start otherwise.
- Turning on Deterministic traffic no longer switches **Load Profile** from Sweep back to Fixed.

**New: Settings level note**
- A note under the **Settings level** picker says when Advanced or Expert settings are shown, that they already hold defaults, and that hidden levels still apply to the run.
- While Deterministic traffic is on, the settings it set for itself (Drop Collections First, Seed documents, Load Profile, Random Seed) are greyed with a tooltip, and the note lists them. They can still be changed.

---

## v7.1.0 - Concurrency sweep, and clearer settings

You can now run the same workload at several worker counts, for example 4, 8, 16, and 32, with one click, and see where more workers stop helping. The Web UI also explains more of its settings. The CLI, `config.yaml`, and environment variables are unchanged.

**Highlights**

**New: Concurrency sweep**
- A new **Load Profile**, **Sweep**, in **Workload Control** (Basic settings). List 2 to 8 **Worker counts to test**, such as `4, 8, 16, 32`, and PLGM runs the workload once for each count, one after the other. **Duration** is the length of each run, and **Interval Delay** is the pause between runs.
- Each count is an ordinary run: it prepares its data like any run (keep **Drop Collections First** and **Seed documents** on, so every count starts from the same data), and is stored in **Completed Runs** as `<Run label> - <N> workers`. Without a **Run label**, the sweep is named `Sweep <date and time>`.
- The dashboard shows a banner with the current run of the sweep, waits between runs, and opens the next run by itself. **Stop** ends the whole sweep, including between two runs. If a run fails, the sweep stops there, and the runs before it stay stored.
- **Compare Runs** shows a results table for each stored sweep: workers, throughput, throughput compared with the first count, average latency, and p95. **Show on charts**, **Compare this sweep** on the dashboard, and **Compare sweep** in **Completed Runs** draw every run of the sweep on the charts.
- Under the field, PLGM shows how many runs the sweep makes and about how long it takes, and warns when **Runs to keep** (default 5) is lower than the number of runs.
- The run settings are saved once, when the first run starts, and loading that file brings the whole sweep back.
- Limits: Web UI only. It cannot be combined with Record, Replay, Raw Injector, or Deterministic traffic, and a sweep on several servers is not covered by the results table. The Web UI says so next to the setting. See [Concurrency Sweep](./docs/concurrency-sweep.md).

**Changed: Basic settings**
- **Save & Load Run Settings** is now the first card of Basic settings, before **Target Connection**, so you can choose a saved setting without scrolling.

**Changed: Tooltips and explanations**
- **Operations per Worker** now explains that it is the size of one pass per worker (workers × this value operations), that **Duration** ends the run, and that after the first pass each worker keeps sending the next operations of the same deterministic sequence (new operation numbers, not a repeat of the first pass). The command line help (`PLGM_OPERATIONS_PER_WORKER`), the configuration reference, and the Record and Replay guide say the same.
- The **Ramp**, **Spike**, and **Sine** fields have tooltips, and the **Step** profile has a tooltip and an example for a concurrency sweep within one run.


---

## v7.0.0 - Compare runs, save run settings, and a simpler Basic page

You can now put the charts of several runs or servers on top of each other, and every run's settings are saved so you can repeat it. Several settings moved to Basic, and the charts show minutes. It is a major version because settings changed levels and the dashboard has a new tab. The CLI, `config.yaml`, and environment variables are unchanged.

**Highlights**

**New: Compare Runs tab**
- A new dashboard tab draws **Throughput**, **Latency**, and **Tail latency** (p99 or p95) for the runs and servers you pick, on the same charts. Each line is one server of one run: a run on one server has one line, a run on several servers has one per server.
- Color is the server and line style is the run, so the same server on Monday and Wednesday has one color and two styles. Lines start at each run's own start, in minutes. A gap is a wait between iterations.
- It works while a run is going: the running workload is a heavier line that keeps growing against the finished runs. When it finishes it becomes a normal completed run.
- The latest two runs are selected at first. Pick up to 8 lines, use **Latest two runs** or **Clear**, or click **Compare** on a row of **Completed Runs**. Under the legend, **Settings that differ** lists what changed between the stored runs.
- Runs are kept with the existing history settings: **Runs to keep** (`trend_history_runs`, default 5, 1 to 50), **Outdated after (days)** (`trend_max_age_days`, default 30), and the optional **Run label** (`trend_run_label`). Pinned runs are always kept. See [Compare Runs](./docs/compare-runs.md).

**New: Save & Load Run Settings**
- **Basic settings > Save & Load Run Settings**: **Save Settings** is on by default. When a run starts, its settings are saved to a JSON file with no button to click. You choose only the folder; the file is `plgm_settings_YYYYMMDD-HHMMSS.json`, so nothing is overwritten. A blank folder uses the folder of the recordings.
- Settings identical to a saved file are not saved again; the run's events say which file matches.
- Choose a saved file from the list and the form fills at once. Passwords, secrets, tokens, and uploaded files are never saved, and a password in the MongoDB URI is removed.

**Changed: Basic settings**
- **Iterations** and **Interval Delay**, **Export & Reporting**, **Insights Capture**, and **Post-Run Explain** are now in Basic settings.
- **Run on** (One server or Several servers) stays in **Target Connection** for generic, custom, and replay runs, where it is easy to find.
- Choosing **Several servers** in a generic or custom run turns **Deterministic traffic** on, fills **Operations per Worker** with 500 if it was empty, shows the Seed & Deterministic settings in Basic, and explains this in a note under **Run on**. Switching back to **One server** undoes only what was set for you.

**Changed: Charts**
- Time axes are in **minutes**, with fractions of a minute under one minute. The data is still recorded in seconds.
- **Live Throughput** leaves a gap during a wait between iterations, or while an iteration is being prepared, instead of a line along 0, like **Live Latency**. The legend above the charts says so, and it now shows only on the tabs with those charts.
- The **Completed Runs** button turns green when every workload has completed.


---

## v6.4.0 - Charts that match the server, waits left out of the averages

The dashboard charts now follow the server's own counters, the same numbers PMM graphs, and say what was going on at each moment: waits between iterations, worker changes, stops, and gaps. Average rates count only the time workers ran, so waits no longer lower them. The CLI, `config.yaml`, and environment variables are unchanged.

**Highlights**

**Changed: Samples taken by PLGM, not by the browser**
- PLGM records a chart sample at the **Refresh (ms)** rate in the header (100 ms to 5 s), whether the tab is in the background or no browser is open. Before, samples were taken only when the browser asked for an update, so a hidden tab left holes in the charts.
- Every sample of the run is kept. The 3,600-sample limit is gone, so a long run no longer loses its beginning. On a long run each line is drawn from about 2,000 points that keep every peak, dip, and event; zoom in to see every sample.
- A background tab keeps updating, and coming back to the tab updates it right away.

**New: Waits and events on the charts**
- Each wait between iterations is a shaded band labeled with its length, for example **Wait 30s**, placed at the time it happened. Throughput is 0 during it, like the server's counters, and latency has a gap instead of 0 ms.
- A gray band shows when workers weren't running for another reason: an iteration getting ready, or the run finishing.
- Dashed lines mark events: **Iter N**, a change in the number of workers from a load profile (**Workers 8→16**), the end of the first pass of deterministic traffic (**All 800 planned ops sent, repeating**), **Stopped by user**, how the run ended, and **No samples for 95s** when PLGM couldn't sample (the machine slept).
- On several servers, each server marks its own waits and events. The same event on several servers is one label (**rs01, rs02: Iter 2**). Its status chip shows "waiting between iterations · iteration 2/3".
- A legend under the charts explains the bands and lines. Pointing at a chart shows the iteration, the number of workers, and any event at that second.

**Changed: Average rates leave out the waits**
- The total cards, a zoomed range, the HTML report, Completed Runs, Download Summary (`active_seconds`), and the CLI summary divide by the time workers ran, not the time since the start. The x-axis still includes waits, so it lines up with PMM.

**API**
- `/api/stats` takes `refreshMs` to set the sampling rate and returns `activeSec` and `sampleIntervalMs`. Chart samples add `activeSec`, `phase` (`wait` or `idle`), and `workers`; `marker` can hold several events joined by `; `.
- Saved runs store `active_sec`. Runs saved before this version open as before.

**Fixes**
- With several iterations, the CLI summary divided the operations of every iteration by the length of one iteration, so the rate came out N times too high.
- The raw injector now records when its workload starts and ends, so its summary rate is right.
- A run moved from preparing to running only when the browser polled; it now moves on its own.

---

## v6.3.0 - Credentials in the MongoDB URI, one user per server

Credentials can go in the MongoDB URI (`mongodb://user:password@host:27017/`) as well as in the Username and Password fields, and a username and password in the URI win. Every server of a multi-target run can now use its own user. The Username and Password fields, `username`, and `PLGM_PASSWORD` keep working for URIs without credentials.

**Highlights**

**New: Credentials in the MongoDB URI**
- A username and password in a URI are used for that connection, in the Web UI and the CLI. With **Run on: Several servers** (or `--replay-target`, `workload_replay_targets`), each server can have different credentials in its URI; the Username and Password fields apply only to servers whose URI has none.
- An `authSource` in the URI wins over the Auth Source field (`auth_source`), so users that live in different auth databases work too.
- A URI with a username but no password takes the separate password, unless the separate username names a different user.

**Changed: Prompts only when needed**
- The Web UI asks for a username or password only when a URI without them needs one. When every URI has its own credentials, Launch starts the run with the fields empty. On several servers, the prompt names the servers whose URI has no credentials.
- The CLI prompts for a username or password only when a URI (the single URI, or any target) lacks them.

**New: Notice when both are given**
- If the fields are filled and a URI also holds credentials, the run starts and a notice says the URI credentials are used, naming the servers on a multi-target run. It closes after 5 seconds, or sooner with **×**, and never blocks the run. The CLI logs one line naming the URIs whose credentials were used.
- The same username in the fields without a password is not a conflict and shows no notice.

**Behavior change**
- Before, the separate username and password replaced any credentials in the URI. Now the URI credentials (and its `authSource`) win. A setup that relied on the fields overriding a URI with credentials must remove them from the URI.

---

## v6.2.0 - Every server on the same charts, and one dashboard for every run

The live dashboard draws a run on several servers on the same charts, one line per server, so you can follow every server while the run goes instead of waiting for the comparison at the end. Runs on one server use the same view, with the Time Machine, drag-to-zoom, and iteration markers rebuilt on it. The CLI, `config.yaml`, and environment variables are unchanged.

**Highlights**

**New: Every server on the same charts**
- A run on several servers draws one line per server on Live Metrics and Latency Analysis, aligned on seconds since each server started, so finished servers stay on screen while the next one runs.
- A bar at the top has **Servers** toggles and one **Operation** picker (All operations, Find, Insert, Update, Delete, Aggregate, Transaction). It drives the total cards and every chart on both tabs; clicking a total card picks its operation too. The picker works with the arrow keys.
- **Live Metrics**: total cards with one row per server, **Live Throughput**, **Live Latency**, and **Compare servers** (p99 or p95).
- **Latency Analysis**: the percentile timeline per server, the latency distribution with one row per server and the difference from the first server, and one heatmap strip per server on a shared time axis.
- The Time Machine and drag-to-zoom work on this time axis too.

**Changed: One dashboard for every run**
- Runs on one server use the same view: the Operation bar (the Servers toggles are hidden), total cards, Live Throughput, Live Latency, and **Tail latency** on Live Metrics; the percentile timeline, distribution, and heatmap on Latency Analysis. Each chart shows the operation you pick instead of one line per operation type, and the x-axis is seconds since the run started.
- **Transaction** is in the Operation picker (latency only; throughput is not tracked per transaction).
- The Time Machine and drag-to-zoom work on the new charts for every run: scrubbing stops the charts and heatmap at that second and shows the totals at that moment; a zoom limits every chart, the heatmap, and the cards to that range. Iteration, wait, and end markers are drawn when one server is shown.
- Workload Anatomy and the sparklines in the total cards are gone. The heatmap leaves waits between iterations empty.

**API**
- `/api/stats` adds a `targets` list on a run with replay targets: per-server totals, latency distribution per operation type, chart samples, and heatmap windows. It holds labels, never URIs.
- `targetSince=index:seq:ms,...` returns only the samples and heatmap windows each server added since the last request, so eight servers stay cheap to poll.
- Completed Runs stores the `targets` list, so a saved run reopens with every server's charts.

**Fixes**
- A concurrent multi-target run recorded chart samples only for the first target; every running target is now sampled, each on its own clock.
- Two polls overlapping (two browser tabs, for example) could record a sample out of order, drawing a line back in time; such a sample is now skipped.
- The latency heatmap stretched the first window after a wait between iterations over the idle time; waits now stay empty.

**Testing & Docs**
- New Go tests cover the per-server series, the `targetSince` cursor, sampling every target of a concurrent run, and stored runs. New jsdom tests cover the several-servers and single-server views, the Operation picker and server toggles, the Time Machine, zoom, markers, transactions, heatmap gaps and waits, and stored runs.
- `docs/web-ui.md`, `docs/record-and-replay.md`, `docs/load-modeling.md`, and `docs/workloads.md` describe the new charts. The dashboard screenshots (`dashboard_live.png`, `dashboard_latency.png`, `dashboard_time_machine_zoom.png`) were retaken from a real run, and a new 2½-minute walkthrough video shows the multi-server workflow and each chart.

---

## v6.1.0 - Multi-target replay and easier set up

Multi-target replay in the Web UI is easier to set up: pick a recording from a list instead of typing its path, get the settings targets need turned on for you, leave the outcome file blank for a new name per run, and open comparison reports in a browser tab. The CLI, `config.yaml`, and environment variables are unchanged.

**Highlights**

**New: Choose a recording on the PLGM server**
- **Recording to Replay** is now a list of the recordings the PLGM server can replay, newest first, with operation count (uncompressed files), size, time, and where each came from (recordings directory, Import Traffic, or a run of this server). **Refresh** reloads it and keeps the selection while the file exists; a chosen file that disappears is cleared with a message. Empty and error states say what to do next.
- Manual entry stays available under **Enter a server path or upload a file**. Saved configurations keep their path; a path that is not in the list is shown as used.
- Listing is bounded: only regular files directly in the folder of the server's `workload_record_path` (no subfolders, no symbolic links), at most 200 inspected and 100 listed, reading only each file's header line. Form values never add folders. Files that look like recordings but cannot be replayed (unreadable, damaged header, unsupported format) are listed as disabled with the reason.
- When a replay starts, the chosen recording is checked again; a missing, unreadable, or non-recording file is rejected before anything connects.

**New: Prerequisites and conflicts for Replay Targets**
- Listing Replay Targets turns **Record Outcomes** on, with a note; removing the targets restores the previous value.
- In **Record a workload**, listed targets are kept but disabled and not sent, with a note: record on one instance, then replay that recording on the targets. The "Replay Targets cannot be combined with Record Workload" error no longer appears for this case. The API still rejects the combination, now with the same guidance.
- In a generic or custom run without Deterministic traffic, listed targets are kept but not sent, so the run uses MongoDB URI as before. The targets note says how to use them (turn on Deterministic traffic or choose **Replay a recording**), and the launch bar shows `replay targets not used`.

**New: Several servers next to the connection**
- Replay targets moved from the Advanced **Multi-Target** section to **Target Connection** in Basic settings: **Run on: One server / Several servers**. Several servers replaces the MongoDB URI field with the server list and Targets Mode; choosing it adds two empty rows. One server keeps the list but doesn't send it. Run on is shown for replays, and for generic or custom runs with Deterministic traffic; recording runs never show it.
- **Starting-Data Fingerprint** moved to the **Record** section when recording and the **Replay** section otherwise. The **Multi-Target** section and its tab are gone. Setting keys, the API, and saved configurations are unchanged.

**Improved: Seed & Deterministic**
- The **Record & replay** category is now **Seed & Deterministic** (**Outcomes & import** in a replay, which uses neither). **Deterministic traffic** comes first, then **Random Seed**. **Operations per Worker** shows only while Deterministic traffic is on, and says so right away when it is still 0.
- In a generic or custom run, **Run on** and the server list appear right under Deterministic traffic, so a multi-server deterministic run is set up in one place. They are the same controls as in Target Connection, so a change in one place shows in the other.
- Turning Deterministic traffic on fills in a Random Seed when it is 0, and the note lists only what it changed. Turning it off restores those values unless you changed them since, and says what it restored or kept. If several servers were listed, it says the run now connects only to the server in the MongoDB URI field, and keeps the list.
- The help states what deterministic traffic does not guarantee: identical latency, throughput, ordering across workers, or results.
- Replay target rows wrap on narrow screens, and their fields have accessible names.
- **One server** and **Several servers** each explain what they do in a **?** tooltip; the text no longer shows under the choice. One server connects to the MongoDB URI field; Several servers connects to each listed server with its own URI and ignores that field.
- All settings cards share one layout: title, level tag, and **?** with the description behind it, then the fields. Dividers only separate subsections, the tag pills are gone in a task, and the gap under Seed & Deterministic's title is gone.

**Improved: Seed documents switch**
- **Data & Query Definitions** has a **Seed documents** checkbox next to **Seeding & Transactions** (Basic, off by default, matching `skip_seed: true`). Check it to seed and enter **Seed Document Count**; unchecked, nothing is seeded and the count is greyed out but keeps its value. It replaces the Advanced **Skip Seed Phase** checkbox and still sets `skip_seed`, so configs, the API, and the CLI are unchanged. The bottom bar says `no seeding` when it's off.

**New: Use defaults / Reset to defaults**
- Each task card has a **Use defaults** button, and **Reset to defaults** sits under the task title once a task is open. Both load the settings PLGM started with (`config.yaml` and environment) instead of the last run's, selects the built-in definitions, and keeps the URI and credentials. Clicking a card itself still starts from the last run's settings. `GET /api/config?defaults=1` returns that startup configuration.

**New: Newest recording selected for you**
- Opening **Replay a recorded workload** with no recording chosen selects the newest one that can be replayed, and says so. A recording you picked, or a saved path, is kept.

**New: A new file for every recording**
- In the Web UI, a blank **Recording File** now gives each run its own file, `plgm_workload_record-<UTC time>-<random>.ndjson` (`.zst` or `.gz` when compressed), instead of reusing `plgm_workload_record.ndjson` and replacing the last recording. It's created exclusively, returned by `POST /api/start` (`recording_file`), shown on the dashboard, and listed for replay. A name you type is used as before. The CLI default is unchanged.

**New: Generated outcome file names**
- With Record Outcomes on and **Replay Outcome File** (or **Deterministic Outcome File**) blank, the Web UI server names the file for the run: `plgm_replay_outcomes-<UTC time>-<random>.ndjson` in the folder of `workload_record_path`, with the target label before the extension for each target. Files are created exclusively (mode 0600), so a generated name never replaces a file, and the next run always gets a new name. A name you enter is used as before.
- The resolved files are returned by `POST /api/start` (`outcome_files`), logged in the run events, shown on the dashboard for single runs, and listed per target in the multi-target table.
- The multi-target table lists each target's outcome file by name (full path on hover) and names the folder once below the comparisons.

**New: Open reports in the browser**
- Comparison links in the multi-target card and in **Replay Comparison** now offer **Open report** (new tab) and **Download**. **Completed Runs** has the same pair.
- `GET /api/replay-compare/<id>/report.html` and `GET /api/run-history/<id>/report` are served inline; add `?download=1` for a file. Comparison reports carry a restrictive Content-Security-Policy and `nosniff`. A report that is no longer kept returns a short page that says so.

**Fixes**
- Comparison report links downloaded the report instead of opening it.
- Replay without an outcome file path failed validation even though the path could be chosen automatically.

**Testing & Docs**
- `docs/web-ui.md`, `docs/record-and-replay.md`, `docs/query-analysis.md`, `docs/trends-and-history.md`, `docs/reports-and-exports.md`, and `docs/load-modeling.md` were rewritten around short steps and how to read each result. `docs/load-modeling.md` no longer says the dashboard shows active worker counts (they're in `/api/stats` and the report).

## v6.0.0 - Revamped Web UI, Settings Categories, and Completed Run Dashboards

This release redesigns Web UI setup around what you want to do. You pick a task first (generic workload, custom workload, stress test, record, or replay), and the page shows only the settings that task uses. Basic settings are always on screen; Advanced and Expert settings are grouped into categories, so you no longer scroll through one long page. Launch checks every setting the run uses, including ones that are not on screen, and takes you to the field that needs fixing. Finished runs are now saved, so you can reopen their dashboards and HTML reports after the browser or PLGM is closed.

The CLI, `config.yaml`, and environment variables are unchanged. 

**Highlights**

**New: Choose a task first**
- Setup starts by asking what to run: **Run a generic workload**, **Run a custom workload**, **Stress test** (raw injector), **Record a workload**, or **Replay a recorded workload**. Each task is a card with an icon and a one-sentence description. A sixth tile opens completed runs.
- After a task is chosen, the cards shrink to a compact switcher above the settings. Selecting another card keeps the values that still apply. The cards lock while a workload is running.
- Each task shows only the settings it uses. Choosing **Record a workload**, **Replay a recorded workload**, or **Stress test** turns on Record Workload, Replay Workload, or Raw Injector Mode for you. Settings the task cannot use are not applied to the run, and they are restored if you switch back.
- When recording, **Workload to record** chooses the built-in workload or your own definitions.

**New: Settings levels and categories**
- **Settings level** shows **Basic** settings. Turn on **Advanced** and/or **Expert** to add more. Each added section carries a small level marker. Values you change keep applying when a level is turned off again.
- With **Advanced** or **Expert** on, a **Categories** list appears beside the settings: **Basic settings**, **Connection**, **Workload execution**, **Record & replay**, **Data & queries**, **Metrics & reporting**, **Query analysis**, and **Trends & history**. Only the selected category is shown. Only categories with settings for the current task and levels are listed. Opening a level moves to the first category it adds. If the selected category disappears, **Basic settings** is selected. Switching categories, levels, or tasks never changes a value.
- The category list is a keyboard tablist (arrow keys, Home, End). On narrow screens it wraps into rows above the settings.
- Settings that depend on another category link to it. **Post-Run Explain** says when it needs **Post-Run Insights** on and links there. The note under **Deterministic traffic** links to the Basic settings it switches.

**New: Validation that finds the field**
- **Launch Workload** checks every setting the run uses, including ones in closed levels and other categories. Each problem appears under its field, and each category that holds one gets a red dot (never a count). The levels that hold problems open, and the first field is selected and focused. Fixing a field removes its message and, when it was the last one, its category's dot.
- If a problem is in a section the selected task does not use (for example a trend setting during a stress test), that section is shown with a note until the next launch or task change. The value is still checked, as before, so it can now be corrected.

**New: Completed run dashboards**
- Finished runs are saved as `rd-1` JSON files in `run_dashboards`, beside the trend baseline file (`~/.config/plgm/run_dashboards` on Linux, `~/Library/Application Support/plgm/run_dashboards` on macOS, or next to a custom `trend_baseline_store`). Multi-target runs are saved too.
- **Completed Runs** in the header lists each run with its name, start time, duration, mode, status, and a short throughput and latency summary. **Open dashboard** shows the run's saved charts, latency, and configuration after the browser is closed and PLGM is started again with that storage. Opening one does not start a workload and does not need a live database. **HTML report** downloads the stored report, and **Pin** keeps a run when older ones are pruned.
- Retention uses `trend_history_runs`, `trend_max_age_days`, and the 10-run pin limit. Up to 3600 chart samples are kept per run. Passwords, usernames, TLS paths, and URI userinfo are not stored. A measurement that was not stored is shown as unavailable, never as zero. A damaged file is listed with an error, and the other runs still open. A container must mount this directory; see `k8s_and_docker.md`.

**Web UI**
- A sticky launch bar at the bottom of the settings shows the configuration that will run, any validation message, and **Launch Workload**. It is the only launch control.
- The changed-settings badges ("2 changed") and the "N settings changed" text are gone. Changed values are still kept and sent.
- Long setting explanations open from a **?** button placed right after the label's last word (also when the label wraps), with a name like "Help: Runs to keep". Hover, keyboard focus, click, or tap opens it. Validation errors and execution warnings stay inline.
- Inputs are sized by the values they accept (compact counts, durations, names, wide URIs and paths, full-width editors) instead of all being full width. Labels written without `for` are now tied to their control.
- One token-based stylesheet covers setup, dashboards, completed runs, and dialogs (type scale, spacing, radii, buttons, tables, and focus, disabled, and invalid states). The Google Fonts request was removed: the UI uses the system font stack and loads nothing from a CDN.
- Setup, the live dashboard, and completed runs share one visual system: a light app bar, one filled primary action, and quieter secondary controls.
- **Sharding Strategy** is now shown for replay runs, which set up sharding for their collections before replaying.

**API**
- `POST /api/start` accepts `operation_mode` (`generic`, `custom`, `record`, `replay`, or `raw`). It forces the flags that define the task and clears settings the task cannot use. Omitting it keeps the previous behavior: every submitted field applies. There is no `config.yaml` key and no migration. `record_workload_source` is not stored; it only chooses built-in or custom definitions while recording.
- `GET /api/run-history` lists completed runs and the storage settings. `GET /api/run-history/<id>` returns one run, `GET /api/run-history/<id>/report` returns its HTML report, and `PATCH /api/run-history/<id>` with `{"pinned": true|false}` pins or unpins it.

**Fixes**
- Browser checks (minimum, maximum, required) on a setting that was hidden could block **Launch Workload** silently, with no message. They are now reported under the field like any other validation error.
- **MongoDB URI** was marked required in the browser even when replay targets were listed, which blocked a multi-target launch without a message. The URI is now required only when no targets are listed, as the server already did.
- Validation errors no longer turn on every settings level to show one field.

**Testing & Docs**
- New `docs/web-ui-design-system.md` with the tokens, field widths, label and help component, settings categories, and field-error conventions.
- `docs/web-ui.md` describes task selection, settings levels, the settings categories and what each holds, cross-category validation, and completed runs. The other guides (`docs/` workloads, load modeling, performance tuning, record and replay, query analysis, trends and history, reports and exports, raw injector, plus README and INSIGHTS) now write each setting's place as **Category > Section** with the level that adds it, and their Web UI steps start from the task cards.
- `docs/trends-and-history.md` and `k8s_and_docker.md` cover the completed-run directory, its retention, and the volume a container needs.
- New Go tests for `operation_mode` and run history storage. New jsdom tests cover setup modes, help placement and keyboard use, field widths, settings categories (per task and level, keyboard navigation, values kept across categories, levels, and tasks, cross-category validation and focus, dependency links, and the section shown for an error the task does not use), and completed runs.

## v5.1.0 - Runs Last for Duration, and the Web UI Stays With the Run

This release keeps a workload going for the time you configured, and keeps the Web UI attached to that run. Deterministic traffic no longer stops when the first pass of operations finishes. Checking that box also sets Drop Collections, Skip Seed, and a fixed load profile for you. The header clock moves during seeding, explains a total that includes pauses between iterations, and a reload returns you to the run that is already going.

**Highlights**

**Changed: Deterministic traffic runs until Duration**
- `duration` is how long the measured run lasts. `operations_per_worker` is one pass, not a reason to stop. When a worker finishes that pass, it continues the same workload with the next operation numbers until Duration ends. A run that ends before every worker finishes one pass is marked incomplete, with the reason.
- The traffic fingerprint still identifies that first pass only (hashes, never values). Two runs with the same fingerprint sent the same first-pass commands per worker. A faster instance can send more operations after that pass, so **sent** can be higher than **planned**. Planned is workers × Operations per Worker × iterations.
- Reports label that configured time as Duration. In v5.0.0 the same field was called a safety timeout, and the run stopped when the pass finished.

**New: Checking Deterministic traffic configures the required settings**
- Turning **Deterministic traffic** on sets the settings that mode requires: **Drop Collections First** on, **Skip Seed Phase** off, and **Load Profile** to Fixed. A note under the checkbox states what changed. Turning the checkbox off restores the values those fields had before.
- The CLI and config file are unchanged. `workload_deterministic` still requires those settings itself; the Web UI now applies them when you check the box.

**Web UI**
- During initialization the header clock counts preparation time and is labeled `init` (for example `00:12 init`). Seeding progress advances as documents are inserted, including inside one large collection. The execution clock starts when the workload itself starts, and preparation time is not included.
- With more than one iteration and an interval delay, the clock total includes the pauses between runs. Five runs of 30s with 10s between them is 03:10 (02:30 of workload plus four 10s pauses; there is no pause after the last run). A short note under the clock states that once execution starts. The note stays hidden during initialization.
- Reloading the page during a run returns to that run, with **Stop Workload** still available, and restores the live charts from samples kept for it (about 30 minutes at the default 500ms refresh). Starting again while a workload is already running opens that run instead of reporting "workload is already running".

**Fixes**
- Fixed a hang on the fast-find path when pooled records had no integer key for the lookup field. Sampling now stops after a bounded number of draws, and when the run is canceled.
- Fixed the Stored Runs list on Trends & History, which did not appear because its container reused the id of the "Runs to keep" field.

**Testing & Docs**
- README is now a short overview, quick start, and index. Feature guides with Web UI steps are in `docs/` (web UI, CLI, workloads, load modeling, query analysis, trends and history, record and replay, reports and exports, raw injector, performance tuning, and the configuration reference).
- Documented the deterministic duration behavior and the checkbox defaults in `docs/record-and-replay.md`, `docs/web-ui.md`, `docs/workloads.md`, `docs/cli.md`, `docs/performance-tuning.md`, and `docs/configuration-reference.md`: how long a run lasts, how to read FINISHED and INCOMPLETE, operation tiles versus command counts, the first-pass fingerprint, and that checking **Deterministic traffic** sets Drop Collections, Skip Seed, and a fixed load profile. Also documented the header total when iterations have an interval delay.
- Extended unit and jsdom tests for the initialization clock, reload and reattach, deterministic duration, seeding progress, the fast-find bound, and the iteration-total note.

## v5.0.0 - Reproducible Workloads: Record, Replay, and Compare Instances

This release makes PLGM an upgrade- and migration-testing tool. You can send the exact same operations, with the same values, to two or more MongoDB instances, then compare what each one returned and how fast, operation by operation. Every new feature is opt-in and off by default; with the defaults, runs, recordings, and stored trends are unchanged.

**Highlights**

**New: Record & Replay**
- `workload_record_enabled` writes every operation a run sends, with its exact values, to an NDJSON recording (`workload_record_path`, mode 0600; an existing file that is not a recording is never overwritten). Recording costs about 2 µs per operation.
- `workload_replay_enabled` runs a recording instead of generating operations: `per_worker` (recorded order, as fast as possible) or `timed` (recorded offsets, with lag reported). Replays check the recording header and commands hash, and fail on mismatched definitions unless `workload_replay_allow_mismatch` is on.
- `workload_record_max_bytes` caps the size (default 512 MiB, `0` = unlimited; the recording is marked truncated and the run continues). `workload_record_backpressure` chooses whether a slow writer fails the recording (default) or blocks workers. `workload_record_compression` writes `zstd` or `gzip` files (typically 10–15× smaller), detected automatically on replay and upload.
- Recordings can span several iterations; a replay runs them in order in one pass.
- `workload_replay_ops: reads_only` replays only finds and read-only aggregates, so the target keeps its starting data.
- `random_seed` now produces identical seeded documents on any instance: fixed field order, fixed reference time, seeded ObjectIds, and seeded `_id`s when collections are dropped.

**New: Deterministic generated traffic**
- `workload_deterministic` with `operations_per_worker` generates every operation from the seed, iteration, worker, and operation number. Two runs with the same settings send the same commands with the same values, without a recording file. Failures and retries do not shift later operations.
- Each run reports a traffic fingerprint (hashes only) on the dashboard, in Download Summary, and in the HTML report. Duration becomes a safety timeout, and runs that hit it are marked incomplete.

**New: Operation outcomes and replay comparison**
- `workload_record_outcomes` keeps what every operation returned: client latency, ok or error code and name (never the message), and a result summary (documents returned, inserted, matched/modified/upserted, deleted, transaction commit/abort). `workload_record_result_checksums` adds an order-sensitive sha256 of each find and aggregate result.
- Recordings store outcomes inline. Replays and deterministic runs write them to `workload_replay_outcomes_path` / `workload_deterministic_outcomes_path`.
- `plgm compare-replays a b` and **Query Analysis > Replay Comparison** in the Web UI match two executions operation by operation. Results are reported per shape and overall: latency deltas, count and checksum mismatches, errors that occur on only one side, missing operations, and the top differing operations, with commands shown when a recording is available. Optional plans per shape come from two trend runs. Exports are JSON and HTML.

**New: Multi-target replay**
- `workload_replay_targets` (2–8 `label=uri` entries, also `--replay-target` on the CLI) runs one replay or deterministic run on every target, `sequential` (default) or `concurrent` (`workload_replay_targets_mode`). Each target gets its own client, workers, stats, outcome file, insights, and trend run, and is compared automatically with the first target.
- `workload_data_fingerprint` (`counts` or `dbhash`) stores each collection's document count and indexes in the recording and checks them on every target before the first operation.

**New: Import captured traffic**
- `plgm import-traffic` and the Web UI convert mongod JSON logs (4.4+), `system.profile` exports, and raw command documents (plain, gzip, or zstd) into a normal recording. Each captured connection becomes a worker, and the original order and timing are kept.
- find, aggregate, insert, update, and delete are converted. Unsupported entries are skipped and counted, and operations that cannot be replayed exactly (server-generated values, dropped options, transactions) are flagged.

**New: Query values in trends**
- `insights_trend_store_query_values` (default off) stores the exact commands of each shape's explained and retained samples, so Trends can show whether two runs used the same query values. Runs replayed from the same recording or generated with the same deterministic fingerprint compare as "same values" without storing any literals. Improved/regressed labels never change.

**Web UI**
- New **Record & Replay** settings tab with browser-style sub-tabs: Seed & Determinism, Record, Replay, Multi-Target, Outcomes, and Import Traffic. Each setting is shown on one row, with the control on the left and an explanation on the right of what happens when it is on and when it is off, plus its config key and environment variable. Validation errors open the tab that holds the setting they name.
- Shape details in Efficiency and Trends open in one shared detail dialog.
- The Launch Workload button floats at the bottom-right without the full-width bar behind it.
- Dashboard cards for the traffic fingerprint and multi-target results; run reports include recording, replay, and per-target sections.

**Compatibility**
- New file formats: `plgm-workload-record/1` (recordings), `plgm-workload-outcomes/1` (outcome files), and `plgm-replay-compare/1` (comparison reports).
- Recordings, outcome files, comparison reports, and trend stores with query values enabled contain real query values. Handle them like production data.
- When `workload_replay_targets` is set, the MongoDB URI is not used. Username, password, and TLS settings apply to every target.
- Record & Replay settings moved from the Workload Configuration tab to the new Record & Replay tab.

**Fixes**
- Fixed a data race when several targets shared one set of collection definitions.

**Testing & Docs**
- Added unit, golden-file, and scale tests for the recording format, compression, backpressure, outcomes, comparison, traffic import, and deterministic generation. Golden tests confirm that the default settings produce unchanged output.
- Added integration tests for recording and replay, deterministic runs and outcomes, and multi-target replay on several mongod instances.
- Added jsdom UI tests for every new setting and its explanation, Replay Comparison, multi-target, traffic import, trend values, and the Record & Replay sub-tabs.
- Documented the features in `README.md`, including "Comparing Two Instances (Upgrade Testing)", "Record and Replay", "Multi-Target Replay", and "Import Captured Traffic". Also updated `INSIGHTS.md`, `TESTING.md`, `config.yaml`, and `plgm --help`.

## v4.9.0 - Multi-Run Trend History, Comparison, and Sharing

**Highlights**

**New: Trend history with labels and pinning**
- Each query shape keeps one workload and one efficiency snapshot per run, newest first. The store keeps the newest `trend_history_runs` unpinned runs (default 5, 1–50); pruning drops the oldest runs and their snapshots.
- Runs get a label from `trend_run_label`, or the default `mongo-<server version>` (`run-<UTC time>` when the version is unknown). Labels can be edited after the run.
- Pinned reference runs (up to 10) do not count toward the limit and are never pruned or expired. Unpinned runs older than `trend_max_age_days` (default 30, `0` = never) are reported as outdated.

**New: Comparison modes and run matrix**
- By default each shape is compared with the previous compatible run, per metric. `trend_default_comparison: pinned` uses the newest pinned run instead.
- The Trends view can compare with any stored run, or show a matrix of up to 8 runs: one column per run with average latency, p95, efficiency score, and impact share, with the current run highlighted. Each pair is gated separately, and cells that are not comparable show the reason. Efficiency, latency, and impact stay separate.
- New endpoint `GET /api/trends/compare?baseline=…|runs=…`.

**New: Export, import, and shared stores**
- Export selected or all runs as JSON (UI, `GET /api/trend-baselines/export`). Import in the UI or with `POST /api/trend-baselines/import`. Imports validate the schema and limits, merge by `run_id` (duplicates skipped), report what was added, skipped, or not kept, and keep the source label. Fields outside the redacted trend schema are ignored.
- Several instances can share one `PLGM_TREND_BASELINE_STORE` file: writes take a lock file, re-read and merge, then replace the file atomically. Run ids include 64 random bits, so they stay unique across machines.
- Run endpoints: `PATCH /api/trend-baselines/runs/<id>` (label, pinned) and `DELETE /api/trend-baselines/runs/<id>`.

**New: Trends & History settings tab**
- Runs to keep, age expiry, store path (`off` disables), default comparison, and default run label, each with a config.yaml key and a `PLGM_TREND_*` environment variable (environment over YAML over default). The tab also has the run list (rename, pin, delete), export/import, and Reset baselines.

**Compatibility**
- Store schema `tb-2` and trend version `tc-2`. A `tb-1` file is migrated on load (each snapshot becomes the first history entry) and rewritten on the next save. Unsupported files are moved aside, never deleted.
- `recorded_at` for new runs now has millisecond precision.
- The file stays under 32 MiB. Typical size is about 0.75 KB per shape per run; see README for the worst case.

**Testing & Docs**
- Added unit tests for history merge and pruning with pinning, expiry, migration from `tb-1`, label defaults, the comparison modes and matrix gate reasons, export/import (round trip, duplicates, invalid, oversized, and unsupported files, redaction), concurrent writers and lock handling, and config, env, and UI wiring.
- Added a multi-run UI fixture and jsdom tests for the Trends & History tab and the matrix view.
- Documented storage, sharing, and settings in `README.md`, `config.yaml`, and `INSIGHTS.md`.

## v4.8.0 - Parallel Initial Data Seeding

**Highlights**

**New: Parallel Seed Writers**
- Added `seed_concurrency` / `PLGM_SEED_CONCURRENCY` to run concurrent `InsertMany` calls within each collection during the SEED phase. Defaults to `1` (serial) and is independent of workload `concurrency`.
- The Web UI exposes **Seed Concurrency** next to **Seed Batch Size** in the Execution / Runtime tab.
- Document generation stays serial, so the `random_seed` sequence is unchanged; batches may finish out of order.
- Memory stays bounded to about `(writers + 1) * seed_batch_size` documents regardless of `documents_count`.
- On the first insert error or cancellation, remaining writers are cancelled and the underlying error is returned. Already accepted writes are not rolled back.

**Testing & Docs**
- Added unit tests for batching, writer concurrency, generated-data integrity, failure, and cancellation, plus config and Web UI wiring tests.
- Added integration tests for serial/parallel seed counts, database routing, and duplicate-key error propagation, and a `BenchmarkInsertRandomDocumentsIntegration` throughput benchmark.
- Documented usage and limitations in `README.md`, `config.yaml`, and `TESTING.md`.

Thanks to @FranzLi347 for the contribution ([#3](https://github.com/Percona-Lab/percona-load-generator-mongodb/pull/3)).

## v4.7.0 - Add post-run query and index analysis, explain settings tab, and trends

This release adds post-run query analysis. Beyond telling you that a query is slow, PLGM now shows what the server did for each query shape: how much it scanned, whether it sorted in memory or spilled to disk, and which index would help.

**Highlights**

**Query analysis**
- Run explain after the workload on representative samples of every
  tracked query shape, including fast ones, within a fixed budget
  (2 x Top N shapes, at most 2 samples each). Updates, deletes and
  $out/$merge pipelines are explained without being applied.
- Add the Query & Index Analysis tab with separate columns: scan
  efficiency (se-1, 0-100), query latency (avg/max/p95/p99, optional
  targets), workload impact, execution overhead (in-memory sort, spill,
  per-sample sort/spill measurements), and $lookup work. Rows open a
  detail panel when clicked.
- Add index recommendations with ordered candidate keys (equality, sort,
  range), checked against listIndexes, with tradeoffs and validation steps.
- Add explain coverage reporting; unexplained shapes are "unassessed",
  never "efficient".
- Add run-to-run trends (tc-1) with persisted redacted baselines,
  /api/trend-baselines, and a Trends tab.
- Include the efficiency view, coverage, and trends in /api/insights,
  Download Summary, and the HTML report.

**Settings and UI**
- Turn post-run explain on by default (insights_explain_enabled: true)
  and move its settings to a new Query Analysis (Explain) tab.
- Add latency targets (insights_latency_target_{avg,p95,p99}_ms) and
  explain efficiency slots (insights_explain_efficiency_mode).
- Compact settings and dashboard layout; live operation-mix total.

**Ordering and identity**
- Keep declared key order for compound indexes, shard keys, and sort
  specifications from loading through execution and explain.
- Shape identity si-3: projection, limit, upsert, and ordered sorts are
  part of the shape.
- Require review of saved definitions with multi-key sorts created by
  earlier versions (contentVersion 2, reviewedSorts confirmations).

**Other**
- Add the query_analysis_demo workload.
- Add CI workflow (make check, test-race, test-ui, integration on
  MongoDB 7.0/8.0) and jsdom UI tests.
- Remove slow_queries[].trend from the insights API.

## v4.6.0 - TLS Client Configuration & Metrics Accuracy

**Highlights**

**New: TLS Client Configuration**
- Added first-class MongoDB TLS client settings for `tlsCAFile` and `tlsCertificateKeyFile`.
- TLS is now enabled automatically when both TLS client files are provided, and disabled when they are not.
- The Web UI now uses file picker inputs for selecting TLS certificate files instead of plain text fields.
- Uploaded certificate files are saved to temporary paths and wired into the active connection configuration.

**Fixes**
- Fixed the live throughput graph so it uses actual elapsed time between samples instead of assuming perfectly timed polling.
- This removes inflated spikes in the final chart when browser timing drifts near the end of a run.

**Testing & Docs**
- Added tests covering TLS config validation, MongoDB URI generation, and TLS file upload handling.
- Updated `config.yaml` and `README.md` to document the new TLS fields and usage.

---

## Release Template

Copy the structure below for the next release and replace the version/title:

## vX.Y.Z - Release Title

**Highlights**

**New: Feature Area**
- Bullet one.
- Bullet two.

**Fixes**
- Bullet one.

**Testing & Docs**
- Bullet one.

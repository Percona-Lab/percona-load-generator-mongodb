# DDL During the Workload

Run schema changes (index builds and drops, collection creation, `collMod`, renames) **while** the workers run, and see what they do to normal traffic. The DDL statements come from a DDL definition file, the same way collections and queries come from their definition files. They run on their own schedule and are not part of the operation mix.

Available from the command line (`config.yaml` or `PLGM_DDL_*`) and in the Web UI (**Schema Changes (DDL)** card, see [Web UI](#web-ui)).

[Back to the main README](../README.md)

## Quick start

1. Write a DDL definition file, for example `resources/ddl/default.json`:

   ```json
   [
     {"label": "build gate index", "database": "airline", "collection": "flights",
      "operation": "createIndex", "keys": {"gate": 1, "flight_date": -1}, "name": "ddl_gate_date",
      "revert": {"after": "2m"}},
     {"label": "swap flights", "database": "airline", "collection": "flights",
      "operation": "renameCollection", "to": "flights_ddl_<seq>", "revert": {"after": "30s"}}
   ]
   ```

2. Turn it on in `config.yaml`:

   ```yaml
   duration: 10m
   ddl_workload:
     enabled: true
     ddl_path: "resources/ddl"
     interval: "60s"
   ```

   Not using the default `airline.flights` workload? Start from the sample for your collection file in `resources/ddl/samples` (see [Sample files](#sample-files)).

3. Run `./bin/plgm`. Each statement is logged as it finishes (`[DDL] createIndex build gate index: airline.flights: ok in 1.42s`), and the final summary has a **DDL DURING THE WORKLOAD** section.

## Settings (`ddl_workload`)

| Setting | Environment variable | Default | Meaning |
|---|---|---|---|
| `enabled` | `PLGM_DDL_ENABLED` | `false` | Run DDL during the workload |
| `ddl_path` | `PLGM_DDL_PATH` | `resources/ddl` | A DDL file, or a directory whose `.json` files are read in name order. There is no built-in fallback: a missing path fails the run |
| `schedule` | `PLGM_DDL_SCHEDULE` | `interval` | `interval`: a statement every `interval`. `count`: `count` statements spread evenly |
| `interval` | `PLGM_DDL_INTERVAL` | `60s` | Time between statement starts |
| `jitter` | `PLGM_DDL_JITTER` | `0s` | Up to this much is added at random to each interval |
| `count` | `PLGM_DDL_COUNT` | `0` | Number of statements with `schedule: count` |
| `start_after` | `PLGM_DDL_START_AFTER` | `30s` | No DDL in the first part of the run, so there is a baseline |
| `stop_before` | `PLGM_DDL_STOP_BEFORE` | `30s` | No new DDL in the last part of the run |
| `order` | `PLGM_DDL_ORDER` | `sequential` | `sequential`: file order, repeating. `random`: picked by `weight` |
| `max_concurrent` | `PLGM_DDL_MAX_CONCURRENT` | `1` | Statements (and reverts) running at the same time. A start waits for a free slot. With 1, a revert never overlaps a statement; MongoDB refuses, for example, a rename while an index builds on the collection |
| `timeout` | `PLGM_DDL_TIMEOUT` | `30m` | Per statement. Separate from `op_timeout_ms`; index builds are slow |
| `on_error` | `PLGM_DDL_ON_ERROR` | `continue` | `stop` ends the run when a statement fails |
| `at_end` | `PLGM_DDL_AT_END` | `wait` | When the workload ends: `wait` for running statements, or `abandon` them (the client stops waiting; the server may finish an index build, which cleanup then drops) |
| `rename_mode` | `PLGM_DDL_RENAME_MODE` | `coordinated` | How renames meet the traffic: `coordinated` or `live`. See [Renames](#renames) |
| `cleanup` | `PLGM_DDL_CLEANUP` | `true` | Drop the indexes, collections, and views the DDL created. Renamed collections are always renamed back |
| `recover_renames` | `PLGM_DDL_RECOVER_RENAMES` | `false` | At startup, rename back a collection a killed run left renamed. See [After a killed run](#after-a-killed-run) |

`start_after` + `stop_before` must be shorter than `duration`. With `iterations` above 1, every iteration runs its own schedule and ends with its own cleanup.

DDL works with every workload type that generates traffic: generic, custom, and oplog workloads, recording ([Recording and replay](#recording-and-replay)), and deterministic traffic, also on several servers ([Deterministic traffic](#deterministic-traffic-and-several-servers)). It cannot be combined with a replay (the replay uses the DDL of its recording) or the raw injector; the run refuses to start.

## Sample files

`resources/ddl/samples` holds one sample per collection file in `resources/collections`, with the same name: `default.json`, `generic.json`, `complex_collection.json`, `multi_collections.json`, and `query_analysis_demo.json`. Together they show every operation. Point `ddl_path` at the one that matches your `collections_path` (the folder `resources/ddl` itself does not read its `samples` subfolder), or in the Web UI add it with **Add a DDL File to the Library**. `resources/ddl/README.md` lists what each sample does and where to put your own files.

## The DDL definition file

A JSON array of statements (or `{"ddl": [...]}`). Unknown fields are refused, so a typo fails instead of being ignored.

| Field | Used by | Meaning |
|---|---|---|
| `database`, `collection` | all | Where the statement runs. For workload collections, the name from the collection definition, also after a rename |
| `operation` | all | One of the operations below |
| `label` | all | Name in the logs and summary. Default: operation and namespace |
| `keys` | `createIndex`, `dropIndex` | Index keys, in order (`{"gate": 1, "date": -1}`) |
| `name` | `createIndex`, `dropIndex` | Index name. Default: generated from `keys` (`gate_1_date_-1`) |
| `to` | `renameCollection` | New name, in the same database |
| `options` | most | Passed to the command: index options (`unique`, `partialFilterExpression`, ...), `create` options, the `collMod` changes, `viewOn` and `pipeline` for a view |
| `weight` | all | How often `order: random` picks it (default 1) |
| `revert` | `createIndex`, `createCollection`, `createView`, `renameCollection` | `{"after": "2m"}`: undo it that long after it finished. Reverts still pending at the end of the iteration run then |

`<seq>` in a name (`tmp_<seq>`, `flights_<seq>`) becomes a number that grows for the whole process, so repeated statements get new names. It is allowed in the name of a collection the file creates and in a rename's `to`.

### Operations and what is refused

PLGM refuses, when the file is loaded, any statement that would break the running workload.

| Operation | Allowed | Refused |
|---|---|---|
| `createIndex` | On workload collections and collections the file creates | A name that belongs to the collection definition |
| `dropIndex` | One named index | `_id_`, the collection definition's indexes, the shard key index, the sequence index, `*` |
| `createCollection`, `createView` | Any name that is not a workload collection | A workload collection's name |
| `collMod` | Workload collections and collections the file creates | `revert` (there is no automatic undo). A validator that rejects documents gets a warning |
| `renameCollection` | Workload collections, in the same database | `dropTarget: true`, another database, a `to` that is another workload collection, time-series collections, sharded collections before MongoDB 5.0 |
| `dropCollection` | Only collections this DDL workload created in the same run, picked by the same `collection` pattern as the `createCollection`/`createView` (the newest one first) | Any workload collection, any collection the file does not create |
| anything else | | `dropDatabase`, `drop`, `dropIndexes`, arbitrary commands |

A statement on a collection the file creates (`tmp_<seq>`) goes to the newest collection created from that pattern; with none yet it is logged as skipped.

## Renames

The workers keep using the names from the collection and query definitions. PLGM keeps a map from each of those names to the collection's current name, and every operation reads it.

With `rename_mode: coordinated`, traffic to the collection pauses briefly while it is renamed:

1. The rename closes the collection's gate. Operations already running on it finish; new ones wait.
2. `renameCollection` runs (`dropTarget: false`), and the map gets the new name.
3. The gate opens; waiting operations run against the new name.

So no operation fails and none reaches the old name. (An insert into the old name would silently create a new, empty collection there.) The wait counts in the operations' latency, and the summary shows how long each rename paused traffic. Transactions and aggregations can touch any collection, so they wait for every rename. Aggregation stages that name a renamed collection (`$lookup`, `$graphLookup`, `$unionWith`, `$out`, `$merge`) get its current name.

Stats, insights, and query shapes keep the name from the definitions, so runs with and without renames compare.

A collection the DDL file renames never uses the optimized insert/find path, whose prebuilt commands carry the collection name.

With `rename_mode: live` there is no gate and no pause: the map gets the new name right after `renameCollection` returns, and operations already running, or that read the old name a moment before, use the old one. Reads and updates there fail or find nothing (counted as errors), and an insert or upsert creates a new collection under the old name: a **stray**. At the end of the run, before the original collection is renamed back, strays are counted (with their documents) and dropped, or listed with `cleanup: false`. A stray left under a name the collection must get back is always dropped, so the rename back can succeed. Use live mode to see what an application without coordination would see.

MongoDB does not update views when their collection is renamed; a view on a renamed collection gets a warning when the file is loaded.

## End of the run

When the workers stop:

1. Running statements finish (`at_end: wait`) or are abandoned.
2. Pending reverts run.
3. Every renamed collection is renamed back to its original name.
4. Stray collections (live mode) are dropped, with `cleanup: true`, or listed.
5. With `cleanup: true`, the collections, views, and indexes the DDL created are dropped. Indexes that existed before are never dropped. With `cleanup: false` they stay and the summary lists them.

This also happens when the run is stopped (Ctrl+C) or fails.

## Web UI

The **Schema Changes (DDL)** card (Workload settings, Advanced level; Generic, Custom, Record, and Oplog modes) has the same settings.

![Schema Changes (DDL) card with a DDL definition selected: 6 statements, spread evenly, coordinated renames](../images/settings_ddl.png)
 DDL files live in the definition library: **Add a DDL File to the Library** checks a file with the same rules as the command line (refused statements are rejected) and saves it; the list then offers it, with a statement count. The card's checkbox decides: a run without it runs no DDL, also when `config.yaml` turns `ddl_workload` on (the card starts from that setting).

Before setup, the same leftover check as on the command line runs. The settings and the definition used are recorded with the run: Completed Runs shows a line with the statements, failures, renames, and strays, and Compare Runs lists the DDL settings. Saved run settings include the card.

## After a killed run

If the process is killed mid-run, a renamed collection can stay renamed. At the next start, before setup, PLGM checks each collection the file renames: when it is missing and a collection with a rename target's name exists (`flights_ddl_3`), the run stops and names it. Rename it back yourself, or set `recover_renames: true` to let PLGM rename it back (only when exactly one collection matches). Temporary collections from a killed run are not removed.

## Reading the summary

```
  DDL DURING THE WORKLOAD
  --------------------------------------------------
  STATEMENT              OPERATION         RUNS  OK  ERRORS  SKIPPED  P50     MAX
  build gate index       createIndex       5     5   0       0        1.41s   1.62s
  swap flights           renameCollection  5     5   0       0        6ms     9ms
  swap flights (revert)  renameCollection  5     5   0       0        5ms     8ms
  Renames:
    +1m30s  airline.flights -> airline.flights_ddl_1 (traffic paused 14ms)
  Cleanup:
    dropIndex airline.flights ddl_gate_date: ok
```

DDL is not counted in Total Ops, Avg Rate, or the latency table.

### Latency during DDL

The next section compares the operations that overlapped DDL with the rest of the run:

```
  LATENCY DURING DDL
  --------------------------------------------------
  Latency during DDL vs the rest of the run (DDL ran 0.1s, <1% of the workload time):
  TYPE    DURING OPS  AVG     P95      P99      OUTSIDE OPS  AVG     P95      P99      P99 CHANGE
  total   232         4.45ms  14.00ms  20.00ms  65933        3.62ms  11.00ms  16.00ms  +25%
  find    142         2.79ms  10.00ms  18.00ms  39534        2.77ms  13.00ms  17.00ms  +6%
  insert  13          8.18ms  20.00ms  20.00ms  3260         4.95ms  7.00ms   10.00ms  +100%
  update  39          5.92ms  19.00ms  19.00ms  13248        4.12ms  6.00ms   8.00ms   +138%
  An operation counts as during DDL when it overlapped a running statement or scheduled revert. p95/p99 are whole milliseconds.
```

With short statements few operations fall inside DDL, so their p99 is close to their maximum: compare the counts before reading much into the change.

An operation counts as during DDL when it overlapped a running statement or a scheduled revert: one was running when it finished, or the last one ended after it started. The renames back and the cleanup after the workers stop are not counted. "DDL ran" is the time at least one statement or revert ran, as a share of the time workers ran. p95 and p99 are whole milliseconds, like the main latency table; the change compares p99, and is `n/a` when one side has no operations.

### Web UI

The live charts mark each statement with a line (`DDL <label>`), failures in red (`DDL failed: <label>`), and the end of statements that ran 2 seconds or more (`DDL done: <label> (12.4s)`). Scheduled reverts are marked `DDL revert <label>`. The **Schema changes (DDL)** card under the charts shows the statement table and the latency comparison while the run goes on, and for stored runs.

The HTML report has a **Schema Changes (DDL)** section (settings, counts, time under DDL, statement table, latency comparison), also for stored runs. Download Summary has a `ddl` object with the same data. Completed Runs adds the total p99 change during DDL.

## Recording and replay

A run that records its workload (`workload_record_enabled`, or the Web UI's **Record** task) with `ddl_workload` on keeps the DDL in the recording: the statements and settings in the header, and a line for every statement the run started, at its time in the run. Such a recording has the format `plgm-workload-record/2`; recordings without DDL stay `plgm-workload-record/1`, and older PLGM versions refuse a `/2` file instead of replaying it without its DDL.

A replay repeats that DDL **only in timed mode** (`workload_replay_mode: timed`, Web UI: Replay Mode > **Timed**):

- Each statement runs at the moment it ran in the recording, so it lands among the same operations. Reverts follow their `revert.after` delays, renames are handled the way the recording did (`coordinated` or `live`), and at the end of each recorded iteration renamed collections get their names back and, with the recorded `cleanup`, what the DDL created is dropped.
- Expect the same pauses and latency spikes as the recorded run. If the target falls behind (lag), operations run late but the DDL still runs on the recorded clock.
- The summary, the dashboard markers, and the latency-during-DDL comparison work as in a normal run. The commands hash still compares: DDL is not part of it.

A `per_worker` replay of a recording with DDL is refused before setup, with a message that says to use timed mode: `per_worker` sends operations as fast as the target allows, so the same DDL would land among different operations each time. In the Web UI the recording list marks such recordings ("schema changes (DDL): Timed only"), a tip under Replay Mode explains what will happen, a **Use Timed** button switches the mode, and Launch stays blocked until it is Timed.

Turn `ddl_workload` off for the replay itself: the replay uses the recording's DDL. With `workload_replay_ops: reads_only` the DDL is not replayed (the target keeps its schema and data).

On several targets (`workload_replay_targets`, sequential or concurrent), every target replays the DDL on its own: its own name map, gates, and scheduler, on the same recorded clock. Before its data is prepared, each target is checked for collections a killed run left renamed (`recover_renames` applies to each); a target with leftovers fails, the others still run.

## Deterministic traffic and several servers

With `workload_deterministic` (Web UI: generated traffic on **Several servers**), every server runs the same DDL: the schedule and the statement picks come from `random_seed`, so each server gets the same statements at the same times, with its own name map and gates. Each server is checked for leftovers of a killed run before its data is prepared. Renamed collections never take the fast insert and find path, on every server alike, so the traffic fingerprints still match. Deterministic workers repeat their operations until `duration` ends, so the DDL schedule covers the whole run.

## DDL with oplog workloads

An oplog workload runs DDL like any other workload:

- **The oplog's own schema changes:** `plgm oplog import --ddl` (command line) or **Run the Oplog's Schema Changes During the Workload** when creating an oplog workload in the Web UI writes them as a DDL file (the Web UI saves it to the library as "<workload> (DDL)" and turns on Schema Changes (DDL) with it when the workload is chosen), run once each in oplog order. Changes this feature refuses, and those that would store values from the oplog (validators, view pipelines), are listed and not written. See [Oplog workloads](./oplog-workloads.md#schema-changes-during-the-run).
- **Any DDL file:** turn on Schema Changes (DDL) and choose a DDL file from the library (Web UI), or add a `ddl_workload` section to the generated `settings.yaml` (command line). The statements are checked against the oplog workload's collections like any DDL file.

## Sharded clusters

DDL runs through `mongos` like any command. On a sharded collection (`shardConfig`), renames need MongoDB 5.0 or later; the collection keeps its shard key when it is renamed and renamed back. Index builds and drops, temporary collections, `collMod`, and both rename modes were tested on a two-shard MongoDB 8.0 cluster, as were timed replay and deterministic traffic with DDL on a sharded cluster and a replica set at the same time.

## Limitations

- A recording with DDL replays only in timed mode (on one or several targets).
- With deterministic traffic, statements run on the same clock on every server, so they can land among different operations on a fast and a slow server; compare their latency during DDL, not individual operations.
- The latency comparison is by overlap in time, not by collection: an operation on a collection the DDL did not touch also counts as during DDL.

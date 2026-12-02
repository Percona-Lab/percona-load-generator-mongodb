# Oplog Workloads

Build a workload from the writes in a MongoDB oplog, then run it against any server to see how fast it handles that write traffic. PLGM reads which collections were written, which fields each insert, update, and delete touched, and how often each one ran. It does not keep any value from the oplog: every value is generated when the workload runs.

An oplog workload runs like any custom workload. The only difference is where the collection and query definitions come from: PLGM writes them from the oplog instead of you writing them.

[Back to the main README](../README.md)

- [What PLGM takes from the oplog](#what-plgm-takes-from-the-oplog)
- [Export an oplog](#export-an-oplog)
- [Run an oplog workload in the Web UI](#run-an-oplog-workload-in-the-web-ui)
- [Run an oplog workload from the command line](#run-an-oplog-workload-from-the-command-line)
- [What a run does](#what-a-run-does)
- [The generated definitions](#the-generated-definitions)
- [Reports](#reports)
- [Limitations](#limitations)

---

## What PLGM takes from the oplog

| Taken from the oplog | Not taken |
| :--- | :--- |
| Database and collection names (never changed) | Any field value, `_id`, or timestamp |
| Field names, types, sizes, and how many distinct values a field has | Field names that are data (for example emails used as keys): those sub-documents are generated without their keys |
| Each update shape: the fields it sets and unsets | The order of the operations |
| How often each insert, update, delete, and transaction ran, per collection | Schema changes (DDL): create, drop, rename, collMod, and so on are counted and listed, not run |
| Indexes the oplog creates (`createIndexes`, index builds) | Reads: an oplog holds writes only |

Partial index filters keep no values either: an equality on a field PLGM generates as a category becomes the matching generated value; any other filter is dropped and the index is created without it (the report lists it).

## Export an oplog

The oplog is the `local.oplog.rs` collection of a replica set member. Reading it needs read access to the `local` database.

```bash
# Everything the oplog holds
mongodump --uri "mongodb://user@host:27017/?authSource=admin" -d local -c oplog.rs --out dump

# One hour (timestamps are seconds since the epoch)
mongodump --uri "..." -d local -c oplog.rs --out dump \
  --query '{"ts": {"$gte": {"$timestamp": {"t": 1764000000, "i": 0}}, "$lt": {"$timestamp": {"t": 1764003600, "i": 0}}}}'
```

Use `dump/local/oplog.rs.bson`. PLGM also reads Extended JSON exports (`bsondump`, `mongoexport`; one document per line or one array), and gzip or zstd files. For a sharded cluster, export the oplog of every shard and give PLGM all the files.

PLGM streams the file: memory use stays the same however large the oplog is (a few MiB for millions of entries).

## Run an oplog workload in the Web UI

1. Start the UI (`./plgm --webui`) and choose **Run oplog workload**.
2. In **Oplog Source**, choose **Import an oplog**, pick the file(s), and click **Scan**. A table lists every namespace with its inserts, updates, deletes, transactions, and the schema changes that will not be run.
3. Tick the namespaces to include (the filter box and **Select all** / **Select none** help with many), give the workload a name, and click **Create workload**. The workload is saved and selected.
   - With **Advanced** on, **Index definitions** adds indexes created before the oplog starts: a JSON object of namespace to `getIndexes()` output. The help text shows a `mongosh` one-liner that writes it.
4. Read **Oplog Workload Summary**: the collections with their share of the operations and the documents seeded, the update and delete shapes, the operation mix, and the **DDL not used** list.
5. The operation mix, transactions, **Drop Collections First**, and **Seed documents** are filled in from the oplog. Change them if you want; set the workers and duration in **Workload Control**.
6. Click **Launch Workload**. PLGM asks you to confirm before it drops and re-creates the collections on the target.

Saved oplog workloads are listed under **Use a saved workload** (newest first). **Delete** removes one and the collection and query definitions it created, unless another saved workload uses them. Completed runs keep their results.

The uploaded oplog is kept on the PLGM server only until the workload is created (at most one hour, and never after the UI shuts down). The definitions are stored in the [definition library](./workloads.md#where-definitions-are-stored); the saved workloads list is `oplog_workloads.json` next to it.

## Run an oplog workload from the command line

```bash
# List the namespaces in the oplog
./plgm oplog scan dump/local/oplog.rs.bson

# Build the workload for some of them
./plgm oplog import --namespaces shop.orders,shop.customers --out shop-workload dump/local/oplog.rs.bson

# Run it
PLGM_URI="mongodb://user:pass@target:27017" ./plgm --config shop-workload/settings.yaml
```

`oplog import` writes four files to `--out`:

| File | Contents |
| :--- | :--- |
| `collections.json` | One collection definition per namespace: fields, indexes, documents to seed, weight, and operation mix |
| `queries.json` | The update and delete shapes, weighted by how often they ran |
| `settings.yaml` | A complete run configuration pointing at the two files: mix, transactions, drop and seed on, 4 workers, 60 s |
| `report.json` | Counts and names only: what was converted, skipped, and not run |

Flags of `oplog import`:

| Flag | Description |
| :--- | :--- |
| `--namespaces` | Required. Comma-separated `db.collection` or `db.*`. |
| `--out` | Directory to write to (default `plgm_oplog_workload`). An existing directory may hold only these files. |
| `--indexes FILE` | Index specs by namespace, for indexes created before the oplog starts: `{"db.coll": [getIndexes() output], ...}` |
| `--source-uri URI` | Read the index definitions of the selected namespaces from that server. It runs only `listCollections` and `listIndexes`; it never reads documents. |

**Sharing a workload without sharing data:** run `plgm oplog import` where the data lives and send only the output directory. The oplog never leaves those systems, and the directory contains no value from it.

## What a run does

Every run of an oplog workload:

1. Drops and re-creates the selected collections (if **Drop Collections First** is on, the default) and creates their indexes.
2. Seeds each collection with as many generated documents as the oplog updated or deleted there (estimated with a fixed-size counter). Collections the oplog only inserted into start empty.
3. Runs as fast as the server allows (no rate limit) for the duration:
   - Each collection is picked as often as it was written in the oplog, and gets its own insert/update/delete mix.
   - Transactions run at the oplog's share, with 1 to N operations each (N set so the average matches the oplog), drawn from each collection's own mix.
   - Every update and delete targets an existing (seeded or inserted) document.
   - Inserts are sent one document at a time, as in the oplog.

## The generated definitions

The definitions use the normal [custom workload format](./workloads.md#custom-workloads), plus a few optional fields any custom workload can use:

| Field | Where | Meaning |
| :--- | :--- | :--- |
| `documentsCount` | collection | Documents seeding inserts into this collection, instead of `documents_count` (0 seeds none). |
| `weight` | collection | How often the collection is picked, relative to the others. |
| `operationMix` | collection | `{"insert": 50, "update": 46, "delete": 4}`: the operation types of this collection (sum 100). A collection with its own mix sends inserts and finds one by one, without the optimized batches. |
| `weight` | query | How often the query is picked among the queries of its operation and collection. |
| `maxAgeSeconds` | `date` field | Dates at most this many seconds old. Set to half the TTL for fields under a TTL index, so the server does not expire seeded documents during the run. |
| `"<generated>"` | update value or filter value | A value generated from the collection definition's field at that path. In a filter it takes the value of an existing document when one is used. |

Values are generated from what the oplog shows about each field: fields with a few repeating values become a category (`value_1`, `value_2`, ...) with the same number of values; common names (`email`, `first_name`, `city`, ...) get realistic generators; numbers keep their order of magnitude; strings keep their average length; arrays keep their average size; fields under a unique index always get distinct values.

## Reports

- The dashboard, Completed Runs, and stored runs name the run **Oplog workload**.
- The HTML report has an **Oplog Workload** section: workload, files, namespaces, mix, documents seeded, indexes created during setup, update and delete shapes, and the schema changes not run.
- **Download Summary** includes `oplog_workload` with the same details.

## Limitations

- An oplog holds writes only, so the workload has no reads.
- Every update and delete filters on `_id` (plus the shard key when the oplog has it). An `updateMany` in the application appears in the oplog as one update per document.
- `$inc`, `$push`, and other operators appear in the oplog as the resulting `$set`, so the workload sends `$set`. Array truncations have no `$set` form and are left out.
- Operations follow the oplog's mix, not its exact order.
- Seeded collections hold only the documents the oplog touched, so they are smaller than production and more of the data fits in cache.
- Generated values match types, sizes, and how many distinct values a field has, not the content: compression ratios and skewed value distributions are approximate.
- Validators and collection options (capped, collation, time series) are not re-created.
- Up to 50 update and delete shapes per collection are kept (the most frequent); the rest are counted in the report.

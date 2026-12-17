# DDL definition files

A DDL definition file lists schema changes (index builds, renames, temporary
collections, views, `collMod`) that PLGM runs **while** the workload runs.
See [DDL During the Workload](../../docs/ddl-workloads.md) for every field and rule.

## Where to put a file

| How you run PLGM | Where the file goes |
|---|---|
| Command line | Any path. Set `ddl_workload.ddl_path` in `config.yaml` (or `PLGM_DDL_PATH`) to the file, or to a folder: every `.json` file in that folder is read, in name order. Subfolders are not read. The default is this folder, `resources/ddl`, which holds `default.json` (for the default `airline.flights` workload). |
| Web UI | **Workload execution > Schema Changes (DDL)** (Advanced): **Add a DDL File to the Library**, then choose it in **DDL Definition**. |

A file must match the collections of the workload: statements on a collection
the workload does not use (and the file does not create) are refused when the
run starts.

## Samples

`samples/` has one file per collection file in `resources/collections`, with
the same name. Copy the one for your workload, or point `ddl_path` at it:

| Sample | Collections | Shows |
|---|---|---|
| `samples/default.json` | `airline.flights` (default workload) | index with `partialFilterExpression`, temporary collection with an index, then dropped; view; rename |
| `samples/generic.json` | `generic.sample` | index; `collMod` hiding an index, then `dropIndex`; rename |
| `samples/complex_collection.json` | `shop.orders` | nested and multikey indexes; capped temporary collection with a validator (`collMod`); rename |
| `samples/multi_collections.json` | `ecommerce.orders`, `ecommerce.customers`, `analytics.daily_rollups` | statements on several databases; rename; `$group` view |
| `samples/query_analysis_demo.json` | `query_analysis_demo.orders` | the indexes the demo's slow queries lack, built during the run, so the latency drop shows in the dashboard |

For example, the generic workload with its sample:

```yaml
default_workload: false
collections_path: "resources/collections/generic.json"
queries_path: "resources/queries/generic.json"
ddl_workload:
  enabled: true
  ddl_path: "resources/ddl/samples/generic.json"
  schedule: count
  count: 5
```

## File format

A JSON array of statements:

```json
[
  {
    "label": "build gate and date index",
    "database": "airline",
    "collection": "flights",
    "operation": "createIndex",
    "keys": { "gate": 1, "flight_date": -1 },
    "name": "ddl_gate_date",
    "revert": { "after": "2m" }
  }
]
```

- `operation`: `createIndex`, `dropIndex`, `createCollection`, `createView`, `collMod`, `renameCollection`, or `dropCollection`.
- `revert`: undo the statement that long after it finished (drop the index or collection, rename back).
- `<seq>` in a name (`ddl_tmp_<seq>`) becomes a growing number, so repeated statements get new names.
- Statements that would break the workload are refused: dropping a workload collection or one of its defined indexes, `dropDatabase`, arbitrary commands.
- When the run ends, everything the file created is dropped and renamed collections get their names back.

The renames in the samples of sharded collections (`default.json`, `generic.json`) need MongoDB 5.0 or later.

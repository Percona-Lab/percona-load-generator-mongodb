# Trends and History

PLGM keeps a short history of your runs so you can see what moved between them: a new MongoDB version, a new index, or a configuration change. Each finished run stores one redacted snapshot per query shape. You compare against the previous run, a pinned reference run, or up to eight runs side by side.

Trends need the post-run query analysis. See [Query and Index Analysis](./query-analysis.md).

[Back to the main README](../README.md)

- [Configure trend history in the Web UI](#configure-trend-history-in-the-web-ui)
- [Compare runs in the Web UI](#compare-runs-in-the-web-ui)
- [Where history is stored](#where-history-is-stored)
- [Completed run dashboards](#completed-run-dashboards)
- [History, labels, and pinning](#history-labels-and-pinning)
- [Comparison](#comparison)
- [Sharing](#sharing)
- [Size](#size)
- [Settings reference](#settings-reference)
- [Store query values](#store-query-values)
- [Reset, delete, and migration](#reset-delete-and-migration)

---

## Configure trend history in the Web UI

1. Start the UI with `./plgm --webui`, choose a task, turn on **Advanced**, and open the **Trends & history** category.
2. Under **Trend History**, set:
   - **Runs to keep**: how many unpinned runs to keep (default 5, up to 50).
   - **Age expiry (days)**: unpinned runs older than this are shown as outdated and not compared (default 30, `0` = never).
   - **Default comparison**: **Previous compatible run** (default) or **Newest pinned reference run**.
   - **Store path**: leave empty for the default location, enter a file path to use another file, or `off` to turn history off.
   - **Store query values**: leave off unless you need to check whether two runs used the same values. See [Store query values](#store-query-values).
3. Make sure **Query analysis > Post-Run Explain > Enable Post-Run Explain Sampling** is on (the default).
4. Click **Launch Workload**. When the run finishes, it is added to the history.

![Trends & history: Trend History settings](../images/settings_trends.png)

### Label your runs

The label is how you find a run later in **Stored Runs**, **Compare Runs**, and the Trends picker.

1. Before each run, type a label in **Run label**, next to **Launch Workload**. It is on every task and does not need **Advanced**.
2. Read the line under the box. It says what the run is saved as, for example `This run is saved as "T1-cpu"`. For a **Sweep**, each level is saved as `<label> - <N> workers`.
3. The label stays in the box for the next run. If the line turns red ("Same label as your last run"), change it before you launch a different test.
4. Leave the box empty to use `mongo-<server version>` (`Sweep <date and time>` for a sweep).
5. To fix the label of a finished run, use **Rename** in **Stored Runs**, below.

**Runs to keep** defaults to 5. A sweep stores one run per level, so raise it before a long sweep, or the earliest levels are deleted.

### Manage stored runs

The **Stored Runs** list in the same category shows every run with its label, server version, age, and source.

![Stored Runs: label, server, age, pin, and delete](../images/stored_runs.png)

- **Rename** a run: edit the label and click **Rename**.
- **Pin** a run you want to keep as a reference, for example "7.0 baseline" or "before the new index". Pinned runs never get cleaned up. You can pin up to 10.
- **Delete** a run: click **Delete**, then **Confirm delete**.
- **Export**: tick the runs and click **Export selected**, or click **Export all**. You get a JSON file you can send to a colleague.
- **Import**: choose a file next to **Import** and click **Import file**.
- **Refresh** reloads the list. **Reset baselines** clears all runs.

## Compare runs in the Web UI

A [concurrency sweep](./concurrency-sweep.md) stores one run for each worker count, so raise **Runs to keep** to at least the number of counts.

This compares query shapes. To put the throughput and latency charts of several runs or servers on top of each other, use the **Compare Runs** tab: see [Compare Runs](./compare-runs.md).

1. After a run, open **Query & Index Analysis > Trends** on the dashboard.
2. Use **Compare with** to choose the baseline: the previous compatible run, the newest pinned run, or any stored run.
3. Use **Show** to filter the rows by verdict (improved, regressed, not comparable, and so on).
4. Click a shape to open its detail dialog.
5. To compare several runs at once, open **Compare several runs (matrix)**, select up to 8 runs in **Runs (up to 8)**, and click **Show matrix**. Each column is one run, with average latency, p95, efficiency score, and impact share; the current run is highlighted.

The example below is two runs of the [demo workload](./query-analysis.md#try-it-with-the-demo-workload), both labeled `demo`. Between them, an index on `customer_email` was added:

![Trends: the updateOne on customer_email improved, the rest show no material change](../images/trends_compare.png)

How to read a row:

- **Baseline** says which earlier run the shape is compared with, and whether that comparison is valid (`comparable`).
- **Scan efficiency**, **Latency**, and **Impact** each get their own verdict. They're never combined.
- `IMPROVED` / `REGRESSED` appear only for a big enough change: 15 points of scan efficiency, or 1 ms and 20% of average latency. Below that you see `NO MATERIAL CHANGE` with the numbers.
- `LARGER SHARE` / `SMALLER SHARE` under Impact means the shape now takes more or less of the total operation time. When one slow shape gets fast, the others get a larger share even if they didn't change.
- `INSUFFICIENT EVIDENCE` or `NOT COMPARABLE` means there wasn't enough data, or something changed (plan, server version, explain coverage). The text says which.

In the example, the email update went from scan efficiency 0 to 100 and from 81.71 ms to 1.25 ms on average. Its share of operation time dropped from 74.6% to 5.7%, so every other shape shows a larger share.

These verdicts are rules of thumb. Cache state, data size, and other load can move the numbers too.

## Where history is stored

Post-run trend history (the **Trends** view under Query & Index Analysis) is stored in a local JSON file, `trend_baselines.json`, in the user config directory, next to `definitions.json`:

```bash
~/.config/plgm/trend_baselines.json                         # Linux
~/Library/Application Support/plgm/trend_baselines.json     # macOS
```

Each finished run adds one snapshot per query shape, newest first. A snapshot holds bounded, redacted summaries only (scores, counts, latencies, plan stage names, index names, server version, and sampling/workload settings), never query text, literals, or the connection URI (literal query values are kept only when **Store query values** is on; see below). Override or disable it in the UI (**Store path**), with `trend_baseline_store` in `config.yaml`, or with:

```bash
export PLGM_TREND_BASELINE_STORE=/path/to/plgm-trend-baselines.json
export PLGM_TREND_BASELINE_STORE=off   # no history and no trend comparison
```

## Completed run dashboards

The **Completed Runs** list is the dashboard for a finished run: charts, latency, operation counts, the redacted configuration, and the query-analysis report when that report was built before the process exited. It is not the trend-baseline file. Trend comparison still uses `trend_baselines.json`.

Dashboards are one JSON file per run, schema `rd-1`, mode `0600`, in a `run_dashboards` directory next to the trend file:

```bash
~/.config/plgm/run_dashboards/                         # Linux
~/Library/Application Support/plgm/run_dashboards/     # macOS
```

A custom `trend_baseline_store` such as `/data/trends.json` uses `/data/run_dashboards`. Setting the trend store to `off` turns off trend comparison only. Dashboards still use the default directory above. The list reports the directory it is using.

The same retention settings apply: `trend_history_runs` (default 5, range 1–50) is how many unpinned dashboards are kept, newest first. Up to 10 pinned dashboards are kept beyond that. `trend_max_age_days` (default 30, `0` = never) marks an unpinned dashboard outdated; age alone does not delete it. Count pruning deletes unpinned files past the keep limit. A damaged or older file stays on disk, is listed with an error, and is not deleted and not counted as a good run. Remove that file yourself if you do not want it in the list.

Files do not include the password, username, TLS file paths, or userinfo embedded in a URI. Target URIs are omitted; the file keeps target labels and a count. Query values are included only when **Store query values** is on, because that is the insights document already stored for trends. Chart samples keep the newest 3600 points (about 30 minutes at the default 500ms refresh). A run that ends before query analysis is built reopens without that analysis; the gap is labeled, not filled with zeros. A run that never started execution has no duration.

`GET /api/run-history` lists runs. `GET /api/run-history/{id}` returns one dashboard. `GET /api/run-history/{id}/report` opens the HTML report from the stored snapshot in the browser (add `?download=1` to download it). `PATCH /api/run-history/{id}` with `{"pinned": true}` or `{"pinned": false}` changes the pin. These routes do not start a workload.

In Docker or Kubernetes, mount the `plgm` config directory, or the parent of a custom trend-store path, on a volume. The container's writable layer is discarded when the container is removed, and the dashboard files go with it. See [Docker and Kubernetes](../k8s_and_docker.md#6-keep-completed-run-dashboards).

## History, labels, and pinning

The store keeps the newest `trend_history_runs` unpinned runs (default 5); older runs and their snapshots are pruned. Every run has a label: `trend_run_label` if set, otherwise `mongo-<server version>`, or `run-<UTC time>` when the version is unknown. Rename a run later in **Trends & History**. Pin a run to keep it as a reference: pinned runs (at most 10) do not count toward `trend_history_runs`, are never pruned, and never expire. Unpinned runs older than `trend_max_age_days` (default 30; `0` = never) stay stored but are reported as `outdated` instead of compared.

## Comparison

By default each shape is compared with the previous compatible run: for each metric, the newest earlier snapshot that passes the compatibility gates. The Trends view can instead compare every shape with a chosen run or with the newest pinned run, or show a matrix of the current run and up to 8 stored runs (one column per run with average and p95 latency, efficiency score, and impact share, the current run highlighted). Each pair is gated separately; when a pair is not comparable, the cell shows the reason. Efficiency, latency, and impact are never combined. The same views are available from `GET /api/trends/compare?baseline=previous|pinned|<run id>` or `GET /api/trends/compare?runs=<id>,<id>` (matrix); both use the last finished run.

Trends compare shapes across runs heuristically; they cannot tell whether two runs sent the same operations. For an exact A-vs-B comparison, use [Record and Replay](./record-and-replay.md).

## Sharing

Export selected runs (or all) from **Trends & history** (settings), or with `GET /api/trend-baselines/export?runs=<id>,<id>&source=<label>`. Import a file in the same place (or `POST /api/trend-baselines/import`, multipart field `file` or a raw JSON body). Imports must use the current schema (`tb-2`) and stay within the limits (32 MiB, 64 runs, 500 shapes). Runs are merged by `run_id`: duplicates are skipped, and the result lists what was added, skipped, or not kept (pruned by `trend_history_runs`). Imported runs show their source label. Only the redacted trend fields are read; anything else in the file is ignored and reported. Run ids combine a UTC timestamp, a run counter, and 64 random bits, so they stay unique across machines.

Several instances can share one store file (for example on a shared volume). Every write takes a lock file (`<store>.lock`), re-reads the file, merges its change, and replaces the file atomically. A lock older than 30 seconds is treated as stale.

## Size

Snapshots average about 0.75 KB per shape per run, so a full 500-shape store with 5 runs is about 2 MB, and the maximum of 60 runs (50 unpinned plus 10 pinned) is about 23 MB. Every text field is bounded, so the theoretical worst case would be larger. A hard cap keeps the file at most 32 MiB: past it, the oldest unpinned runs are dropped first (never the newest run or a pinned run), then the least recently seen shapes.

## Settings reference

| Setting | config.yaml | Environment | Default | UI (Trends & history) |
|---|---|---|---|---|
| Runs to keep (unpinned) | `trend_history_runs` | `PLGM_TREND_HISTORY_RUNS` | `5` (1–50) | Runs to keep |
| Age expiry in days | `trend_max_age_days` | `PLGM_TREND_MAX_AGE_DAYS` | `30` (`0` = never, max 3650) | Age expiry (days) |
| Store path | `trend_baseline_store` | `PLGM_TREND_BASELINE_STORE` | user config dir; `off` disables | Store path |
| Default comparison | `trend_default_comparison` | `PLGM_TREND_DEFAULT_COMPARISON` | `previous` (or `pinned`) | Default comparison |
| Run label | `trend_run_label` | `PLGM_TREND_RUN_LABEL` | `mongo-<version>` / `run-<time>` | Run label |
| Store query values | `insights_trend_store_query_values` | `PLGM_INSIGHTS_TREND_STORE_QUERY_VALUES` | `false` | Store query values |

Precedence is environment over config.yaml over the default. Values set in the UI apply to the run they start. Non-numeric or negative numeric environment values (and a run count of 0) are ignored. Out-of-range YAML values are clamped to the maximum or replaced with the default, and an unknown comparison mode means `previous`. The UI rejects out-of-range values before the run starts.

## Store query values

On: each run also stores the exact commands of each shape's explained samples (plus up to 8 retained samples), so Trends can show whether two runs used the same query values; this never changes the improved/regressed labels. The baseline file, exports, Download Summary, and HTML report then contain real query values (up to 16 KiB per sample, 1 MiB per run). Off (default): only redacted shapes and metrics are stored, as described above.

Runs replayed from the same recording, or generated with the same deterministic fingerprint, compare as "same values" without storing any literals. See [Record and Replay](./record-and-replay.md).

## Reset, delete, and migration

Use **Reset baselines** (Trends view or the Trends & history settings, or `DELETE /api/trend-baselines`) to clear all runs; `DELETE /api/trend-baselines/runs/<id>` removes one, and `PATCH` with `{"label": "...", "pinned": true}` renames or pins it. A `tb-1` file from an earlier version is migrated on load: each stored snapshot becomes the first history entry, and the file is rewritten as `tb-2` on the next save. An unreadable or unsupported file is moved aside (renamed with a `.corrupt-` or `.unsupported-` suffix), never deleted.

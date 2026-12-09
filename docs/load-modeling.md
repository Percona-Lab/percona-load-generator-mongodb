# Load Modeling

Real applications don't run at a fixed number of threads hitting random documents. PLGM can shape load over time, pace clients, skew access toward hot documents, show tail-latency drift over the run, and build a starting workload from your query logs.

[Back to the main README](../README.md)

- [Load Profiles (load shaping)](#load-profiles-load-shaping)
- [Think Time / Pacing](#think-time--pacing)
- [Access-Pattern Skew](#access-pattern-skew)
- [Latency Heatmap Over Time](#latency-heatmap-over-time)
- [Schema Inference from Query Logs](#schema-inference-from-query-logs)

---

## Load Profiles (load shaping)

Instead of a constant worker count, you can ramp, step, spike, or oscillate
concurrency over the run. The worker pool is sized to the profile's peak, and a
controller gates how many workers are active at any moment. The live target and
active worker counts are exposed in `/api/stats` (`concurrencyTarget`,
`concurrencyActive`).

**In the Web UI:**

1. Choose **Run generic workload** or **Run custom workload**, then find **Workload Control** in **Basic settings**.
2. Set **Duration (e.g. 60s, 5m)** for the whole run.
3. Pick a **Load Profile**. The fields for that profile appear:
   - **Fixed**: **Concurrency (Active Workers)**.
   - **Ramp**: **Start Workers**, **End Workers**, **Ramp Over (e.g. 30s)**.
   - **Step**: **Steps**, a JSON array such as `[{"workers": 5, "duration": "30s"}, {"workers": 20, "duration": "60s"}]`.
   - **Spike**: **Base Workers**, **Peak Workers**, **Spike At (e.g. 20s)**, **Spike For (e.g. 5s)**.
   - **Sine**: **Min Workers**, **Max Workers**, **Period (e.g. 30s)**.
   - **Sweep**: **Worker counts to test**, such as `4, 8, 16, 32`. This runs the workload once for each count, as separate runs, and **Duration** is the length of each run. See [Concurrency Sweep](./concurrency-sweep.md).
4. Click **Launch Workload**. Watch **Live Throughput** climb as workers are added. The run report lists the profile and its peak worker count, and `/api/stats` has the live numbers (`concurrencyTarget`, `concurrencyActive`).

A 40-second run that ramps from 2 to 24 workers over the first 30 seconds, then holds at 24:

![Workload Control: ramp from 2 to 24 workers over 30s](../images/settings_workload.png)

[Think time](#think-time--pacing) and the [access pattern](#access-pattern-skew) are in **Workload execution > Client Pacing & Access Pattern** (Advanced). Here, 2 ms think time plus up to 3 ms jitter, and Zipfian access:

![Client Pacing & Access Pattern: think time, jitter, and Zipfian access](../images/settings_categories.png)

**In `config.yaml`:**

```yaml
# config.yaml
concurrency: 16            # used as the fixed/fallback worker count
load_profile:
  kind: ramp               # fixed | ramp | step | spike | sine
  start_workers: 1
  end_workers: 50
  ramp_over: 30s
# step example:
#   kind: step
#   steps: [{workers: 5, duration: 30s}, {workers: 20, duration: 60s}]
# spike example:
#   kind: spike
#   base_workers: 5
#   peak_workers: 50
#   spike_at: 20s
#   spike_for: 5s
# sine example:
#   kind: sine
#   min_workers: 5
#   max_workers: 50
#   period: 30s
```

Invalid profiles (bad durations, negative workers, malformed steps) are rejected
with a clear error before the run starts. An empty/`fixed` profile preserves the
historical fixed-concurrency behavior. Load profiles that change concurrency cannot be used with [deterministic traffic](./record-and-replay.md#deterministic-generated-traffic), and a replay ignores them.

Env overrides: `PLGM_LOAD_PROFILE_KIND`, `PLGM_LOAD_PROFILE_WORKERS`.

### `duration` vs. load-profile timings (`period`, `ramp_over`, `spike_at`, ...)

These are two different kinds of setting and are easy to confuse:

- **`duration`** is the **total run length** of the benchmark (per iteration):
  the whole window the workload executes for (e.g. `120s`, `5m`).
- **Load-profile timings** describe **what happens *inside* that window**. They
  are always *sub-intervals* of `duration`, so each should be shorter than it:
  - `ramp_over`: how long the ramp from Start to End workers takes.
  - `steps[].duration`: how long each step holds its worker count.
  - `spike_at` / `spike_for`: when the spike starts and how long it lasts.
  - **`period`** (Sine only): the length of **one full oscillation**
    (Min → Max → Min). It is *not* the run length.

**How `period` relates to `duration` (Sine):** the run completes
`duration ÷ period` oscillations. Keep `period ≤ duration`, and for whole,
symmetric waves make `duration` an integer multiple of `period`.

| `duration` | `period` | Result |
| :--- | :--- | :--- |
| `120s` | `30s` | 4 complete oscillations |
| `60s` | `60s` | Exactly 1 oscillation |
| `60s` | `120s` | Only half an oscillation (Min → Max, run ends before returning) |

The same principle applies to the other profiles: e.g. a `ramp_over: 30s` inside
a `duration: 120s` ramps for the first 30s, then holds at End workers for the
remaining 90s.

## Think Time / Pacing

Add a per-worker delay between operations to emulate realistic clients or hold a
steady, sub-saturation request rate. Pacing time is excluded from measured
operation latency.

**In the Web UI:** turn on **Advanced** and open **Workload execution > Client Pacing & Access Pattern > Think Time / Pacing** and set **Think Time (ms)** and, optionally, **Think Jitter (ms)**.

```yaml
think_time_ms: 0     # fixed delay between operations
think_jitter_ms: 0   # extra uniform random 0..jitter ms per delay
```

Env overrides: `PLGM_THINK_TIME_MS`, `PLGM_THINK_JITTER_MS`.

## Access-Pattern Skew

Control which existing records are selected for find/update/delete targeting.
Skewed access exposes cache pressure and lock/hot-shard contention that uniform
access hides.

**In the Web UI:** turn on **Advanced** and open **Workload execution > Client Pacing & Access Pattern > Access Pattern** and choose a **Pattern**:

- **Uniform**: every record equally likely.
- **Zipfian**: power-law skew. Set **Zipfian Exponent (≥ 1.0)**; higher means more skew.
- **Hotspot**: a small subset gets most traffic. Set **Hot Records (%)** and **Hot Traffic (%)**, for example 20% of records receiving 80% of traffic.
- **Latest**: zipfian from the newest record, as YCSB's `requestdistribution=latest`. The most recently inserted record is the hottest, the hot set moves forward as inserts arrive, and a tail of traffic still reaches old records. Set **Theta (0–1)**; higher means more skew (default 0.99).

  ![Access Pattern set to Latest, with Theta 0.99](../images/settings_access_pattern_latest.png)

- **Recent window**: a fixed share of operations goes to a recent window measured from the newest record, and the rest to the older records. Set **Recent Window** (a duration such as `30d`, `2w`, `1y`, `12h`; a key count such as `500000`; or a percent of the records such as `2.7%`), **Recent Traffic (%)** (default 95), and how keys are picked **Inside the Window** and among **Older Records**: uniform (default) or latest (newest hottest, with **Theta for Latest**).

  ![Access Pattern set to Recent window: 30d window, 95% recent traffic, uniform inside the window and among older records](../images/settings_access_pattern_recent.png)

A duration window needs a collection [sequence](./workloads.md#sequence-keys-recency-skewed-access-over-the-whole-collection) with a `dateField`: PLGM finds the keys dated inside the window from the dates of the lowest and highest key (as the key-age report does), and the window moves forward with the clock and with run-time inserts. On a collection without one, PLGM logs a warning and picks its records uniformly; give the window as a key count or a percent there. With a 30-day window, **Key age** "older than 30 days" is the share that went to history, so 95% gives about 5%; with uniform history over 3 years, about 5% × 67% ≈ 3.4% is older than 365 days. Compare Runs shows the share and window (for example `recent 95% in 30d`) when two runs differ.

A run on 400,000 orders spread over 3 years (85% find, 10% update, 5% insert) with the settings above. **Key age** on the dashboard shows 5.0% of the picked keys older than 30 days:

![Key age card: 5.0% older than 30 days, 4.7% older than 90 days, 3.4% older than 365 days](../images/dashboard_key_age.png)

The same workload at 80%, compared with the 95% run in **Compare Runs**. **Settings that differ** names both settings, followed by each run's key ages:

![Compare Runs: access pattern recent 80% in 30d vs recent 95% in 30d, with 20.1% and 5.0% of keys older than 30 days](../images/compare_runs_access_pattern.png)

Zipfian and hotspot make the *oldest* records hot. Without a collection
`sequence`, every pattern picks from the record pool: the last
`record_pool_max_size` inserted documents plus the bootstrap sample. To reach a
whole collection, give it a [sequence key](./workloads.md#sequence-keys-recency-skewed-access-over-the-whole-collection).

```yaml
access_pattern:
  kind: uniform          # uniform | zipfian | hotspot | latest | recent
  # zipfian:
  #   kind: zipfian
  #   zipfian_exponent: 1.5   # >= 1.0; higher = more skew
  # hotspot:
  #   kind: hotspot
  #   hotspot_percent: 20        # share of records that are "hot"
  #   hotspot_traffic_percent: 80 # share of traffic to the hot set
  # latest:
  #   kind: latest
  #   latest_theta: 0.99         # (0, 1); higher = more skew
  # recent:
  #   kind: recent
  #   recent_window: 30d         # duration (needs a sequence dateField), key count, or "2.7%"
  #   recent_traffic_percent: 95 # (0, 100]; share of operations in the window
  #   recent_kind: uniform       # inside the window: uniform | latest
  #   history_kind: uniform      # older records: uniform | latest
  #   latest_theta: 0.99         # used by a latest part
```

Env overrides: `PLGM_ACCESS_PATTERN_KIND`, `PLGM_ACCESS_PATTERN_ZIPFIAN_EXPONENT`,
`PLGM_ACCESS_PATTERN_HOTSPOT_PERCENT`, `PLGM_ACCESS_PATTERN_HOTSPOT_TRAFFIC_PERCENT`,
`PLGM_ACCESS_PATTERN_LATEST_THETA`, `PLGM_ACCESS_PATTERN_RECENT_WINDOW`,
`PLGM_ACCESS_PATTERN_RECENT_TRAFFIC_PERCENT`, `PLGM_ACCESS_PATTERN_RECENT_KIND`,
`PLGM_ACCESS_PATTERN_HISTORY_KIND`.

## Latency Heatmap Over Time

The heatmap shows how tail latency moved during the run. There's nothing to set up: open **Latency Analysis** on the dashboard. It's also in the HTML report, and `/api/stats` has the data (`latencyHeatmap`).

![Latency for the ramp above: the heatmap bars grow as workers are added and stay green to lime](../images/dashboard_latency.png)

Each bar is about one second, all operation types combined.

- **Color is the actual p99 of that second.** It uses fixed thresholds, so a fast run stays green no matter which second was its slowest.

  | p99 (this window) | Color | Interpretation |
  | :--- | :--- | :--- |
  | &le; 10 ms | Green | Excellent |
  | ~25 ms | Lime | Very good |
  | ~50 ms | Yellow | Good |
  | ~100 ms | Orange | Moderate |
  | ~250 ms | Red | Slow |
  | ~500 ms | Strong red | Very slow |
  | &ge; 1 s | Dark red | Critical |

- **Height is that p99 compared with the run's slowest second.** It shows *when* latency rose, even in an all-green run.

In the example, the bars get taller as the worker count ramps up, and every second stays at 25 ms or less.

Hover a bar for that second's operations, throughput, and p50/p95/p99/max. The heatmap stops updating while your cursor is on it. A wait between iterations stays empty. On several servers there's one strip per server, on one time axis and color scale.

A single slow operation can push one second's p99 above the p99 for the whole run. That's expected: the point is to show when it happened.

## Schema Inference from Query Logs

Paste mongod JSON slow-query logs, `system.profile` documents, or raw command
documents and PLGM infers the collections touched, per-operation
filter/sort/update/projection fields, candidate queries, and a suggested
operation mix (find/insert/update/delete/aggregate percentages) that can pre-fill
the distribution fields. Malformed or unrecognized lines are skipped and reported
rather than failing the whole inference.

**In the Web UI:**

1. Choose **Run custom workload** (or **Record workload** with custom definitions), turn on **Advanced**, and open **Data & queries > Schema Inference from Query Logs**.
2. Paste the log lines or documents into the text box.
3. Click **Infer Schema** and review the suggested collections, queries, and mix.
4. Click **Apply Suggested Mix** to fill the **Operation Mix Allocation** fields.

From the API: `POST /api/infer-schema` with `{"log": "..."}`.

Schema inference gives you a starting workload. To replay the captured operations themselves, use [Import Captured Traffic](./record-and-replay.md#import-captured-traffic).

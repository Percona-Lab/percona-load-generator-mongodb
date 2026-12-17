# Web UI

The Web UI does everything the CLI does. You pick a task, fill in a few fields, and watch throughput and latency while the run goes. A **?** next to a setting opens a short explanation.

[Back to the main README](../README.md) · UI conventions for contributors: [Web UI design system](./web-ui-design-system.md)

- [Start the UI](#start-the-ui)
- [Your first run](#your-first-run)
- [Settings levels and categories](#settings-levels-and-categories)
- [Dashboard](#dashboard)
- [Time Machine and zoom](#time-machine-and-zoom)
- [Completed runs](#completed-runs)
- [How the run clock works](#how-the-run-clock-works)
- [HTTPS and remote access](#https-and-remote-access)
- [Shutting down](#shutting-down)

---

## Start the UI

```bash
./bin/plgm --webui
# or on another port
./bin/plgm --webui --webui-port=32000
```

PLGM listens on `127.0.0.1:9999` and opens your browser.

2½-minute walkthrough: record a workload, replay it on three servers, compare them on the dashboard charts, and open the comparison report.

https://github.com/user-attachments/assets/68e07543-2c99-492c-8f1e-e783c0521964

## Your first run

1. Pick a task.

   ![The start page: pick a task](../images/start_tasks.png)

   | Task | Use it to |
   | :--- | :--- |
   | **Run generic workload** | Load test with the built-in collections and queries. |
   | **Run custom workload** | Load test with your own collection and query definitions. |
   | **Stress test** | Push raw inserts to find hardware limits ([Raw Injector](./raw-injector.md)). |
   | **Record workload** | Save every operation to a file you can replay later. |
   | **Replay recorded workload** | Send a saved recording to one or more servers and compare them. |
   | **Run oplog workload** | Build a workload from the writes in an oplog and run it ([Oplog Workloads](./oplog-workloads.md)). |
   | **Open completed runs** | Reopen the dashboard or report of an earlier run. |

2. Enter the **MongoDB URI**. Workers, duration, and seed size have defaults.
3. Check the bar at the bottom. It shows what will run, for example `Generic workload · mongodb://db1:27017 · 16 workers · 60s · 100000 seed documents`.
4. Click **Launch Workload**.
5. Watch the dashboard. **Stop Workload** ends the run early.
6. When it finishes, open **Query & Index Analysis**, or click **Download Summary** or **Export HTML Report**.

**Clicking a card picks up where the last run left off.** The form starts from the last run's settings (or from `config.yaml` right after PLGM starts), so a ramp, seed, or mix you set before is still there. To start clean, click **Use defaults** on the card instead. It loads the settings PLGM started with (`config.yaml` and environment), selects the built-in definitions, and keeps your URI and credentials. Once a task is open, **Reset to defaults** under its title does the same for that task.

You can switch tasks before launching. Values that still apply (URI, workers, duration) are kept. Settings the new task doesn't use are hidden and not sent. The task cards and both defaults buttons are locked while a run is going.

You can put the credentials in the MongoDB URI (`mongodb://user:password@host:27017/`) or in the Username and Password fields. A username and password in the URI are used instead of the fields; encode special characters in the password (`@` as `%40`). With **Run on: Several servers**, each server can have its own user this way, and the fields apply only to servers whose URI has none. If you fill both, the run starts anyway and a notice says the URI credentials are used. It closes after 5 seconds, or click **×**.

If a URI has no credentials and the fields are empty, PLGM asks once before launching. Click **Continue** if your server has no authentication. Passwords stay in the browser session and are never saved with a run.

## Settings levels and categories

**Basic** shows what most runs need. Turn on **Advanced** or **Expert** to add more. Each added section has a small level tag. A value you change still applies if you turn the level off again.

With Advanced or Expert on, a **Categories** list appears on the left. Click a category to see its settings.

![Categories list with Workload execution selected](../images/settings_categories.png)

| Category | What's in it |
| :--- | :--- |
| **Basic settings** | Connection (one server or several, in **Target Connection**), workers, duration, iterations and interval delay, load profile (including a [concurrency sweep](./concurrency-sweep.md), one run per worker count), recording or replay file, definitions, seeding, operation mix, export, insights capture, post-run explain, and **Save & Load Run Settings** |
| **Connection** | TLS files, connection pool, direct connection, driver debug logs (Expert) |
| **Workload execution** | Think time, access pattern, and **Schema Changes (DDL)**: index builds, renames, and other DDL during the run, from a DDL file in the library ([DDL During the Workload](./ddl-workloads.md)) (Advanced); batch sizes, timeouts, sharding, retries (Expert) |
| **Seed & Deterministic** | Deterministic traffic, random seed, operations per worker, and, for a deterministic generic or custom run, the servers to run on; outcome files (Advanced). Called **Outcomes & import** in a replay: outcome files and traffic import |
| **Data & queries** | Schema inference from query logs (Advanced) |
| **Metrics & reporting** | Export, post-run insights, and CSV export are in Basic settings; the rest is here (Expert) |
| **Query analysis** | Post-run explain is in Basic settings; which queries are explained, limits, latency targets (Expert) |
| **Trends & history** | Run history settings and stored runs: rename, pin, delete (Advanced). The run label is set next to **Launch Workload**. |

The guides name a setting as **Category > Section**, for example **Connection > TLS Client Settings** (Expert).

**If Launch finds a problem**, the message appears under the field, the category gets a red dot, and the first bad field is selected for you. Fix it and launch again. Some settings depend on others. Their note links to the setting you need, and some turn it on for you (listing replay targets turns on Record Outcomes, for example).

## Dashboard

The dashboard has five tabs: **Live Metrics**, **Latency Analysis**, **Query & Index Analysis**, **Insights**, and **Compare Runs**. **Compare Runs** puts several runs or servers on the same charts; see [Compare Runs](./compare-runs.md).

![Live Metrics during a ramp from 2 to 24 workers](../images/dashboard_live.png)

The bar at the top of **Live Metrics** and **Latency Analysis** picks what the charts show:

- **Operation**: All operations, Find, Insert, Update, Delete, Aggregate, or Transaction. The total cards and every chart on both tabs switch together. Clicking a total card picks its operation too. Transactions have latency but no throughput.
- **Servers** (only on several servers): click a server to hide or show it everywhere.

How to read **Live Metrics**:

- The total cards are the operations of each type so far and their average rate. The average counts only the time workers ran, so waits between iterations don't lower it.
- **Live Throughput** is operations per second, and **Live Latency** the average latency, for the operation you picked.
- **Tail latency** shows p99 or p95 over time (on several servers it's called **Compare servers**).
- The x-axis is **minutes** since the run started (fractions of a minute under one minute, so 0.5 is 30 seconds), waits included, so it lines up with a monitoring tool such as PMM. The data is still recorded in seconds.
- A wait between iterations is a shaded band labeled with its length, for example **Wait 30s**. Nothing runs during it, so both **Live Throughput** and **Live Latency** show a gap instead of a line along the bottom. A gray band means workers weren't running for another reason: an iteration getting ready, or the run finishing.
- Dashed lines mark events: each iteration (**Iter 2**), a change in the number of workers from a load profile (**Workers 8→16**), the end of the first pass of deterministic traffic (**All 800 planned ops sent, repeating**), **Stopped by user**, and how the run ended. If PLGM couldn't take samples for a while (the machine slept), the line breaks and a **No samples for 95s** line says how long. On several servers, each label starts with the server's name.
- Point at a chart to see the iteration, the number of workers, and any event at that second.

![Latency Analysis: percentile timeline, latency table, and heatmap](../images/dashboard_latency.png)

How to read **Latency Analysis**:

- **Latency percentile timeline**: pick Avg, P95, or P99.
- **Cumulative Latency Distribution**: avg, min, max, p95, and p99 for the whole run, for the operation you picked.
- **Latency heatmap**: one bar per second, all operations combined. Height is that second's p99 compared with the worst second. Color is the actual p99: green is 10 ms or less, red is 250 ms or more. A wait between iterations stays empty. See [Load Modeling](./load-modeling.md#latency-heatmap-over-time).

The other tabs are covered in [Query and Index Analysis](./query-analysis.md#read-the-results).

**On several servers** (Run on: Several servers), the same charts draw one line per server, each aligned on minutes since that server started; the cards and the latency table have one row per server. See [Record and Replay](./record-and-replay.md#read-the-results).

## Time Machine and zoom

- Drag the **Time Machine** slider to go back to any second of the run. The charts and the heatmap stop at that second, and the total cards show the totals at that moment.
- Drag across a chart to zoom into a time range. Every chart and the heatmap show that range, and the cards count only the operations in it.
- **Reset Zoom** goes back to the whole run. **Back to Live** returns to the live feed.
- The latency distribution table always covers the whole run.

![Zoomed to 00:17-00:24: the cards and charts show only that window](../images/dashboard_time_machine_zoom.png)

## Completed runs

Click **Completed Runs** in the header (or the **Open completed runs** card). The button turns **green** when every workload of the current run has completed.

![Completed Runs list](../images/completed_runs.png)

- **Open dashboard** shows the saved charts, latency, and settings of that run. The database doesn't need to be reachable.
- **HTML report** opens the run report in a new browser tab. **Download** saves it.
- **Compare** opens the run on the **Compare Runs** tab next to the newest other run.
- **Pin** keeps the run when older runs are removed.

A value that wasn't stored shows as "—", never as zero. Runs survive a restart of PLGM; see [Trends and History](./trends-and-history.md#completed-run-dashboards) for where they're stored and how many are kept.

## Save and load run settings

**Basic settings > Save & Load Run Settings** keeps the settings of each run so you can repeat one later with the same parameters.

![Save & Load Run Settings: the folder, the list of saved settings, and the note after loading one](../images/settings_save_load.png)

- **Save Settings** is on by default. When a run starts, the settings in the form are saved to a JSON file automatically. There is no save button.
- **Settings Folder** is the folder to save in. You choose only the folder: the file name is `plgm_settings_YYYYMMDD-HHMMSS.json`, with the date and time added, so a file is never overwritten. Leave it blank to use the folder PLGM already uses for recordings. PLGM remembers the folder you typed in the browser.
- The folder is on the machine running PLGM. For `./plgm --webui` that is your own computer. In Docker or Kubernetes, use a folder that is a mounted volume, or the file is lost with the container.
- **Same settings are saved once.** If a saved file in the folder already has the same values, no new file is written, and the run's events say which file matches. Changing any setting, such as the duration, saves a new file.
- **To load settings, choose one from the list.** The list shows the saved files in the folder, newest first. Choosing an entry fills the form at once; there is no Load button. The first entry, **Choose saved settings to load…**, is a prompt. Pick it to load the same entry again. **Refresh list** rereads the folder.
- Passwords, secrets, tokens, and uploaded files are **never saved**. A password in a MongoDB URI is removed. Type it again after loading.
- If a file can't be written (for example, the folder isn't writable), the run still starts and its events say why.

Example: run a 5-minute test with 16 workers (a file is saved). Run it again unchanged (no new file). Change the workers to 32 and run (a second file). Later, pick the first file from the list to go back to 16 workers.

## How the run clock works

- First PLGM prepares: it creates collections and indexes, sets up sharding, and seeds data. The header shows `init` and the step it's on.
- The run clock starts when the workload starts. Preparation isn't counted; the note under the clock says how long it took.
- With several iterations and a pause between them, the total includes the pauses. Five 30 s runs with 10 s between them is 03:10.
- With deterministic traffic, see [Deterministic Generated Traffic](./record-and-replay.md#deterministic-generated-traffic) for what **FINISHED** and **INCOMPLETE** mean.
- PLGM records a chart sample at the **Refresh (ms)** rate in the header, even when the tab is in the background or no browser is open. Every sample of the run is kept. Reloading the page during a run takes you back to it with the whole run drawn. On a long run the charts draw each line from about 2,000 points and keep every peak, dip, and event; zoom in to see every sample.

## HTTPS and remote access

**On your own machine**, keep the default. Plain HTTP on `127.0.0.1` never leaves your machine, and browsers don't show certificate warnings for it.

**On a remote server**, use an SSH tunnel and keep the default on the server:

```bash
ssh -L 9999:127.0.0.1:9999 youruser@remote-host
```

Then open `http://localhost:9999`. SSH encrypts the only network hop, and PLGM can't be reached from the network on either end, so you don't need HTTPS.

**Only if you expose PLGM on a network interface**, turn on HTTPS with a certificate your browsers trust:

```bash
./bin/plgm --webui --webui-cert=/path/to/tls.crt --webui-key=/path/to/tls.key
```

`--webui-tls` without a certificate uses a temporary self-signed one, and browsers will warn.

| Config Setting | Environment Variable | Description | Example |
| :--- | :--- | :--- | :--- |
| `web_ui.enabled` | `PLGM_WEBUI_ENABLED` | Start the Web UI | `true` |
| `web_ui.port` | `PLGM_WEBUI_PORT` | Port | `9999` |
| `web_ui.tls_enabled` | `PLGM_WEBUI_TLS` | Serve over HTTPS | `false` |
| `web_ui.tls_cert_file` | `PLGM_WEBUI_TLS_CERT` | TLS certificate file | `/etc/ssl/plgm.crt` |
| `web_ui.tls_key_file` | `PLGM_WEBUI_TLS_KEY` | TLS private key file | `/etc/ssl/plgm.key` |

## Shutting down

Click **Exit** in the header, then **Shut Down Backend**. PLGM stops its workers and deletes converted traffic files.

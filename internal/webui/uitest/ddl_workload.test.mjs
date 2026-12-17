// Schema Changes (DDL) card: library list, upload, what the form sends, the
// card filled from config, and the DDL line in Completed Runs.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fixture, loadPage } from './harness.mjs';

const settle = () => new Promise(r => setTimeout(r, 30));

const DDL_CONTENT = JSON.stringify({ ddl: [
    { database: 'airline', collection: 'flights', operation: 'createIndex', keys: { gate: 1 } },
    { database: 'airline', collection: 'flights', operation: 'createIndex', keys: { day: 1 } },
    { database: 'airline', collection: 'flights', operation: 'renameCollection', to: 'flights_<seq>' },
] });

async function page(config = { URI: 'mongodb://fixture' }, defs = [{ id: 'd1', name: 'schema changes', type: 'ddl' }]) {
    const uploads = [];
    const p = await loadPage(fixture('trends'), {
        '/api/config': async () => ({ body: config }),
        '/api/ddl-definitions/upload': async (url, init) => {
            uploads.push(init.body.get('name'));
            defs.push({ id: 'd2', name: init.body.get('name'), type: 'ddl' });
            return { status: 201, body: { id: 'd2', name: init.body.get('name'), type: 'ddl', content: DDL_CONTENT } };
        },
        '/api/ddl-definitions/': async () => ({ body: { id: 'd1', name: 'schema changes', type: 'ddl', content: DDL_CONTENT } }),
        '/api/ddl-definitions': async () => ({ body: { definitions: defs } }),
    });
    await settle();
    p.doc.querySelector('[name="find_percent"]').value = '100';
    p.uploads = uploads;
    return p;
}

test('the card is off by default and sends ddl_enabled=false', async () => {
    const { w, doc, errors } = await page();
    assert.equal(doc.getElementById('ddlEnabled').checked, false);
    assert.equal(doc.getElementById('ddlFields').hidden, true);
    assert.equal(doc.getElementById('ddlCleanup').checked, true, 'cleanup defaults to on');
    assert.equal(doc.getElementById('ddlRenameMode').value, 'coordinated');
    w.selectMode('generic');
    const fd = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(fd.get('ddl_enabled'), 'false');
    assert.equal(fd.get('ddl_definition_id'), null);
    const card = doc.getElementById('ddlCard');
    assert.equal(card.dataset.tier, 'advanced');
    const note = doc.getElementById('ddlEnabledNote').textContent;
    assert.ok(note.indexOf('Off (default):') > note.indexOf('On:'));
    assert.match(note, /PLGM_DDL_ENABLED/);
    assert.deepEqual(errors, []);
});

test('turning it on lists the library, summarizes the choice, and sends the settings', async () => {
    const { w, doc, errors } = await page();
    w.selectMode('custom');
    const box = doc.getElementById('ddlEnabled');
    box.checked = true;
    box.dispatchEvent(new w.Event('change', { bubbles: true }));
    await settle();
    assert.equal(doc.getElementById('ddlFields').hidden, false);
    const sel = doc.getElementById('ddlDefinition');
    assert.deepEqual([...sel.options].map(o => o.textContent), ['Choose a DDL definition', 'schema changes']);
    sel.value = 'd1';
    sel.dispatchEvent(new w.Event('change', { bubbles: true }));
    await settle();
    assert.match(doc.getElementById('ddlDefinitionSummary').textContent, /3 statements: createIndex ×2, renameCollection\. Renames workload collections/);
    assert.match(doc.getElementById('effectiveSummary').textContent, /DDL from schema changes/);

    doc.getElementById('ddlSchedule').value = 'count';
    doc.getElementById('ddlSchedule').dispatchEvent(new w.Event('change', { bubbles: true }));
    assert.equal(doc.getElementById('ddlCount').closest('[data-ddl-schedule]').hidden, false);
    assert.equal(doc.getElementById('ddlInterval').closest('[data-ddl-schedule]').hidden, true);
    doc.getElementById('ddlCount').value = '6';
    doc.getElementById('ddlRenameMode').value = 'live';
    doc.getElementById('ddlCleanup').checked = false;

    const fd = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(fd.get('ddl_enabled'), 'true');
    assert.equal(fd.get('ddl_definition_id'), 'd1');
    assert.equal(fd.get('ddl_schedule'), 'count');
    assert.equal(fd.get('ddl_count'), '6');
    assert.equal(fd.get('ddl_rename_mode'), 'live');
    assert.equal(fd.get('ddl_cleanup'), 'false', 'an unchecked box is sent as off');
    assert.equal(fd.get('ddl_recover_renames'), 'false');

    // Modes that cannot run DDL never send it on.
    w.selectMode('replay');
    const replay = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(replay.get('ddl_enabled'), 'false');
    assert.equal(replay.get('ddl_definition_id'), null);
    assert.deepEqual(errors, []);
});

test('uploading a file saves it to the library and selects it', async () => {
    const { w, doc, uploads, errors } = await page();
    const input = doc.getElementById('ddlUpload');
    const file = new w.File([DDL_CONTENT], 'nightly.json', { type: 'application/json' });
    Object.defineProperty(input, 'files', { value: [file], configurable: true });
    await w.uploadDDLDefinition(input);
    assert.deepEqual(uploads, ['nightly']);
    assert.equal(doc.getElementById('ddlDefinition').value, 'd2');
    assert.match(doc.getElementById('ddlUploadStatus').textContent, /Saved "nightly"/);
    assert.deepEqual(errors, []);
});

test('the card is filled from the server configuration', async () => {
    const { doc, errors } = await page({ URI: 'mongodb://fixture', DDLWorkload: {
        Enabled: true, Schedule: 'interval', Interval: '2m', Jitter: '10s', StartAfter: '1m', StopBefore: '1m',
        Order: 'random', MaxConcurrent: 2, Timeout: '5m', OnError: 'stop', AtEnd: 'abandon', RenameMode: 'live', Cleanup: false, RecoverRenames: true,
    } });
    assert.equal(doc.getElementById('ddlEnabled').checked, true);
    assert.equal(doc.getElementById('ddlFields').hidden, false);
    assert.equal(doc.getElementById('ddlInterval').value, '2m');
    assert.equal(doc.getElementById('ddlJitter').value, '10s');
    assert.equal(doc.getElementById('ddlOrder').value, 'random');
    assert.equal(doc.getElementById('ddlMaxConcurrent').value, '2');
    assert.equal(doc.getElementById('ddlOnError').value, 'stop');
    assert.equal(doc.getElementById('ddlAtEnd').value, 'abandon');
    assert.equal(doc.getElementById('ddlRenameMode').value, 'live');
    assert.equal(doc.getElementById('ddlCleanup').checked, false);
    assert.equal(doc.getElementById('ddlRecoverRenames').checked, true);
    assert.deepEqual(errors, []);
});

test('Completed Runs shows the DDL line only for runs with DDL', async () => {
    const { w, errors } = await page();
    const run = { id: 'r1', status: 'completed' };
    assert.doesNotMatch(w.runHistoryRow(run), /DDL statement/);
    const row = w.runHistoryRow({ ...run, ddl: { definition: 'schema', settings: 'every 60s', statements: 7, errors: 1, renames: 2, strays: 1, stray_documents: 1200 } });
    assert.match(row, /7 DDL statements from schema · 1 failed · 2 renames · 1 stray collection \(1,200 documents\)/);
    assert.match(row, /title="every 60s"/);
    assert.deepEqual(errors, []);
});

const DDL_STATS = {
    definition: 'schema', settings: 'every 60s', statements: 3, errors: 1, renames: 1, busy_sec: 6, share_pct: 10,
    rows: [
        { label: 'gate index', operation: 'createIndex', runs: 1, ok: 1, errors: 0, p50_ns: 3e9, max_ns: 3e9 },
        { label: 'swap', operation: 'renameCollection', runs: 2, ok: 1, errors: 1, p50_ns: 2e7, max_ns: 2e7, max_pause_ns: 2.5e7, first_error: 'boom <b>' },
    ],
    latency: [
        { op: 'total', during: { ops: 50, avg_ms: 4, p95_ms: 9, p99_ms: 30 }, outside: { ops: 950, avg_ms: 2, p95_ms: 4, p99_ms: 10 } },
        { op: 'insert', during: { ops: 0 }, outside: { ops: 5, p95_ms: 1, p99_ms: 2 } },
    ],
};

test('the dashboard DDL card shows statements and latency during DDL, and the charts mark DDL', async () => {
    const { w, doc, errors } = await page();
    w.openLiveDashboard(60);
    w.stopPolling();
    const card = doc.getElementById('ddlDashCard');
    const pts = [1, 2, 3].map(t => ({ seq: t, elapsedSec: t, activeSec: t, iteration: 1, workers: 4, rates: { total: 100 }, totals: { total: 100 * t }, avg: { total: 2 }, p95: {}, p99: { total: 5 } }));
    pts[1].marker = 'DDL swap; DDL failed: bad';
    w.applyLiveStats({ isRunning: true, lifecyclePhase: 'running', executionElapsedSec: 3, activeSec: 3, duration: '10s', sampleIntervalMs: 1000, chartHistory: pts, ddl: DDL_STATS });
    assert.equal(card.style.display, '');
    assert.match(doc.getElementById('ddlDashSummary').textContent, /3 DDL statements from schema · 1 failed · 1 rename · p99 \+200% during DDL · DDL running 6\.0s \(10% of the workload time\)/);
    const rows = [...doc.querySelectorAll('#ddlDashStatements tbody tr')].map(tr => [...tr.cells].map(td => td.textContent));
    assert.deepEqual(rows[0], ['gate index', 'createIndex', '1', '0', '0', '3.00s', '3.00s', '-']);
    assert.deepEqual(rows[1].slice(1), ['renameCollection', '2', '1', '0', '20.0ms', '20.0ms', '25.0ms']);
    assert.match(rows[1][0], /First error: boom <b>/, 'errors are shown as text');
    const lat = [...doc.querySelectorAll('#ddlDashLatency tbody tr')].map(tr => [...tr.cells].map(td => td.textContent));
    assert.deepEqual(lat[0], ['total', '50', '9.00', '30.00', '950', '4.00', '10.00', '+200%']);
    assert.deepEqual(lat[1], ['insert', '0', '-', '-', '5', '1.00', '2.00', 'n/a']);

    const markers = Array.from(w.eval('msCharts').throughput.$msMarkers, m => [m.text, m.color]);
    const colors = w.eval('colors');
    assert.deepEqual(markers.filter(m => m[0].startsWith('DDL')), [['DDL swap', colors.pink], ['DDL failed: bad', colors.red]]);

    w.applyLiveStats({ isRunning: true, lifecyclePhase: 'running', executionElapsedSec: 3, activeSec: 3, duration: '10s', sampleIntervalMs: 1000, chartHistory: pts });
    assert.equal(card.style.display, 'none', 'runs without DDL hide the card');
    assert.deepEqual(errors, []);
});

test('Completed Runs adds the p99 change during DDL when both sides ran', async () => {
    const { w, errors } = await page();
    assert.match(w.runHistoryRow({ id: 'r1', status: 'completed', ddl: DDL_STATS }), /p99 \+200% during DDL/);
    const noOutside = { ...DDL_STATS, latency: [{ op: 'total', during: { ops: 3, p99_ms: 4 }, outside: { ops: 0 } }] };
    assert.doesNotMatch(w.runHistoryRow({ id: 'r1', status: 'completed', ddl: noOutside }), /during DDL/);
    assert.deepEqual(errors, []);
});

test('the Download Summary of a finished run includes its DDL', async () => {
    const { w, errors } = await page();
    w.openLiveDashboard(60);
    const base = { isRunning: false, lifecyclePhase: 'completed', executionElapsedSec: 10, activeSec: 10, duration: '10s', totalIterations: 1, findOps: 10, chartHistory: [] };
    w.applyLiveStats({ ...base, ddl: DDL_STATS });
    assert.deepEqual(JSON.parse(JSON.stringify(w.eval('finalReportData').ddl)), DDL_STATS);
    w.stopPolling();
    assert.deepEqual(errors, []);
});

const REC_DDL = { path: 'with_ddl.ndjson', name: 'with_ddl.ndjson', source: 'run', size_bytes: 4096, modified_at: '2026-12-17T14:00:00Z', workers: 3, ops: 900, status: 'complete', ddl: true, ddl_statements: 5 };
const REC_PLAIN = { path: 'plain.ndjson', name: 'plain.ndjson', source: 'directory', size_bytes: 2048, modified_at: '2026-12-16T14:00:00Z', ops: 10, status: 'complete' };

async function replayPage() {
    const p = await loadPage(fixture('trends'), {
        '/api/config': async () => ({ body: { URI: 'mongodb://fixture' } }),
        '/api/recordings': async () => ({ body: { directories: ['/srv'], recordings: [REC_DDL, REC_PLAIN] } }),
        '/api/ddl-definitions': async () => ({ body: { definitions: [] } }),
    });
    await settle();
    p.w.HTMLElement.prototype.scrollIntoView = () => {};
    p.w.selectMode('replay');
    await settle();
    return p;
}
const pick = (w, doc, path) => {
    const sel = doc.getElementById('workloadReplayRecording');
    sel.value = path;
    sel.dispatchEvent(new w.Event('change', { bubbles: true }));
};
const ddlErrors = w => [...w.collectConfigErrors()].map(e => e.msg).filter(m => /schema changes \(DDL\)/.test(m));

test('a recording with DDL explains that it replays only in Timed mode, offers Use Timed, and blocks Launch until then', async () => {
    const { w, doc, errors } = await replayPage();
    const opts = [...doc.getElementById('workloadReplayRecording').options].map(o => o.textContent);
    assert.match(opts[1], /5 schema changes \(DDL\): Timed only/);
    assert.doesNotMatch(opts[2], /DDL/);
    const hint = doc.getElementById('workloadReplayDDLHint');
    assert.match(doc.getElementById('workloadReplayModeNote').textContent, /schema changes \(DDL\) replays only in Timed mode/);
    // The newest recording is chosen when the list loads: the tip is there at once.
    assert.equal(doc.getElementById('workloadReplayPath').value, REC_DDL.path);
    assert.equal(hint.hidden, false);
    pick(w, doc, REC_PLAIN.path);
    assert.equal(hint.hidden, true, 'recordings without DDL need no tip');
    pick(w, doc, REC_DDL.path);
    assert.equal(doc.getElementById('workloadReplayMode').value, 'per_worker');
    assert.equal(hint.hidden, false);
    assert.ok(hint.classList.contains('is-warning'));
    assert.match(hint.textContent, /This recording includes 5 schema changes \(DDL\), which replay only in Timed mode\. Per worker sends operations as fast as the target allows/);
    assert.deepEqual(ddlErrors(w), ['This recording includes schema changes (DDL), which replay only in Timed mode: set Replay Mode to Timed.']);

    doc.getElementById('workloadReplayUseTimed').click();
    assert.equal(doc.getElementById('workloadReplayMode').value, 'timed');
    assert.equal(hint.classList.contains('is-warning'), false);
    assert.match(hint.textContent, /What to expect: each statement runs at the moment it ran in the recording, among the same operations/);
    assert.match(hint.textContent, /renamed collections get their names back/);
    assert.match(hint.textContent, /if the target falls behind \(lag\), the DDL still runs on the recorded clock/);
    assert.deepEqual(ddlErrors(w), []);

    const ops = doc.getElementById('workloadReplayOps');
    ops.value = 'reads_only';
    ops.dispatchEvent(new w.Event('change', { bubbles: true }));
    assert.match(hint.textContent, /With Reads only they are not replayed/);

    pick(w, doc, REC_PLAIN.path);
    assert.equal(hint.hidden, true, 'recordings without DDL need no tip');
    doc.getElementById('workloadReplayMode').value = 'per_worker';
    assert.deepEqual(ddlErrors(w), []);
    assert.deepEqual(errors, []);
});

test('an uploaded uncompressed recording is checked for DDL from its header', async () => {
    const { w, doc, errors } = await replayPage();
    const input = doc.getElementById('workloadReplayFile');
    const header = JSON.stringify({ type: 'header', format: 'plgm-workload-record/2', ddl: { definitions: { ddl: [] } } });
    Object.defineProperty(input, 'files', { value: [new w.File([header + '\n{"type":"trailer"}\n'], 'up.ndjson')], configurable: true });
    await w.readUploadedRecordingDDL(input);
    const hint = doc.getElementById('workloadReplayDDLHint');
    assert.equal(hint.hidden, false);
    assert.match(hint.textContent, /includes schema changes \(DDL\), which replay only in Timed mode/);
    Object.defineProperty(input, 'files', { value: [new w.File(['\x28\xb5\x2f\xfd compressed'], 'up.ndjson.zst')], configurable: true });
    await w.readUploadedRecordingDDL(input);
    assert.equal(hint.hidden, true, 'a compressed upload is checked by the server at launch');
    assert.deepEqual(errors, []);
});

test('Record mode shows the Schema Changes card and sends the DDL with the recording', async () => {
    const { w, doc, errors } = await page();
    w.selectMode('record');
    const card = doc.getElementById('ddlCard');
    assert.notEqual(card.dataset.modeHidden, '1', 'the card is used by Record');
    const box = doc.getElementById('ddlEnabled');
    box.checked = true;
    box.dispatchEvent(new w.Event('change', { bubbles: true }));
    await settle();
    doc.getElementById('ddlDefinition').value = 'd1';
    const fd = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(fd.get('ddl_enabled'), 'true');
    assert.equal(fd.get('ddl_definition_id'), 'd1');
    assert.match(card.textContent, /With Record, the recording keeps the DDL with the operations; replay it in Timed mode/);
    assert.deepEqual(errors, []);
});

test('a recording with DDL can be replayed on several servers in Timed mode, each on its own', async () => {
    const { w, doc, errors } = await replayPage();
    pick(w, doc, REC_DDL.path);
    w.setRunOnSeveral(true);
    w.addReplayTargetRow('m7', 'mongodb://a:27017');
    w.addReplayTargetRow('m8', 'mongodb://b:27017');
    const mode = doc.getElementById('workloadReplayMode');
    mode.value = 'timed';
    mode.dispatchEvent(new w.Event('change', { bubbles: true }));
    assert.ok(w.listedReplayTargets().length >= 2);
    assert.deepEqual(ddlErrors(w), [], 'several servers no longer block a DDL replay');
    assert.match(doc.getElementById('workloadReplayDDLHint').textContent, /Each server runs the DDL on its own, on the same recorded clock/);
    assert.deepEqual(errors, []);
});

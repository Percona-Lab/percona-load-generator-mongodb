// DOM tests for the "Run oplog workload" task: the start page layout, the
// task's own cards, the import flow (scan, choose namespaces, create), the
// summary, the settings it fills in, validation, and the launch request.
// oplog.json is real API output written by TestUIFixturesMatchAPIOplog.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fixture, readFixture, loadPage } from './harness.mjs';

const settle = () => new Promise(r => setTimeout(r, 10));

async function page({ saved = [], scanReply, createReply } = {}) {
    const data = readFixture('oplog.json');
    const posts = [];
    let workloads = saved.map(() => data.workload);
    const p = await loadPage(fixture('trends'), {
        '/api/config': async () => ({ body: { URI: 'mongodb://fixture', InsightsEnabled: true } }),
        '/api/oplog/scan': async (url, init) => {
            posts.push({ url, fields: [...init.body.entries()].map(([k, v]) => [k, typeof v === 'string' ? v : v.name]) });
            return scanReply ? scanReply(data) : { body: data.scan };
        },
        '/api/oplog/workloads': async (url, init) => {
            if ((init.method || 'GET') === 'GET') return { body: { workloads } };
            posts.push({ url, fields: [...init.body.entries()].map(([k, v]) => [k, typeof v === 'string' ? v : v.name]) });
            if (createReply) return createReply(data);
            workloads = [data.workload];
            return { body: { workload: data.workload } };
        },
    });
    await settle();
    p.w.HTMLElement.prototype.scrollIntoView = () => {};
    return { ...p, data, posts };
}

function chooseFiles(w, doc, id, names) {
    const files = names.map(n => new w.File(['x'], n));
    Object.defineProperty(doc.getElementById(id), 'files', { value: files, configurable: true });
}

const modeHidden = (doc, id) => doc.getElementById(id).dataset.modeHidden;

test('the start page has six task cards and completed runs as a full-width row under them', async () => {
    const { doc, errors } = await page();
    const cards = [...doc.querySelectorAll('.mode-grid .mode-card')];
    assert.equal(cards.length, 6);
    const oplog = doc.querySelector('.mode-card[data-mode="oplog"]');
    assert.equal(oplog.querySelector('.mode-card-title').textContent, 'Run oplog workload');
    assert.match(oplog.querySelector('.mode-card-desc').textContent, /writes in an oplog/);
    assert.equal(doc.getElementById('openCompletedRuns').closest('.mode-grid'), null);
    const css = [...doc.querySelectorAll('style')].map(s => s.textContent).join('\n');
    assert.match(css, /\.start-history \{ grid-column: 1 \/ -1; grid-row: 3; \}/);
    assert.match(css, /\.start-history \{ background: transparent;[^}]*min-height: 0;/, 'a slim row, not a card-height cell');
    assert.match(css, /\.mode-grid \{ grid-row: 1 \/ span 3; \}\s*\.start-history \{ grid-column: 1 \/ -1; grid-row: 4; \}/);
    assert.match(css, /\.mode-grid \{ grid-row: 1 \/ span 6; gap: var\(--space-3\); \}\s*\.start-history \{ grid-column: 1; grid-row: 7; \}/);
    assert.match(css, /body\.mode-active \.mode-grid \{ grid-template-columns: repeat\(6, minmax\(0, 1fr\)\)/);
    // Oplog tables scroll inside their frame on phones; the page never does.
    assert.match(css, /\.oplog-panel > \*, \.oplog-summary > \* \{ min-width: 0; \}/);
    assert.match(css, /\.oplog-table-wrap \{ max-width: 100%;[^}]*overflow: auto;/);
    assert.deepEqual(errors, []);
});

test('the oplog task shows its own cards, and other tasks never show them', async () => {
    const { w, doc, errors } = await page();
    w.selectMode('oplog');
    await settle();
    assert.equal(doc.getElementById('modeSettingsTitle').textContent, 'Oplog workload');
    assert.equal(modeHidden(doc, 'oplogSourceCard'), '0');
    assert.equal(modeHidden(doc, 'oplogSummaryCard'), '0');
    assert.equal(doc.getElementById('oplogSourceCard').dataset.tier, 'basic');
    // First in the task's settings after the connection: before Workload Control.
    const order = [...doc.querySelectorAll('.settings-card')].map(c => c.id || c.querySelector('h4')?.textContent.trim());
    assert.ok(order.indexOf('oplogSourceCard') < order.findIndex(t => String(t).startsWith('Workload Control')));
    assert.equal(doc.getElementById('definitionLibraryBlock').hidden, true, 'definitions come from the oplog');
    const inference = [...doc.querySelectorAll('.settings-card')].find(c => c.querySelector('h4')?.textContent.startsWith('Schema Inference'));
    assert.equal(inference.dataset.modeHidden, '1');
    for (const mode of ['generic', 'custom', 'record', 'replay', 'raw']) {
        w.selectMode(mode);
        assert.equal(modeHidden(doc, 'oplogSourceCard'), '1', mode);
        assert.equal(modeHidden(doc, 'oplogSummaryCard'), '1', mode);
    }
    assert.deepEqual(errors, []);
});

test('the import controls are never run settings; only the workload selector is', async () => {
    const { doc } = await page();
    for (const id of ['oplogFiles', 'oplogNsFilter', 'oplogWorkloadName', 'oplogIndexFile']) {
        assert.equal(doc.getElementById(id).getAttribute('name'), null, id);
    }
    assert.equal(doc.getElementById('oplogWorkloadSelect').getAttribute('name'), 'oplog_workload_id');
    for (const id of ['oplogScanBtn', 'oplogCreateBtn', 'oplogSourceImport', 'oplogSourceSaved']) {
        assert.equal(doc.getElementById(id).getAttribute('type'), 'button', id);
    }
    const intro = doc.getElementById('oplogSourceIntro').textContent;
    for (const text of ['no value from the oplog is stored', 'Schema changes (DDL) are not run', 'drops, re-creates, and seeds', 'plgm oplog import']) {
        assert.ok(intro.includes(text), text);
    }
});

test('scan, choose namespaces, create: the workload is selected, summarized, and fills the settings', async () => {
    const { w, doc, posts, data, errors } = await page();
    w.selectMode('oplog');
    await settle();
    // No saved workload yet: the import panel opens.
    assert.equal(doc.getElementById('oplogSourceImport').getAttribute('aria-checked'), 'true');
    assert.equal(doc.getElementById('oplogImportPanel').hidden, false);
    assert.match(doc.getElementById('oplogWorkloadStatus').textContent, /No saved oplog workloads yet/);

    await w.scanOplog();
    assert.equal(posts.length, 0);
    assert.match(doc.getElementById('oplogScanStatus').textContent, /Choose one or more oplog files/);

    chooseFiles(w, doc, 'oplogFiles', ['oplog.rs.bson']);
    await w.scanOplog();
    assert.deepEqual(posts[0].fields, [['oplog_file', 'oplog.rs.bson']]);
    const rows = [...doc.querySelectorAll('#oplogNsTable tbody tr')];
    assert.deepEqual(rows.map(r => r.dataset.ns), data.scan.scan.namespaces.map(n => n.namespace));
    const orders = rows.find(r => r.dataset.ns === 'shop.orders');
    assert.equal(orders.querySelectorAll('td')[2].textContent, '63');
    assert.match(orders.querySelectorAll('td')[6].textContent, /commitIndexBuild 3/);
    assert.equal(doc.getElementById('oplogNsSummary').textContent, '0 of 4 namespaces · 0 operations');

    // Select all applies to the filtered rows only.
    doc.getElementById('oplogNsFilter').value = 'orders';
    w.filterOplogNamespaces();
    w.selectOplogNamespaces(true);
    assert.equal(doc.getElementById('oplogNsSummary').textContent, '1 of 4 namespaces · 125 operations');
    doc.getElementById('oplogNsFilter').value = '';
    w.filterOplogNamespaces();
    rows.find(r => r.dataset.ns === 'shop.customers').querySelector('input').checked = true;
    w.updateOplogNsSummary();

    doc.getElementById('oplogWorkloadName').value = 'Shop oplog';
    await w.createOplogWorkload();
    await settle();
    const create = posts[1];
    assert.equal(create.url, '/api/oplog/workloads');
    assert.deepEqual(create.fields, [['token', 'fixture-token'], ['namespace', 'shop.customers'], ['namespace', 'shop.orders'], ['name', 'Shop oplog']]);

    // Selected for the run, import cleared, saved view shown.
    assert.equal(doc.getElementById('oplogWorkloadSelect').value, 'fixture-workload-1');
    assert.equal(doc.getElementById('oplogSourceSaved').getAttribute('aria-checked'), 'true');
    assert.equal(doc.getElementById('oplogNamespaces').hidden, true);
    assert.match(doc.getElementById('oplogCreateStatus').textContent, /Created "Shop oplog"/);

    // Summary.
    const summary = doc.getElementById('oplogSummaryBody');
    assert.equal(summary.hidden, false);
    assert.equal(doc.getElementById('oplogSummaryEmpty').hidden, true);
    assert.equal(summary.querySelector('.status-chip').textContent, 'DDL not used');
    for (const text of ['commitIndexBuild 3', 'No customer values are stored', 'Schema changes in the oplog are not run', 'shop.orders', 'update: set qty, status', 'No reads']) {
        assert.ok(summary.textContent.includes(text), text);
    }

    // Settings filled from the workload (still editable).
    const st = data.workload.settings;
    const val = n => doc.querySelector(`[name="${n}"]`).value;
    assert.equal(val('insert_percent'), String(st.insert_percent));
    assert.equal(val('update_percent'), String(st.update_percent));
    assert.equal(val('delete_percent'), String(st.delete_percent));
    assert.equal(val('transaction_percent'), String(st.transaction_percent));
    assert.equal(val('find_percent'), '0');
    assert.equal(val('bulk_insert_percent'), '0');
    assert.equal(doc.getElementById('useTx').checked, true);
    assert.equal(doc.getElementById('dropColl').checked, true);
    assert.equal(doc.getElementById('skipSeed').checked, false);
    assert.match(doc.getElementById('effectiveSummary').textContent, /^Oplog workload · .* · 2 collections · 11 queries · inserts \d+% · updates \d+% · deletes \d+% · transactions \d+%/);
    assert.deepEqual(errors, []);
});

test('a saved workload is listed and chosen; scan and create failures are shown', async () => {
    const { w, doc } = await page({
        saved: [1],
        scanReply: () => ({ status: 400, body: { error: 'BSON entry 3: truncated document' } }),
        createReply: () => ({ status: 400, body: { error: 'namespace "x.y" has no operations in the oplog' } }),
    });
    w.selectMode('oplog');
    await settle();
    assert.equal(doc.getElementById('oplogSourceSaved').getAttribute('aria-checked'), 'true');
    const sel = doc.getElementById('oplogWorkloadSelect');
    assert.equal(sel.options.length, 2);
    assert.match(sel.options[1].textContent, /Shop oplog · shop\.orders, shop\.customers/);
    assert.equal(sel.value, 'fixture-workload-1', 'the newest workload is chosen');
    assert.equal(doc.getElementById('oplogSummaryBody').hidden, false);
    // The run-wide seed count does not apply; the per-collection counts do.
    assert.equal(doc.getElementById('seedDocumentCount').closest('.form-group').hidden, true);
    assert.equal(doc.getElementById('oplogSeedNote').hidden, false);
    w.selectMode('custom');
    assert.equal(doc.getElementById('seedDocumentCount').closest('.form-group').hidden, false);
    assert.equal(doc.getElementById('oplogSeedNote').hidden, true);
    w.selectMode('oplog');
    await settle();

    w.setOplogSource('import');
    chooseFiles(w, doc, 'oplogFiles', ['bad.bson']);
    await w.scanOplog();
    assert.match(doc.getElementById('oplogScanStatus').textContent, /Scan failed: BSON entry 3/);
    assert.equal(doc.getElementById('oplogScanStatus').dataset.state, 'error');
    await w.createOplogWorkload();
    assert.match(doc.getElementById('oplogCreateStatus').textContent, /Scan an oplog first/);
});

test('Launch needs a workload, confirms the drop, and sends only the workload id', async () => {
    const { w, doc } = await page({ saved: [1] });
    w.selectMode('oplog');
    await settle();
    const sel = doc.getElementById('oplogWorkloadSelect');
    sel.value = '';
    w.onOplogWorkloadPicked();
    assert.equal(w.validateConfigForm(), false);
    assert.equal(sel.getAttribute('aria-invalid'), 'true');
    assert.match(doc.getElementById(sel.dataset.errorFor).textContent, /Choose an oplog workload/);

    sel.value = 'fixture-workload-1';
    w.onOplogWorkloadPicked();
    assert.equal(sel.getAttribute('aria-invalid'), null);
    let asked = '';
    w.confirm = msg => { asked = msg; return false; };
    assert.equal(w.confirmOplogRun(), false);
    assert.match(asked, /drop and re-create and seed shop\.orders, shop\.customers on the target server/);

    doc.getElementById('selectedCollectionDefinitionId').value = 'stale';
    const fd = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(fd.get('operation_mode'), 'oplog');
    assert.equal(fd.get('oplog_workload_id'), 'fixture-workload-1');
    assert.equal(fd.get('default_workload'), 'false');
    assert.equal(fd.get('collection_definition_id'), null);
    assert.equal(fd.get('query_definition_id'), null);

    w.selectMode('custom');
    const custom = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(custom.get('oplog_workload_id'), null, 'other tasks never send the oplog workload');
    assert.equal(w.confirmOplogRun(), true);
});

test('a saved workload can be deleted after confirming', async () => {
    const data = readFixture('oplog.json');
    let workloads = [data.workload];
    const deletes = [];
    const p = await loadPage(fixture('trends'), {
        '/api/config': async () => ({ body: { URI: 'mongodb://fixture' } }),
        '/api/oplog/workloads': async (url, init) => {
            if ((init.method || 'GET') === 'DELETE') { deletes.push(url); workloads = []; return { body: { status: 'deleted' } }; }
            return { body: { workloads } };
        },
    });
    await settle();
    const { w, doc } = p;
    w.selectMode('oplog');
    await settle();
    const del = doc.getElementById('oplogWorkloadDelete');
    assert.equal(del.disabled, false, 'enabled with a workload chosen');
    assert.ok(del.classList.contains('btn-danger'));
    let asked = '';
    w.confirm = msg => { asked = msg; return false; };
    await w.deleteOplogWorkload();
    assert.deepEqual(deletes, []);
    assert.match(asked, /Delete the oplog workload "Shop oplog" and the collection and query definitions it created\? Completed runs keep their results\./);
    w.confirm = () => true;
    await w.deleteOplogWorkload();
    await settle();
    assert.deepEqual(deletes, ['/api/oplog/workloads?id=fixture-workload-1']);
    assert.equal(doc.getElementById('oplogWorkloadSelect').options.length, 1);
    assert.equal(del.disabled, true);
    assert.match(doc.getElementById('oplogWorkloadStatus').textContent, /Deleted "Shop oplog"/);
});

test('Completed Runs names the task of each run', async () => {
    const p = await loadPage(fixture('trends'), {
        '/api/stats': async () => ({ body: { isRunning: false } }),
        '/api/run-history': async () => ({ body: { dir: '/tmp/x', runs: [
            { id: 'r1', label: 'Oplog workload 2026-11-24 10:00', status: 'completed', mode: 'oplog', started_at: '2026-11-24T10:00:00Z', duration_sec: 60, total_ops: 10, avg_latency_ms: 1 },
            { id: 'r2', label: 'Custom workload 2026-11-24 09:00', status: 'completed', mode: 'custom', started_at: '2026-11-24T09:00:00Z', duration_sec: 60, total_ops: 10, avg_latency_ms: 1 },
        ] } }),
    });
    p.w.showRunHistory();
    await settle();
    const modes = [...p.doc.querySelectorAll('#runHistoryBody td[data-label="Mode"]')].map(td => td.textContent);
    assert.deepEqual(modes, ['Oplog workload', 'Custom workload']);
});


test('a workload made with its schema changes turns on Schema Changes (DDL) with its definition, once, and any DDL file can run instead', async () => {
    const data = readFixture('oplog.json');
    const plain = data.workload;
    const withDDL = { ...plain, id: 'wl-ddl', name: 'Shop DDL', ddl_definition_id: 'ddl-1', ddl_statements: 6,
        report: { ...plain.report, ddl: { written: 6, refused_total: 1, refused: [{ command: 'drop', namespace: 'shop.tmp2', reason: 'dropCollection only drops collections this DDL workload creates' }], options_not_kept: ['oplog createIndex shop.orders total_partial_range: partialFilterExpression'] } } };
    const posts = [];
    const p = await loadPage(fixture('trends'), {
        '/api/config': async () => ({ body: { URI: 'mongodb://fixture', Duration: '60s' } }),
        '/api/oplog/scan': async () => ({ body: data.scan }),
        '/api/oplog/workloads': async (url, init) => {
            if ((init.method || 'GET') === 'GET') return { body: { workloads: [withDDL, plain] } };
            posts.push([...init.body.entries()].map(([k, v]) => [k, typeof v === 'string' ? v : v.name]));
            return { body: { workload: withDDL } };
        },
        '/api/ddl-definitions/ddl-1': async () => ({ body: { id: 'ddl-1', name: 'Shop DDL (DDL)', content: '[{"operation":"createIndex"},{"operation":"renameCollection"}]' } }),
        '/api/ddl-definitions/own': async () => ({ body: { id: 'own', name: 'own', content: '[{"operation":"collMod"}]' } }),
        '/api/ddl-definitions': async () => ({ body: { definitions: [{ id: 'ddl-1', name: 'Shop DDL (DDL)' }, { id: 'own', name: 'own' }] } }),
    });
    const { w, doc, errors } = p;
    await settle();
    w.HTMLElement.prototype.scrollIntoView = () => {};
    w.selectMode('oplog');
    await settle(); await settle();
    const box = doc.getElementById('ddlEnabled');
    const sel = doc.getElementById('ddlDefinition');
    assert.equal(doc.getElementById('oplogWorkloadSelect').value, 'wl-ddl');
    assert.equal(box.checked, true, 'the workload brings its schema changes');
    assert.equal(sel.value, 'ddl-1');
    assert.equal(doc.getElementById('ddlSchedule').value, 'count');
    assert.equal(doc.getElementById('ddlCount').value, '6');
    assert.equal(doc.getElementById('ddlOrder').value, 'sequential');
    const summary = doc.getElementById('oplogSummaryBody').textContent;
    assert.match(summary, /6 statements in the DDL definition "Shop DDL \(DDL\)", run once each in oplog order during the workload/);
    assert.match(summary, /Not run \(1\): drop on shop.tmp2: dropCollection only drops/);
    assert.match(summary, /Options not kept: oplog createIndex shop.orders total_partial_range: partialFilterExpression/);
    let fd = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(fd.get('ddl_enabled'), 'true');
    assert.equal(fd.get('ddl_definition_id'), 'ddl-1');

    // The user picks another DDL file: choosing the same workload again keeps it.
    sel.value = 'own';
    w.onOplogWorkloadPicked();
    await settle();
    assert.equal(sel.value, 'own');

    // A workload without schema changes leaves a file the user chose.
    const pick = id => { const s = doc.getElementById('oplogWorkloadSelect'); s.value = id; s.dispatchEvent(new w.Event('change', { bubbles: true })); };
    pick(plain.id);
    await settle();
    assert.equal(box.checked, true, 'the DDL file the user chose stays on');
    assert.match(doc.getElementById('oplogSummaryBody').textContent, /To run schema changes with this workload, turn on Schema Changes \(DDL\) and choose a DDL file/);

    // Back to the DDL workload, then to the plain one: its own DDL is turned off again.
    pick('wl-ddl');
    await settle(); await settle();
    assert.equal(sel.value, 'ddl-1');
    pick(plain.id);
    await settle();
    assert.equal(box.checked, false, 'the earlier workload\'s schema changes do not run with another workload');
    fd = w.executionFormData(doc.getElementById('configForm'));
    assert.equal(fd.get('ddl_enabled'), 'false');

    // Creating a workload with the box sends ddl=true.
    w.setOplogSource('import');
    Object.defineProperty(doc.getElementById('oplogFiles'), 'files', { value: [new w.File(['x'], 'oplog.rs.bson')], configurable: true });
    await w.scanOplog();
    doc.querySelector('#oplogNsTable tbody tr input').checked = true;
    doc.getElementById('oplogDDL').checked = true;
    await w.createOplogWorkload();
    await settle();
    assert.ok(posts[0].some(([k, v]) => k === 'ddl' && v === 'true'));
    assert.equal(doc.getElementById('oplogDDL').checked, false, 'the import form is cleared');
    assert.deepEqual(errors, []);
});

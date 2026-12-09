// DOM tests for recency-skewed access: the Latest access pattern option and
// the key-age card, Completed Runs line, shown only when sequence keys were
// picked.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fixture, loadPage } from './harness.mjs';

const settle = () => new Promise(r => setTimeout(r, 10));
const view = { picked: 1000, older: [{ days: 30, count: 221, share: 0.221 }, { days: 90, count: 172, share: 0.172 }, { days: 365, count: 82, share: 0.082 }] };

async function page() {
    const p = await loadPage(fixture('trends'), {
        '/api/config': async () => ({ body: { URI: 'mongodb://fixture', InsightsEnabled: true } }),
    });
    await settle();
    return p;
}

test('the Latest access pattern shows its theta and submits it', async () => {
    const { w, doc, errors } = await page();
    const sel = doc.getElementById('accessPatternKind');
    assert.ok([...sel.options].some(o => o.value === 'latest'));
    const group = doc.querySelector('.ap-group[data-ap="latest"]');
    assert.equal(group.style.display, 'none');
    sel.value = 'latest';
    w.onAccessPatternKindChange();
    assert.equal(group.style.display, 'block');
    const fd = new w.FormData(doc.getElementById('configForm'));
    assert.equal(fd.get('access_pattern_kind'), 'latest');
    assert.equal(fd.get('access_pattern_latest_theta'), '0.99');
    assert.deepEqual(errors, []);
});

test('the Recent window access pattern shows its fields and submits them', async () => {
    const { w, doc, errors } = await page();
    const sel = doc.getElementById('accessPatternKind');
    assert.ok([...sel.options].some(o => o.value === 'recent'));
    const group = doc.querySelector('.ap-group[data-ap="recent"]');
    assert.equal(group.style.display, 'none');
    sel.value = 'recent';
    w.onAccessPatternKindChange();
    assert.equal(group.style.display, 'block');
    assert.equal(doc.querySelector('.ap-group[data-ap="latest"]').style.display, 'none');
    let fd = new w.FormData(doc.getElementById('configForm'));
    assert.equal(fd.get('access_pattern_kind'), 'recent');
    assert.equal(fd.get('access_pattern_recent_window'), '30d');
    assert.equal(fd.get('access_pattern_recent_traffic_percent'), '95');
    assert.equal(fd.get('access_pattern_recent_kind'), 'uniform');
    assert.equal(fd.get('access_pattern_history_kind'), 'uniform');
    doc.querySelector('[name="access_pattern_recent_traffic_percent"]').value = '99';
    doc.querySelector('[name="access_pattern_recent_kind"]').value = 'latest';
    fd = new w.FormData(doc.getElementById('configForm'));
    assert.equal(fd.get('access_pattern_recent_traffic_percent'), '99');
    assert.equal(fd.get('access_pattern_recent_kind'), 'latest');
    assert.deepEqual(errors, []);
});

test('the key age card shows the shares only when keys were picked', async () => {
    const { w, doc, errors } = await page();
    const card = doc.getElementById('keyAgeCard');
    assert.equal(card.style.display, 'none');
    w.renderKeyAges(view);
    assert.equal(card.style.display, '');
    assert.equal(doc.getElementById('keyAgeShares').textContent, '22.1% older than 30 days · 17.2% older than 90 days · 8.2% older than 365 days');
    assert.match(doc.getElementById('keyAgeBody').textContent, /1,000 keys picked/);
    w.renderKeyAges(undefined);
    assert.equal(card.style.display, 'none');
    assert.deepEqual(errors, []);
});

test('Completed Runs lists key ages for runs that stored them', async () => {
    const { w, errors } = await page();
    const run = { id: 'r1', status: 'completed', total_ops: 10, avg_latency_ms: 1 };
    assert.doesNotMatch(w.runHistoryRow(run), /Keys:/);
    assert.match(w.runHistoryRow({ ...run, key_ages: view }), /Keys: 22\.1% older than 30 days/);
    assert.deepEqual(errors, []);
});

test('a run on several servers shows every server\'s key ages', async () => {
    const { w, doc, errors } = await page();
    const other = { picked: 500, older: [{ days: 30, count: 480, share: 0.96 }, { days: 90, count: 455, share: 0.91 }, { days: 365, count: 330, share: 0.66 }] };
    const servers = [{ label: 'primary', key_ages: view }, { label: 'tiered', key_ages: other }];
    w.renderKeyAges(view, servers);
    const lines = [...doc.querySelectorAll('#keyAgeBody .key-age-server')].map(e => e.textContent);
    assert.deepEqual(lines, [
        'primary: 22.1% older than 30 days · 17.2% older than 90 days · 8.2% older than 365 days (1,000 keys picked)',
        'tiered: 96.0% older than 30 days · 91.0% older than 90 days · 66.0% older than 365 days (500 keys picked)',
    ]);
    // One server in the list is a run on one server: the run's own line.
    w.renderKeyAges(view, [servers[0]]);
    assert.equal(doc.getElementById('keyAgeShares').textContent, '22.1% older than 30 days · 17.2% older than 90 days · 8.2% older than 365 days');
    const row = w.runHistoryRow({ id: 'r2', status: 'completed', key_ages: view, server_key_ages: servers });
    assert.match(row, /Keys on primary: 22\.1% older than 30 days/);
    assert.match(row, /Keys on tiered: 96\.0% older than 30 days/);
    assert.doesNotMatch(row, /Keys: /);
    assert.deepEqual(errors, []);
});

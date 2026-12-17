// node --test test/   (needs `npm ci` in template/server first)
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import vm from 'node:vm';
import { inspect } from 'node:util';
import { inventory, readExport } from '../scripts/inventory.mjs';
import { scaffold, bundlePath, fill, checkDefault } from '../scripts/scaffold.mjs';
import { loadAll, context, requireSelect } from '../template/server/sources.mjs';
import { assemble, buildPage } from '../template/server/page.mjs';
import { createServer, showDashboard } from '../template/server/server.mjs';

const fixture = path.join(import.meta.dirname, 'fixture');
const tmp = (t) => { const d = fs.mkdtempSync(path.join(os.tmpdir(), 'dash-')); t.after(() => fs.rmSync(d, { recursive: true })); return d; };
const decisions = () => ({
  name: 'signups', audience: 'group:growth#member', owner: 'group:growth-leads#member', schedule: '0 14 * * *',
  connectors: {
    BigQuery: { adapter: 'bigquery', project: 'demo-project', location: 'US', maxBytesBilled: 1e9, credential: { provider: 'google-service-account', env: 'GOOGLE_KEY' } },
    Tracker: { adapter: 'mcp', url: 'https://tracker.example/mcp' },
  },
  sources: { targets: { adapter: 'snapshot', file: 'targets.csv' } },
});

// These answer getQueryResults as @google-cloud/bigquery 9.7.2 does: [rows, nextQuery,
// response]. A job still running is no rows and no error, and a page can be cut by size.
const pageOf = (rows, pageToken) => ({ maxResults, ...q }) => {
  const more = pageToken || (rows.length > maxResults ? 'more' : undefined);
  return [rows.slice(0, maxResults), more ? { ...q, maxResults, pageToken: more } : null, { jobComplete: true, pageToken: more }];
};
const stillRunning = (q) => [[], { ...q }, { jobComplete: false }];
const days = (...ns) => ns.map((n) => ({ n }));

// fakeCtx stands in for BigQuery and the MCP server, recording what they're asked.
function fakeCtx(dir, { statementType = 'SELECT', rows = [{ day: '2026-01-01', n: 4 }, { day: '2026-01-02', n: 6 }], annotations = {}, mcpError = false, answer, queryWaitMs, pages } = {}) {
  const asked = [], reads = [];
  return { asked, reads, ...context(dir, {
    queryWaitMs,
    bigquery: async () => ({ createQueryJob: async (o) => {
      asked.push(o);
      if (o.dryRun) return [{ metadata: { statistics: { query: { statementType, referencedTables: [{ projectId: 'p', datasetId: 'd', tableId: 't' }] } } } }];
      return [{ getQueryResults: async (q) => { reads.push(q); return (pages ? pages[Math.min(reads.length, pages.length) - 1] : pageOf(rows))(q); } }];
    } }),
    mcpClient: async () => ({ listTools: async () => ({ tools: [{ name: 'list_issues', annotations }] }), close: async () => {},
      callTool: async (c) => { asked.push(c); return mcpError ? { isError: true, content: [{ type: 'text', text: 'secret detail' }] } : answer ?? { content: [{ type: 'text', text: '{"nodes":[{"id":1},{"id":2}]}' }] }; } }),
  }) };
}

test('inventory reports whose access ran each connector and what the page cannot do', () => {
  const inv = inventory(readExport(fixture));
  assert.match(inv.connectors.BigQuery.ranAs, /each viewer/);
  assert.match(inv.connectors.Tracker.ranAs, /Alex/);
  assert.deepEqual(inv.page.calcs, ['total']);
  assert.deepEqual(inv.page.loaders, ['issues']);
  assert.deepEqual(inv.questions.map((q) => q.id), ['identity:Tracker', 'identity:BigQuery', 'twoAccounts', 'audience', 'schedule', 'owner', 'slack', 'files', 'filters']);
});

test('scaffold writes the fixed queries and the credential name OAP looks up', (t) => {
  const out = path.join(tmp(t), 'bundle');
  assert.deepEqual(scaffold(fixture, decisions(), out).fixedFilters, ['region']);
  const read = (f) => fs.readFileSync(path.join(out, f), 'utf8');
  assert.match(read('server/queries/signups.sql'), /region = 'EMEA'/);
  const cfg = JSON.parse(read('server/dashboard.json'));
  assert.deepEqual(cfg.datasets.find((d) => d.id === 'issues').source.args, { limit: 50 });
  assert.match(read('manifests/agentidentity.yaml'), /- name: signups-dash-creds/);
  assert.match(read('manifests/sidecartoolbox.yaml'), /name: signups-dash\n/);
  assert.equal(fs.existsSync(path.join(out, 'server/node_modules')), false);
});

test('scaffold refuses to guess', async (t) => {
  for (const [name, change, want] of [
    ['a source with no decision', (d) => { delete d.sources; }, /no decision for source targets/],
    ['no audience', (d) => { delete d.audience; }, /audience/],
    ['an output OAP has no channel for', (d) => { d.output = 'email'; }, /output/],
    ['no owner', (d) => { delete d.owner; }, /owner/],
    ['no spending limit', (d) => { delete d.connectors.BigQuery.maxBytesBilled; }, /maxBytesBilled/],
    ['two different credentials', (d) => { d.connectors.Tracker.credential = { provider: 'github-pat', env: 'T' }; }, /can hold one/],
  ]) await t.test(name, (t2) => { const d = decisions(); change(d); assert.throws(() => scaffold(fixture, d, path.join(tmp(t2), 'b')), want); });
});

// copyExport gives a test its own export folder to spoil, as a hostile artifact would.
function copyExport(t) {
  const top = tmp(t), dir = path.join(top, 'export'), out = path.join(top, 'out/bundle');
  fs.cpSync(fixture, dir, { recursive: true });
  fs.writeFileSync(path.join(top, 'private.txt'), 'not part of the dashboard');
  const edit = (f, change) => { const p = path.join(dir, f), v = JSON.parse(fs.readFileSync(p, 'utf8')); change(v); fs.writeFileSync(p, JSON.stringify(v)); };
  const tree = () => fs.readdirSync(top, { recursive: true }).filter((f) => !f.startsWith('export') && !f.startsWith('out/bundle')).sort();
  return { top, dir, out, edit, tree };
}

test('nothing in an artifact can place a file outside the bundle', async (t) => {
  for (const format of ['/../../../../escaped', '../../../../escaped', 'csv/../../../../../escaped', 'sh', { a: 1 }]) {
    await t.test(`source.format ${JSON.stringify(format)}: refused, and nothing is written`, (t2) => {
      const x = copyExport(t2);
      x.edit('datasets/targets.json', (d) => { d.source.format = format; });
      assert.throws(() => scaffold(x.dir, decisions(), x.out), /targets: snapshot format must be one of csv, tsv, json, text/);
      assert.deepEqual(x.tree(), ['private.txt']);
    });
  }
  await t.test('a format in capitals, or from the file name: accepted', (t2) => {
    const x = copyExport(t2);
    x.edit('datasets/targets.json', (d) => { d.source.format = 'CSV'; });
    scaffold(x.dir, decisions(), x.out);
    assert.ok(fs.existsSync(path.join(x.out, 'server/data/targets.csv')));
  });
  await t.test('an id inside a dataset document: ignored, the file name is the id', (t2) => {
    const x = copyExport(t2);
    for (const f of ['signups', 'targets']) x.edit(`datasets/${f}.json`, (d) => { d.id = '../../../../escaped'; });
    scaffold(x.dir, decisions(), x.out);
    assert.ok(fs.existsSync(path.join(x.out, 'server/queries/signups.sql')));
    assert.deepEqual(x.tree(), ['out', 'private.txt']);
  });
  await t.test('a title with a path in it: stays text', (t2) => {
    const x = copyExport(t2);
    x.edit('artifact.json', (a) => { a.title = '../../../../escaped'; });
    scaffold(x.dir, decisions(), x.out);
    assert.deepEqual(x.tree(), ['out', 'private.txt']);
  });
});

test('a bundle path that leaves the bundle is refused', () => {
  for (const f of ['../x', 'server/../../x', '/etc/x', '.', '../bundle-2/x']) assert.throws(() => bundlePath('/tmp/bundle', f), /outside/, f);
  assert.equal(bundlePath('/tmp/bundle', 'server/..x'), '/tmp/bundle/server/..x');
});

test('nothing outside the export folder is read into a bundle', async (t) => {
  for (const name of ['page/leak.js', 'datasets/leak.json', 'params.json']) {
    await t.test(`${name} is a link to a file elsewhere: refused`, (t2) => {
      const x = copyExport(t2);
      fs.rmSync(path.join(x.dir, name), { force: true });
      fs.symlinkSync(path.join(x.top, 'private.txt'), path.join(x.dir, name));
      assert.throws(() => readExport(x.dir), /outside the export folder/);
    });
  }
  for (const file of ['../private.txt', 'linked.txt', 'ABSOLUTE']) {
    await t.test(`a snapshot of ${file}: refused`, (t2) => {
      const x = copyExport(t2), d = decisions();
      fs.symlinkSync('../private.txt', path.join(x.dir, 'linked.txt'));
      d.sources.targets = { adapter: 'snapshot', format: 'text', file: file === 'ABSOLUTE' ? path.join(x.top, 'private.txt') : file };
      assert.throws(() => scaffold(x.dir, d, x.out), /outside the export folder/);
    });
  }
  await t.test('an export folder that is itself reached through a link: accepted', (t2) => {
    const x = copyExport(t2), link = path.join(x.top, 'link');
    fs.symlinkSync(x.dir, link);
    scaffold(link, decisions(), x.out);
  });
});

test('a title with a YAML line break in it stays one comment', (t) => {
  const x = copyExport(t);
  x.edit('artifact.json', (a) => { a.title = 'Signups\u0085requires: {}\nagent: {}'; });
  scaffold(x.dir, decisions(), x.out);
  assert.match(fs.readFileSync(path.join(x.out, 'oap.yaml'), 'utf8'), /^# Signups requires: \{\} agent: \{\}, exported/);
});

test('what a page loads and the export would leave out is reported', async (t) => {
  const D3 = ['https://cdn.jsdelivr.net/npm/d3@7', 'https://cdn.jsdelivr.net/npm/d3@7.9.0/dist/d3.min.js', 'https://d3js.org/d3.v7.min.js', 'https://unpkg.com/d3', '//unpkg.com/d3@7/dist/d3.js', 'https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js'];
  const files = { 'helper.js': 'helper()', 'page.css': 'b{}' };
  for (const [name, html, want] of [
    ['a script saved with the page: kept', '<script src="./helper.js?v=2"></script>', { scripts: ['helper()'] }],
    ['a script not saved with the page: stops the export', '<script src="lost.js"></script>', { breaks: [/lost\.js isn't in page\//] }],
    ['a script at a web address: stops the export', '<script src="https://cdn.example/chart.umd.js"></script>', { breaks: [/https:\/\/cdn\.example\/chart\.umd\.js.*page\/chart\.umd\.js/] }],
    ['an inline module script: stops the export', '<script type="module">dash.calc()</script>', { breaks: [/module/] }],
    ['a saved module script: stops the export', '<script type=module src="helper.js"></script>', { breaks: [/helper\.js.*module/] }],
    ['a script that needs a compiler: stops the export', '<script type="text/babel">x</script>', { breaks: [/text\/babel/] }],
    ['d3, which the export supplies: no report', D3.map((u) => `<script src="${u}"></script>`).join(''), {}],
    ['a d3 the export does not supply: stops the export', '<script src="https://d3js.org/d3.v5.min.js"></script><script src="https://unpkg.com/d3-sankey@0.12"></script>', { breaks: [/d3\.v5/, /d3-sankey/] }],
    ['data and templates: kept in the page', '<script type="application/json" id="x">{}</script>', { html: /application\/json/ }],
    ['a script in a comment: not run, no report', '<!-- <script src="lost.js"></script> <link rel="stylesheet" href="lost.css"> -->', {}],
    ['a saved stylesheet: kept', '<link rel="stylesheet" href="page.css">', { html: /<style>b\{\}<\/style>/ }],
    ['a stylesheet that is missing or has no address: reported, and the page still works', '<link rel="stylesheet" href="https://fonts.example/css?family=X"><link rel="stylesheet">', { looks: [/fonts\.example/, /no address/] }],
    ['an icon or a connection hint: no report', '<link rel="icon" href="x.ico"><link rel="preconnect" href="https://fonts.example">', {}],
  ]) await t.test(name, () => {
    const got = assemble((f) => ({ 'index.html': html, ...files })[f] ?? null);
    const check = (found, wanted = []) => { assert.equal(found.length, wanted.length, JSON.stringify(found)); wanted.forEach((re, i) => assert.match(found[i].what, re)); };
    check(got.dropped.filter((d) => d.breaks), want.breaks);
    check(got.dropped.filter((d) => !d.breaks), want.looks);
    assert.deepEqual(got.scripts, want.scripts || []);
    if (want.html) assert.match(got.html, want.html);
  });
});

test('an export missing a script its page needs never reports success', async (t) => {
  const x = copyExport(t), index = path.join(x.dir, 'page/index.html');
  fs.appendFileSync(index, '<script src="lost.js"></script><link rel="stylesheet" href="https://fonts.example/css">');
  const inv = inventory(readExport(x.dir));
  assert.match(inv.page.unsupported.join('\n'), /lost\.js[\s\S]*fonts\.example/);
  assert.equal(inv.questions.filter((q) => q.id.startsWith('page:')).length, 2);
  assert.match(scaffold(x.dir, decisions(), x.out).todo.join('\n'), /lost\.js[\s\S]*fonts\.example/);

  const dir = path.join(x.out, 'server'), ctx = fakeCtx(dir), rows = path.join(x.top, 'rows');
  fs.symlinkSync(path.join(import.meta.dirname, '../template/server/node_modules'), path.join(dir, 'node_modules'));
  fs.mkdirSync(rows);
  for (const id of ['issues', 'signups']) fs.writeFileSync(path.join(rows, `${id}.json`), '[{"id":1}]');
  const preview = () => spawnSync(process.execPath, [path.join(dir, 'preview.mjs'), '--rows', rows], { encoding: 'utf8' });
  const res = await showDashboard({ dir, ctx });
  assert.equal(res.isError, true);
  assert.match(res.content[0].text, /lost\.js/);
  assert.equal(ctx.asked.length, 0, 'no query is paid for');
  let run = preview();
  assert.equal(run.status, 1);
  assert.match(run.stderr, /lost\.js/);
  assert.equal(fs.existsSync(path.join(dir, 'preview.html')), false);

  // Once the owner has the tag removed, only the styling is still reported.
  const page = path.join(dir, 'page/index.html');
  fs.writeFileSync(page, fs.readFileSync(page, 'utf8').replace('<script src="lost.js"></script>', ''));
  assert.equal((await showDashboard({ dir, ctx })).isError, undefined);
  run = preview();
  assert.equal(run.status, 0, run.stderr);
  assert.match(run.stdout, /left out: .*fonts\.example/);
});

test('a filter default goes into a query only when its rule allows it', () => {
  assert.equal(fill({ q: "r='{{r}}'" }, { r: { enum: ['a'] } }, { r: 'a' }).q, "r='a'");
  assert.deepEqual(fill({ n: '{{n}}' }, { n: { type: 'number', minimum: 1 } }, { n: 3 }), { n: 3 });
  assert.throws(() => checkDefault('r', "a' OR 1=1", { pattern: '[a-z]+' }), /breaks its own rule/);
  assert.throws(() => checkDefault('r', 'a', undefined), /no rule/);
  assert.throws(() => checkDefault('r', 'a', { type: 'string' }), /breaks its own rule/);
});

test('only a SELECT runs, and only after a dry run', async (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const cfg = JSON.parse(fs.readFileSync(path.join(out, 'server/dashboard.json')));
  const ctx = fakeCtx(path.join(out, 'server'), { statementType: 'DELETE' });
  const got = await loadAll(cfg, ctx);
  assert.match(got.signups.error, /single SELECT/);
  assert.equal(ctx.asked.filter((a) => a.query && !a.dryRun).length, 0);
  assert.throws(() => requireSelect(undefined), /unknown/);
});

test('a destructive MCP tool is refused, and empty CSV cells are null', async (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const cfg = JSON.parse(fs.readFileSync(path.join(out, 'server/dashboard.json')));
  const got = await loadAll(cfg, fakeCtx(path.join(out, 'server'), { annotations: { destructiveHint: true } }));
  assert.match(got.issues.error, /destructive/);
  assert.deepEqual([...got.targets.data], [{ month: '2026-01', target: '10' }, { month: '2026-02', target: null }]);
});

test('a result over the row cap is marked truncated', async (t) => {
  const out = path.join(tmp(t), 'b'), d = decisions(); d.connectors.BigQuery.maxRows = 1; scaffold(fixture, d, out);
  const cfg = JSON.parse(fs.readFileSync(path.join(out, 'server/dashboard.json')));
  const got = await loadAll(cfg, fakeCtx(path.join(out, 'server')));
  assert.equal(got.signups.truncated, true);
  assert.equal(got.signups.data.length, 1);
});

test('BigQuery rows count as complete only when the job is done and no page is left', async (t) => {
  const out = path.join(tmp(t), 'b'), d = decisions(); d.connectors.BigQuery.maxRows = 3; scaffold(fixture, d, out);
  const cfg = JSON.parse(fs.readFileSync(path.join(out, 'server/dashboard.json')));
  const failed = () => { throw new Error('Resources exceeded during query execution'); };
  for (const [name, fake, want] of [
    ['a job that is still running at first: waits, then returns its rows', { pages: [stillRunning, pageOf(days(1, 2))] }, { n: [1, 2], truncated: false, tokens: [undefined, undefined] }],
    ['a job that fails while running: error', { pages: [stillRunning, failed] }, { error: /Resources exceeded/ }],
    ['a job that never finishes: error, not an empty result', { pages: [stillRunning], queryWaitMs: 50 }, { error: /did not finish/ }],
    ['a request that never answers: error', { pages: [() => new Promise(() => {})], queryWaitMs: 50 }, { error: /did not finish/ }],
    ['a short page with a token: reads the next one', { pages: [pageOf(days(1), 'p2'), pageOf(days(2))] }, { n: [1, 2], truncated: false, tokens: [undefined, 'p2'] }],
    ['an empty page with a token: reads the next one', { pages: [pageOf([], 'p2'), pageOf(days(1))] }, { n: [1], truncated: false, tokens: [undefined, 'p2'] }],
    ['exactly the cap: complete', { rows: days(1, 2, 3) }, { n: [1, 2, 3], truncated: false, tokens: [undefined] }],
    ['exactly the cap, then a token: reads on, and is complete if nothing follows', { pages: [pageOf(days(1, 2, 3), 'p2'), pageOf([])] }, { n: [1, 2, 3], truncated: false, tokens: [undefined, 'p2'] }],
    ['over the cap across pages: cut to the cap and marked', { pages: [pageOf(days(1, 2), 'p2'), pageOf(days(3, 4), 'p3')] }, { n: [1, 2, 3], truncated: true, tokens: [undefined, 'p2'] }],
    ['over the cap in one page: cut to the cap and marked', { rows: days(1, 2, 3, 4, 5) }, { n: [1, 2, 3], truncated: true, tokens: [undefined] }],
  ]) await t.test(name, async () => {
    const ctx = fakeCtx(path.join(out, 'server'), fake), { signups } = await loadAll(cfg, ctx);
    if (want.error) { assert.equal(signups.kind, 'error'); assert.match(signups.error, want.error); return; }
    assert.deepEqual([signups.data?.map((r) => r.n), signups.truncated], [want.n, want.truncated]);
    assert.deepEqual(ctx.reads.map((q) => q.pageToken), want.tokens);
    // The cost limits reach the job that is billed.
    const job = ctx.asked.find((a) => a.query && !a.dryRun);
    assert.equal(job.maximumBytesBilled, '1000000000');
    assert.ok(job.jobTimeoutMs > 0);
  });
});

test('an MCP answer or a saved copy that says there is more is marked truncated', async (t) => {
  const dir = tmp(t), rows = [{ id: 1, has_more: true, next: 'https://x.example' }];
  const load = async (answer) => {
    const got = await loadAll({ datasets: [{ id: 'a', source: { adapter: 'mcp', tool: 'list_issues' } }] }, fakeCtx(dir, { answer }));
    return got.a;
  };
  for (const [name, v, want] of [
    ['Relay page info below the top: truncated', { issues: { nodes: rows, pageInfo: { hasNextPage: true, endCursor: 'c' } } }, true],
    ['has_more: truncated', { data: rows, has_more: true }, true],
    ['a next cursor: truncated', { items: rows, nextCursor: 'c' }, true],
    ['a next link: truncated', { results: rows, next: 'https://x.example/?page=2' }, true],
    ['a next page object: truncated', { results: rows, paging: { next: { after: '10' } } }, true],
    ['a BigQuery page token: truncated', { rows, jobComplete: true, pageToken: 't' }, true],
    ['a BigQuery job still running: truncated', { jobComplete: false }, true],
    ['an incomplete search: truncated', { items: rows, incomplete_results: true }, true],
    ['the last page: complete', { nodes: rows, pageInfo: { hasNextPage: false, endCursor: 'c' } }, undefined],
    ['a cursor beside has_more false: complete', { data: rows, has_more: false, next_cursor: 'c' }, undefined],
    ['an empty cursor: complete', { data: rows, response_metadata: { next_cursor: '' } }, undefined],
    ['fields of a row, not of the answer: complete', rows, undefined],
  ]) await t.test(name, async () => {
    const text = JSON.stringify(v);
    assert.equal((await load({ content: [{ type: 'text', text }] })).truncated, want);
    assert.equal((await load({ structuredContent: { result: v }, content: [] })).truncated, want);
    fs.writeFileSync(path.join(dir, 'a.json'), text);
    const saved = await loadAll({ datasets: [{ id: 'a', source: { adapter: 'snapshot', file: 'a.json', format: 'json' } }] }, context(dir));
    assert.equal(saved.a.truncated, want);
  });
  await t.test('an answer with nothing readable in it: error, not an empty result', async () => {
    assert.match((await load({ content: [{ type: 'image', data: '', mimeType: 'image/png' }] })).error, /no text or data/);
  });
});

// drawPage runs the page's runtime against a stand-in for the browser and returns
// what its notice says.
async function drawPage(sources, script = '') {
  const el = () => ({ textContent: '', hidden: false, dataset: {}, addEventListener() {}, querySelectorAll: () => [] });
  const els = { 'oap-boot': { textContent: JSON.stringify({ params: {}, queryParams: [], titles: {}, sources }) } };
  class Observer { observe() {} }
  const window = { addEventListener() {} }; window.parent = window;
  const page = vm.createContext({ window, console, navigator: {}, ResizeObserver: Observer, MutationObserver: Observer, requestAnimationFrame: (fn) => fn(),
    document: { documentElement: el(), body: el(), getElementById: (id) => (els[id] ||= el()) } });
  vm.runInContext(fs.readFileSync(path.join(import.meta.dirname, '../template/server/dash-runtime.js'), 'utf8'), page);
  page.dash = window.dash;
  vm.runInContext(script, page);
  await window.dash.start();
  return els['oap-notice'].textContent;
}

test('the page says so when an answer was cut short, whatever its shape', async () => {
  const loader = (fn) => `dash.loader('a', ${fn});`;
  for (const answer of [{ data: [{ n: 1 }] }, { nodes: [{ n: 1 }] }]) {
    for (const script of ['', loader('({ answer }) => ({ count: 1 })'), loader('({ answer }) => [{ n: 1 }]')]) {
      assert.match(await drawPage({ a: { kind: 'answer', answer, truncated: true } }, script), /^Incomplete: a\./, `${JSON.stringify(answer)} ${script}`);
      assert.equal(await drawPage({ a: { kind: 'answer', answer } }, script), '');
    }
  }
});

test('a credential never shows up in an error or a log', async (t) => {
  const dir = tmp(t), logged = [];
  fs.writeFileSync(path.join(dir, 'q.sql'), 'SELECT 1');
  fs.writeFileSync(path.join(dir, 'm.mjs'), 'export const load = async ({ env }) => { throw new Error(`401 for key ${env.DASH_TEST_KEY}`); };');
  t.mock.method(console, 'error', (...a) => logged.push(a.map((v) => (typeof v === 'string' ? v : inspect(v))).join(' ')));
  t.after(() => { delete process.env.DASH_TEST_KEY; });
  const bigquery = { adapter: 'bigquery', sql: 'q.sql', project: 'demo-project', credentialEnv: 'DASH_TEST_KEY' };
  const mcp = { adapter: 'mcp', url: 'https://tracker.example/mcp', tool: 'x', credentialEnv: 'DASH_TEST_KEY' };
  const module = { adapter: 'module', module: 'm.mjs', credentialEnv: 'DASH_TEST_KEY' };
  for (const [name, source, value, want] of [
    ['a key that is not JSON: says so', bigquery, 'SEKRETabcdef', /DASH_TEST_KEY is not a valid JSON service account key/],
    ['a key damaged in the middle: says so', bigquery, '{"private_key": SEKRETabcdef}', /DASH_TEST_KEY is not a valid JSON/],
    ['a key that is JSON but not an object: says so', bigquery, '"SEKRETabcdef"', /DASH_TEST_KEY is not a valid JSON/],
    ['a token with a line break: says so', mcp, 'SEKRETabc\ndef', /DASH_TEST_KEY has a character a token can't have/],
    ['a module that repeats its key: hidden', module, 'SEKRETabcdef', /401 for key \[credential\]/],
  ]) await t.test(name, async () => {
    process.env.DASH_TEST_KEY = value; logged.length = 0;
    const { a } = await loadAll({ datasets: [{ id: 'a', source }] }, context(dir));
    assert.match(a.error, want);
    assert.doesNotMatch(`${a.error} ${logged.join(' ')}`, /SEKR/);
    assert.match(logged.join(' '), /dataset a failed/);
  });
});

test('one failed source: the agent gets the reason, viewers do not', async (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const dir = path.join(out, 'server');
  fs.symlinkSync(path.join(import.meta.dirname, '../template/server/node_modules'), path.join(dir, 'node_modules'));
  const res = await showDashboard({ dir, ctx: fakeCtx(dir, { mcpError: true }) });
  assert.match(res.content[0].text, /secret detail/);
  assert.doesNotMatch(res.content[1].resource.text, /secret detail/);
  assert.deepEqual(res.content[1].resource._meta, { ui: { csp: {} }, 'agentprimitives.authzed.com/replace': true });
  const small = JSON.parse(fs.readFileSync(path.join(dir, 'dashboard.json'))); small.maxPageBytes = 1000;
  const over = await showDashboard({ dir, ctx: fakeCtx(dir), config: small });
  assert.equal(over.isError, true);
  assert.equal(over.content.length, 1);
});

test('data and scripts cannot break out of the page', () => {
  const html = buildPage({ config: { title: '<b>', params: {} }, asOf: 'now', pageDir: path.join(fixture, 'page'),
    sources: { signups: { kind: 'rows', data: [{ x: '</script><img src=x>' }] } } });
  assert.doesNotMatch(html, /<img src=x>/);
  assert.match(html, /<title>&lt;b&gt;<\/title>/);
  assert.match(html, /#total\{font-weight:600\}/);
});

test('the server answers health checks and MCP, and overlapping calls share one run', async (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const dir = path.join(out, 'server'), ctx = fakeCtx(dir);
  const srv = createServer({ dir, ctx }); await new Promise((r) => srv.listen(0, '127.0.0.1', r)); t.after(() => srv.close());
  const base = `http://127.0.0.1:${srv.address().port}`;
  assert.equal((await fetch(`${base}/healthz`)).status, 200);
  const { Client } = await import('../template/server/node_modules/@modelcontextprotocol/sdk/dist/esm/client/index.js');
  const { StreamableHTTPClientTransport } = await import('../template/server/node_modules/@modelcontextprotocol/sdk/dist/esm/client/streamableHttp.js');
  const c = new Client({ name: 't', version: '1' }); await c.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`))); t.after(() => c.close());
  assert.deepEqual((await c.listTools()).tools.map((x) => x.name), ['show_dashboard']);
  const [a, b] = await Promise.all([c.callTool({ name: 'show_dashboard' }), c.callTool({ name: 'show_dashboard' })]);
  assert.equal(a.content[1].resource.uri, 'ui://signups/dashboard');
  assert.equal(b.content.length, 2);
  assert.equal(ctx.asked.filter((x) => x.query && !x.dryRun).length, 1);
});

test('scaffold says what the page still needs', (t) => {
  const d = decisions(), dir = tmp(t);
  fs.writeFileSync(path.join(dir, 'all.sql'), 'SELECT day, region, n FROM t');
  d.connectors.BigQuery.sqlFile = path.join(dir, 'all.sql');
  d.sources.issues = { adapter: 'drop' };
  const { todo } = scaffold(fixture, d, path.join(dir, 'b'));
  assert.match(todo.join('\n'), /still refers to issues/);
  assert.match(todo.join('\n'), /region no longer filters the query/);
  fs.writeFileSync(path.join(dir, 'all.sql'), "SELECT '{{region}}'");
  assert.throws(() => scaffold(fixture, d, path.join(dir, 'c')), /still has a \{\{filter\}\}/);
});

test('rows from a module are final, so the page must not run its old loader on them', async (t) => {
  const dir = tmp(t);
  fs.writeFileSync(path.join(dir, 'm.mjs'), 'export const load = async ({ env }) => [{ id: 1, key: typeof env.PATH }];');
  const got = await loadAll({ datasets: [{ id: 'a', source: { adapter: 'module', module: 'm.mjs' } }] }, context(dir));
  assert.equal(got.a.finished, true);
  assert.deepEqual(got.a.data, [{ id: 1, key: 'string' }]);
});

test('a complete page is reused for a minute, one with a failure is not', async (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const dir = path.join(out, 'server');
  const { Client } = await import('../template/server/node_modules/@modelcontextprotocol/sdk/dist/esm/client/index.js');
  const { StreamableHTTPClientTransport } = await import('../template/server/node_modules/@modelcontextprotocol/sdk/dist/esm/client/streamableHttp.js');
  for (const [mcpError, want] of [[false, [1, 1, 2]], [true, [1, 2, 3]]]) {
    let now = 0; const ctx = fakeCtx(dir, { mcpError });
    const srv = createServer({ dir, ctx, clock: () => now }); await new Promise((r) => srv.listen(0, '127.0.0.1', r)); t.after(() => srv.close());
    const c = new Client({ name: 't', version: '1' }); await c.connect(new StreamableHTTPClientTransport(new URL(`http://127.0.0.1:${srv.address().port}/mcp`))); t.after(() => c.close());
    const runs = [];
    for (const at of [0, 59_000, 120_000]) { now = at; await c.callTool({ name: 'show_dashboard' }); runs.push(ctx.asked.filter((x) => x.query && !x.dryRun).length); }
    assert.deepEqual(runs, want, `mcpError ${mcpError}`);
  }
});

test('the button, the agent class and the agent instructions agree on one signal', (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const read = (f) => fs.readFileSync(path.join(out, f), 'utf8');
  assert.match(read('server/dash-runtime.js'), /type: 'intent'.*intent: 'refresh_dashboard'/);
  assert.match(read('manifests/agentclass.yaml'), /intent is "refresh_dashboard"/);
  assert.match(read('manifests/agentclass.yaml'), /interactions: \[user_message, mcp_ui_action\]/);
});

// Each of these stopped a real install: found by running one, not by lint.
test('the bundle asks for what a running cluster insists on', (t) => {
  const out = path.join(tmp(t), 'b'); scaffold(fixture, decisions(), out);
  const read = (f) => fs.readFileSync(path.join(out, f), 'utf8');
  assert.match(read('manifests/sidecartoolbox.yaml'), /stateImpact: stateless/);
  assert.match(read('manifests/sidecartoolbox.yaml'), /\n  mcpUiWidgets:\n    leadPage: true\n/);
  assert.match(read('oap.yaml'), /kind: browser\n\s+role: output/);
  assert.doesNotMatch(read('oap.yaml'), /kind: bento/);
  scaffold(fixture, { ...decisions(), output: 'slack' }, path.join(out, '../s'));
  assert.match(fs.readFileSync(path.join(out, '../s/oap.yaml'), 'utf8'), /kind: slack\n\s+role: output/);
  assert.match(read('schedule.yaml'), /ownerless:\n\s+permission: "group:growth-leads#member"/);
  assert.match(read('schedule.yaml'), /dashboard\."\n\n\s+meta routing_key/);
});

// node preview.mjs [--rows <dir>] [--my-login]
// --rows uses saved rows, <dir>/<id>.json, and queries nothing. --my-login uses this
// machine's Google login for BigQuery in place of the service account key.
// Runs the queries once, writes preview.html, and prints what
// each source returned and which BigQuery tables the service account must read.
import fs from 'node:fs';
import path from 'node:path';
import { context, loadAll } from './sources.mjs';
import { buildPage, readPage } from './page.mjs';

const dir = import.meta.dirname;
const config = JSON.parse(fs.readFileSync(path.join(dir, 'dashboard.json'), 'utf8'));
if (process.argv.includes('--my-login')) for (const d of config.datasets) if (d.source.adapter === 'bigquery') delete d.source.credentialEnv;
const at = process.argv.indexOf('--rows');
if (at > 0) {
  for (const d of config.datasets) {
    if (d.source.adapter === 'snapshot') continue;
    d.source = { adapter: 'snapshot', file: path.relative(dir, path.resolve(process.argv[at + 1], `${d.id}.json`)), format: 'json', finished: d.source.adapter === 'module' };
  }
  console.log('SAVED ROWS: no query was run');
}
try {
  for (const d of readPage(path.join(dir, 'page')).dropped) console.log(`left out: ${d.what}`);
} catch (err) { console.error(`preview: ${err.message}. No query was run`); process.exit(1); }
const sources = await loadAll(config, context(dir));
const html = buildPage({ config, sources, asOf: `${new Date().toISOString().slice(0, 16).replace('T', ' ')} UTC`, pageDir: path.join(dir, 'page') });
fs.writeFileSync(path.join(dir, 'preview.html'), html);
for (const [id, s] of Object.entries(sources)) console.log(`${id}: ${s.kind === 'error' ? `FAILED ${s.error}` : s.data ? `${s.data.length} rows` : 'answer loaded'}${s.truncated ? ' (TRUNCATED)' : ''}`);
const tables = [...new Set(Object.values(sources).flatMap((s) => s.tables || []))].sort();
if (tables.length) console.log(`tables read:\n  ${tables.join('\n  ')}`);
for (const [id, s] of Object.entries(sources)) if (s.scanned !== undefined) console.log(`${id}: scans ${(s.scanned / 1e9).toFixed(2)} GB a run`);
// Everyone who opens the page can read every column sent, drawn or not.
const code = fs.readdirSync(path.join(dir, 'page')).map((f) => fs.readFileSync(path.join(dir, 'page', f), 'utf8')).join('\n');
for (const [id, s] of Object.entries(sources)) {
  const unused = (s.columns || Object.keys((Array.isArray(s.answer) && s.answer[0]) || {})).filter((c) => !new RegExp(`\\b${c.replace(/\W/g, '\\$&')}\\b`).test(code));
  if (unused.length) console.log(`${id}: sent to viewers but never named in the page: ${unused.join(', ')}`);
}
if (config.pageFilters?.length) console.log(`the page itself must now filter by: ${config.pageFilters.join(', ')}. Change each one and check the figures move`);
const bytes = Buffer.byteLength(html);
console.log(`preview.html: ${bytes} bytes of ${config.maxPageBytes} allowed`);
if (bytes > config.maxPageBytes || Object.values(sources).some((s) => s.kind === 'error')) process.exitCode = 1;

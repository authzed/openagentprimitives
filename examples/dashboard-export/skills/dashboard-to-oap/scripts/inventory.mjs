#!/usr/bin/env node
// node inventory.mjs <export-dir>
// Reads a saved dashboard and prints, as JSON, what it queries, whose access that
// used, what the page needs, and the questions its owner must answer. Everything
// comes from what the dashboard stored; nothing is inferred about the data.
import fs from 'node:fs';
import path from 'node:path';
import { assemble } from '../template/server/page.mjs';

export const CLIENT_ONLY = new Set(['chatInsights']);
const BLANK = /\{\{\s*([A-Za-z_]\w*)\s*\}\}/g;

// contains says whether p is a path below root, going by the paths alone.
export function contains(root, p) {
  const rel = path.relative(root, p);
  return rel !== '' && rel !== '..' && !rel.startsWith(`..${path.sep}`) && !path.isAbsolute(rel);
}

// inside finds a file of the export, and refuses one that leads out of it by name or
// by a link: what is read here goes into a page that others open.
export function inside(dir, name) {
  const real = fs.realpathSync(path.resolve(dir, name));
  if (!contains(fs.realpathSync(dir), real)) throw new Error(`${name} is outside the export folder`);
  return real;
}

export function readExport(dir) {
  const json = (f, dflt) => {
    if (!fs.existsSync(path.join(dir, f))) return dflt;
    const text = fs.readFileSync(inside(dir, f), 'utf8');
    try { return JSON.parse(text); } catch (err) { throw new Error(`${f} is not valid JSON, save it again from the artifact: ${err.message}`); }
  };
  const list = (d) => (fs.existsSync(path.join(dir, d)) ? fs.readdirSync(path.join(dir, d)).sort() : []);
  return {
    artifact: json('artifact.json', {}), settings: json('settings.json', null), params: json('params.json', {}),
    datasets: list('datasets').filter((f) => f.endsWith('.json')).map((f) => ({ ...json(`datasets/${f}`), id: f.slice(0, -5) })), // The document can't rename itself: ids become paths.
    page: list('page').map((f) => ({ name: f, text: fs.readFileSync(inside(dir, `page/${f}`), 'utf8') })),
  };
}

// droppedFrom lists what index.html asks for and the exported page won't have.
export const droppedFrom = (x) => (x.page.some((f) => f.name === 'index.html') ? assemble((name) => x.page.find((f) => f.name === name)?.text ?? null).dropped : []);

export const blanksIn = (v) => [...new Set([...JSON.stringify(v ?? null).matchAll(BLANK)].map((m) => m[1]))];

// sqlOf finds the argument holding SQL: the one the dashboard labels, else a usual name.
export function sqlOf(source) {
  const args = source.args || {};
  const key = Object.entries(source.langs || {}).find(([k, l]) => /sql/i.test(l) && typeof args[k] === 'string')?.[0]
    ?? ['sql', 'query', 'statement'].find((k) => typeof args[k] === 'string' && /^\s*(--.*\n|\/\*[\s\S]*?\*\/|\s)*(select|with)\b/i.test(args[k]));
  return key ? { key, text: args[key] } : null;
}

export function inventory(x) {
  const code = x.page.filter((f) => /\.(html|js)$/.test(f.name)).map((f) => f.text).join('\n');
  const shared = x.settings?.shared || {};
  const connectors = {}, files = [], savedRows = [];
  for (const d of x.datasets) {
    const s = d.source || {}, kind = s.kind || 'query';
    if (kind === 'file') { files.push({ dataset: d.id, title: d.title, name: s.name, fixed: Boolean(d.fixed) }); continue; }
    if (kind === 'store') { savedRows.push({ dataset: d.id, title: d.title, path: s.path }); continue; }
    const c = (connectors[s.connector] ||= { ranAs: shared[s.connector] ? `one person's access (shared by ${shared[s.connector].name || 'an editor'})` : 'each viewer\'s own access', queries: [] });
    c.queries.push({ dataset: d.id, title: d.title, tool: s.tool, sql: Boolean(sqlOf({ ...s, langs: d.langs })), filters: blanksIn(s.args), certified: Boolean(d.certifiedAs) });
  }
  const ids = (re) => [...new Set([...code.matchAll(re)].map((m) => m[1]))].sort();
  const filters = [...new Set(Object.values(connectors).flatMap((c) => c.queries.flatMap((q) => q.filters)))].sort();
  const dropped = droppedFrom(x);
  const page = {
    files: x.page.map((f) => ({ name: f.name, bytes: Buffer.byteLength(f.text) })),
    unusedParams: Object.keys(x.params).filter((p) => !filters.includes(p) && !new RegExp(`\\b${p}\\b`).test(code)),
    calcs: ids(/dash\.calc\(\s*['"`]([\w-]+)/g), loaders: ids(/dash\.loader\(\s*['"`]([\w-]+)/g),
    // What the exported page can't do. Each needs a change or a decision.
    unsupported: [
      [/\bcall\s*\(\s*['"`]/, 'a loader asks its connector for more pages with call(): fetch them in a module source'],
      [/claude\.use\(\s*['"`]/, 'the page uses claude.use(): saved rows, connector actions or downloads'],
      [/read\.(governed|sheet)\b/, 'a loader uses read.governed or read.sheet: return rows from a module source'],
      [/\/_blob\//, 'the page shows an uploaded image by its claude.ai address: inline it as a data: URL'],
      [/\bimport\s*\(/, 'the page loads a script with import(), which an exported page can\'t do: put its code in an ordinary script'],
    ].filter(([re]) => re.test(code)).map(([, why]) => why).concat(dropped.map((d) => d.what)),
  };

  const questions = [];
  const one = Object.keys(connectors).length === 1;
  for (const [name, c] of Object.entries(connectors)) {
    questions.push({ id: `identity:${name}`, ask: `In Claude, the ${name} queries ran with ${c.ranAs}. On the cluster they run on a schedule with nobody signed in. Which account should they use?`,
      recommend: 'An account made for this dashboard, not a person\'s login, with read access to only what these queries use.',
      alsoNeed: c.queries.some((q) => q.sql) ? 'The project that pays for queries, its location, and the most one refresh may scan.' : 'The address of an MCP server or REST API that takes a fixed key, and how it returns long lists.' });
  }
  if (!one && Object.keys(connectors).length) questions.push({ id: 'twoAccounts', ask: `The dashboard reads ${Object.keys(connectors).join(' and ')}, and one dashboard can hold only one credential. Which source can do without: by being public, a fixed copy, or left out?`,
    recommend: 'Keep the source that changes most live.' });
  const audience = { owner: 'only its owner', users: 'specific people or groups', org: 'everyone in the organization', public: 'anyone with the link' }[x.artifact.read] || 'an audience this export could not read';
  questions.push({ id: 'audience', ask: `In Claude, the dashboard is open to ${audience}. Who should see it on OAP? Every viewer will see everything the account above can query through this dashboard, even rows they could not see themselves.`,
    recommend: 'A SpiceDB group that already exists on the cluster.' });
  questions.push({ id: 'schedule', ask: `In Claude, queries ran when someone opened the page${x.settings?.updates ? ` (setting: ${JSON.stringify(x.settings.updates)})` : ''}. On OAP they run on a schedule, and when someone presses Refresh or asks the agent. How often, and in which time zone? Anyone in the audience can refresh, and each refresh runs every query.`,
    recommend: 'Once a day, after the source tables update.' });
  questions.push({ id: 'owner', ask: 'Who owns the dashboard on OAP? Owners can approve what its agent asks for, so this is not the same as who can see it.',
    recommend: 'A small SpiceDB group, not the whole audience.' });
  questions.push({ id: 'slack', ask: 'Should a Slack channel hear about each refresh? Without one, nobody is told when a refresh finishes or fails: people see it when they open the dashboard.',
    recommend: 'No Slack, unless someone must act when a refresh fails.' });
  if (files.length) questions.push({ id: 'files', ask: `${files.length} source(s) are uploaded files: ${files.map((f) => f.dataset).join(', ')}. Which can be replaced by a live query, and against which existing tables? The rest can ship as fixed copies, readable by every viewer.`,
    recommend: 'A live query for anything that changes.' });
  if (savedRows.length) questions.push({ id: 'savedRows', ask: `${savedRows.map((f) => f.dataset).join(', ')} hold rows people typed into the page. OAP has nowhere to save them from an exported page. Leave them out?`, recommend: 'Leave out, or keep a fixed copy.' });
  if (filters.length) questions.push({ id: 'filters', ask: `The filter(s) ${filters.join(', ')} change the query itself, which an exported page cannot do. Fix each at its default, or load every option and filter on the page?`,
    recommend: 'Load every option when the result stays small, else fix it.' });
  for (const [i, why] of page.unsupported.entries()) questions.push({ id: `page:${i + 1}`, ask: `Part of the page can't work as it is: ${why}. Change it or remove it?`,
    recommend: dropped.some((d) => d.breaks && d.what === why) ? 'Keep what it does. Remove it only if no figure or control needs it.' : 'Remove it unless someone relies on it.' });
  return { artifact: x.artifact, connectors, files, savedRows, page, questions };
}

if (process.argv[1] === import.meta.filename) {
  if (!process.argv[2]) { console.error('usage: node inventory.mjs <export-dir>'); process.exit(2); }
  try { console.log(JSON.stringify(inventory(readExport(process.argv[2])), null, 2)); } catch (err) { console.error(`inventory: ${err.message}`); process.exit(1); }
}

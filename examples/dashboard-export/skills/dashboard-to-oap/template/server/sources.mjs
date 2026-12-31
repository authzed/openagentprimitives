// Loads each dataset named in dashboard.json. Every query is fixed when the image
// is built: nothing here takes SQL or arguments from a caller.
import fs from 'node:fs/promises';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { inspect } from 'node:util';
import { setTimeout as sleep } from 'node:timers/promises';
import { dsvFormat } from 'd3-dsv';

const DEFAULT_MAX_ROWS = 50_000;
// The page stops waiting for a refresh after five minutes. Stopping sooner lets the
// agent say why.
const QUERY_WAIT_MS = 4 * 60_000;

// plain turns the BigQuery client's value objects into what the page expects:
// dates as text, exact decimals as numbers where no digits are lost.
function plain(v) {
  if (v === null || typeof v !== 'object') return typeof v === 'bigint' ? String(v) : v;
  if (Array.isArray(v)) return v.map(plain);
  if (Buffer.isBuffer(v)) return v.toString('base64');
  if (typeof v.value === 'string' && v.constructor?.name?.startsWith('BigQuery')) return v.value;
  if (v.constructor?.name === 'Big') return String(Number(v)) === v.toString() ? Number(v) : v.toString();
  return Object.fromEntries(Object.entries(v).map(([k, x]) => [k, plain(x)]));
}

// requireSelect refuses anything but a single SELECT, going by BigQuery's own
// parse of the statement and not by reading the text.
export function requireSelect(stats) {
  const type = stats?.query?.statementType;
  if (type !== 'SELECT') throw new Error(`the query must be a single SELECT, BigQuery says it is ${type || 'unknown'}`);
}

// queryRows reads a job's rows, stopping once there are more than max. The client
// reports a running job as no rows and a page cut by size as a short one, neither
// with an error, so only a finished job with no page left is a whole result. Its
// autoPaginate does nothing when maxResults is set.
async function queryRows(job, max, waitMs) {
  let timer, late = false;
  const tooLong = new Promise((_, reject) => {
    timer = setTimeout(() => { late = true; reject(new Error(`the query did not finish within ${waitMs / 1000} seconds`)); }, waitMs);
  });
  const read = async () => {
    let rows = [], next = { maxResults: max + 1, autoPaginate: false };
    while (next && rows.length <= max && !late) {
      const [page, nextQuery, response] = await job.getQueryResults(next);
      if (!response?.jobComplete) { await sleep(250); continue; }
      rows = rows.concat(page);
      next = nextQuery;
    }
    return rows;
  };
  try { return await Promise.race([read(), tooLong]); } finally { clearTimeout(timer); }
}

async function bigquery(src, ctx) {
  const query = await fs.readFile(path.join(ctx.dir, src.sql), 'utf8');
  const bq = await ctx.bigquery(src);
  const opts = { query, location: src.location, useLegacySql: false, maximumBytesBilled: src.maxBytesBilled };
  const [dry] = await bq.createQueryJob({ ...opts, dryRun: true });
  requireSelect(dry.metadata.statistics);
  const tables = (dry.metadata.statistics.query.referencedTables || []).map((t) => `${t.projectId}.${t.datasetId}.${t.tableId}`);
  const scanned = Number(dry.metadata.statistics.query.totalBytesProcessed || 0);
  const max = src.maxRows || DEFAULT_MAX_ROWS;
  const waitMs = ctx.queryWaitMs ?? QUERY_WAIT_MS;
  // jobTimeoutMs has BigQuery stop a job nobody is waiting for any more.
  const [job] = await bq.createQueryJob({ ...opts, jobTimeoutMs: waitMs });
  // One row past the cap tells a full result from a cut one.
  const rows = await queryRows(job, max, waitMs);
  const data = rows.slice(0, max).map(plain);
  return { kind: 'rows', data, columns: Object.keys(data[0] || {}), truncated: rows.length > max, tables, scanned };
}

// cutShort says whether an answer reports that it isn't whole, in the usual words for
// it: Relay, GitHub, Slack, HubSpot, BigQuery and the like. It looks around the rows
// and not in them, where the same names are just data. A list that stops at its limit
// without saying so can't be told from a whole one.
function cutShort(v, depth = 0) {
  if (!v || typeof v !== 'object' || Array.isArray(v) || depth > 3) return false;
  const fields = Object.entries(v).map(([k, x]) => [k.toLowerCase().replace(/[^a-z]/g, ''), x]);
  const has = (names, test) => fields.some(([k, x]) => names.includes(k) && test(x));
  const more = ['hasmore', 'hasnext', 'hasnextpage'];
  if (has(['truncated', 'istruncated', 'incompleteresults', ...more], (x) => x === true) || has(['jobcomplete', 'islast'], (x) => x === false)) return true;
  // Some services send a cursor with the last page too, so a plain "no more" wins.
  if (!has(more, (x) => x === false)) {
    if (has(['nextcursor', 'nextpagetoken', 'nexttoken', 'nextpage', 'pagetoken', 'nextlink', 'odatanextlink'], Boolean)) return true;
    if (has(['next'], (x) => (typeof x === 'string' ? /^https?:/.test(x) : x && typeof x === 'object'))) return true;
  }
  return fields.some(([, x]) => cutShort(x, depth + 1));
}

async function mcp(src, ctx) {
  const client = await ctx.mcpClient(src);
  try {
    const { tools } = await client.listTools();
    const tool = tools.find((t) => t.name === src.tool);
    if (!tool) throw new Error(`the MCP server has no tool ${src.tool}`);
    if (tool.annotations?.destructiveHint && !tool.annotations?.readOnlyHint) {
      throw new Error(`${src.tool} is marked destructive by its server, so the dashboard will not call it`);
    }
    const res = await client.callTool({ name: src.tool, arguments: src.args || {} });
    const texts = (res.content || []).filter((c) => c.type === 'text').map((c) => c.text);
    if (res.isError) throw new Error(`${src.tool} failed: ${texts.join(' ').slice(0, 300)}`);
    const items = texts.map((t) => { try { return JSON.parse(t); } catch { return t; } });
    let answer = res.structuredContent ?? items[0];
    if (answer === undefined) throw new Error(`${src.tool} returned no text or data`);
    if (answer && typeof answer === 'object' && Object.keys(answer).length === 1 && 'result' in answer) answer = answer.result;
    if (typeof answer === 'string') { try { answer = JSON.parse(answer); } catch { /* the loader reads text */ } }
    // The page's own dash.loader turns the answer into rows.
    return { kind: 'answer', answer, ...(items.length > 1 || res.structuredContent ? { items } : {}), args: src.args || {}, truncated: [answer, res.structuredContent, ...items].some((v) => cutShort(v)) || undefined };
  } finally { await client.close(); }
}

async function snapshot(src, ctx) {
  const text = await fs.readFile(path.join(ctx.dir, src.file), 'utf8');
  if (src.format === 'json') {
    const v = JSON.parse(text);
    if (src.finished && Array.isArray(v)) return { kind: 'rows', data: v, columns: Object.keys(v[0] || {}), truncated: false, finished: true };
    return { kind: 'answer', answer: v, truncated: cutShort(v) || undefined };
  }
  if (src.format === 'text') return { kind: 'answer', answer: text };
  const head = text.split('\n', 1)[0];
  const sep = src.format === 'tsv' ? '\t' : [',', ';', '\t'].sort((a, b) => head.split(b).length - head.split(a).length)[0];
  const rows = dsvFormat(sep).parse(text.replace(/^\uFEFF/, ''), (d) => Object.fromEntries(Object.entries(d).map(([k, v]) => [k, v === '' ? null : v])));
  return { kind: 'rows', data: rows, columns: rows.columns, truncated: false, text };
}

// module is the escape hatch: sources/<id>.mjs exports load({fetch, env}) and
// returns rows. For paging, public APIs, or anything the adapters don't cover.
async function module_(src, ctx) {
  const mod = await import(pathToFileURL(path.join(ctx.dir, src.module)));
  const out = await mod.load({ fetch, env: process.env });
  const data = Array.isArray(out) ? out : out.data;
  if (!Array.isArray(data)) throw new Error(`${src.module} must return rows`);
  // finished: a loader the page still has for this source expects the connector's
  // answer, not these rows, so the page skips it.
  return { kind: 'rows', data, columns: Object.keys(data[0] || {}), truncated: Boolean(out.truncated), finished: true };
}

const ADAPTERS = { bigquery, mcp, snapshot, module: module_ };

function credential(src) {
  if (!src.credentialEnv) return undefined;
  const v = process.env[src.credentialEnv];
  if (!v) throw new Error(`no credential: ${src.credentialEnv} is not set`);
  return v;
}

// Parser and HTTP errors quote what they were given, and loadAll's errors go to the
// agent. So a bad key or token is named here, never quoted.
function serviceAccountKey(src) {
  const raw = credential(src);
  if (!raw) return undefined;
  let key;
  try { key = JSON.parse(raw); } catch { /* refused below */ }
  if (!key || typeof key !== 'object') throw new Error(`${src.credentialEnv} is not a valid JSON service account key`);
  return key;
}
function bearerToken(src) {
  const token = credential(src)?.trim();
  if (token && !/^[\x20-\x7e]+$/.test(token)) throw new Error(`${src.credentialEnv} has a character a token can't have, such as a line break`);
  return token;
}
// hideCredential covers code this file doesn't control, a module's above all.
function hideCredential(src, text) {
  const v = process.env[src.credentialEnv]?.trim();
  return v ? text.replaceAll(v, '[credential]') : text;
}

export function context(dir, overrides = {}) {
  const clients = new Map();
  return {
    dir,
    async bigquery(src) {
      const key = `${src.project}`;
      if (!clients.has(key)) {
        const { BigQuery } = await import('@google-cloud/bigquery');
        const credentials = serviceAccountKey(src);
        // Without credentialEnv the client uses the machine's own login: preview only.
        clients.set(key, new BigQuery({ projectId: src.project, ...(credentials ? { credentials } : {}) }));
      }
      return clients.get(key);
    },
    async mcpClient(src) {
      const { Client } = await import('@modelcontextprotocol/sdk/client/index.js');
      const { StreamableHTTPClientTransport } = await import('@modelcontextprotocol/sdk/client/streamableHttp.js');
      const token = bearerToken(src);
      const client = new Client({ name: 'dashboard-sidecar', version: '0.1.0' });
      await client.connect(new StreamableHTTPClientTransport(new URL(src.url), token ? { requestInit: { headers: { authorization: `Bearer ${token}` } } } : {}));
      return client;
    },
    ...overrides,
  };
}

// loadAll runs every dataset. One failure doesn't hide the others: it comes back
// as {kind: 'error'}, the page names it in a notice at the top, and the agent is told.
export async function loadAll(config, ctx) {
  const entries = await Promise.all(config.datasets.map(async (d) => {
    try {
      const run = ADAPTERS[d.source.adapter];
      if (!run) throw new Error(`unknown adapter ${d.source.adapter}`);
      return [d.id, await run(d.source, ctx)];
    } catch (err) {
      console.error(`dataset ${d.id} failed:`, hideCredential(d.source, inspect(err)));
      return [d.id, { kind: 'error', error: hideCredential(d.source, String(err?.message || err)) }];
    }
  }));
  return Object.fromEntries(entries);
}

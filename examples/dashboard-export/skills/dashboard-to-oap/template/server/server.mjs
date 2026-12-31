// The dashboard's MCP server, run by OAP as a sidecar beside the agent. One tool,
// no arguments: run the fixed queries, build the page, hand it to OAP to show.
import http from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import { Server } from '@modelcontextprotocol/sdk/server/index.js';
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js';
import { CallToolRequestSchema, ListToolsRequestSchema } from '@modelcontextprotocol/sdk/types.js';
import { context, loadAll } from './sources.mjs';
import { buildPage, readPage } from './page.mjs';

const TOOL = {
  name: 'show_dashboard',
  description: 'Run the dashboard\'s queries and show the result to everyone viewing this session. Returns the row count of each source and any that failed.',
  inputSchema: { type: 'object', properties: {}, additionalProperties: false },
  annotations: { readOnlyHint: true },
};
const errorResult = (text) => ({ isError: true, content: [{ type: 'text', text }] });

export async function showDashboard({ dir, ctx = context(dir), config = JSON.parse(fs.readFileSync(path.join(dir, 'dashboard.json'), 'utf8')), now = new Date() }) {
  // Before the queries: a page that can't be built shouldn't cost them.
  try { readPage(path.join(dir, 'page')); } catch (err) { return errorResult(`The dashboard was not replaced. ${err.message}`); }
  const sources = await loadAll(config, ctx);
  const failed = Object.entries(sources).filter(([, s]) => s.kind === 'error');
  const told = failed.map(([id, s]) => `${id}: ${s.error}`).join('; ');
  if (failed.length === config.datasets.length) return errorResult(`No source loaded, so the dashboard was not replaced. ${told}`);
  const asOf = `${now.toISOString().slice(0, 16).replace('T', ' ')} UTC`;
  const html = buildPage({ config, sources, asOf, pageDir: path.join(dir, 'page') });
  const bytes = Buffer.byteLength(html), max = config.maxPageBytes;
  if (bytes > max) return errorResult(`The page is ${bytes} bytes, over this cluster's ${max} byte limit, so the dashboard was not replaced. Its queries must return fewer rows.`);
  const facts = { as_of: asOf, page_bytes: bytes, failed: failed.map(([id, s]) => ({ source: id, error: s.error })),
    sources: Object.fromEntries(Object.entries(sources).filter(([, s]) => s.kind !== 'error').map(([id, s]) => [id, { rows: s.data?.length, truncated: s.truncated || undefined }])) };
  return { content: [
    { type: 'text', text: JSON.stringify(facts) },
    // The stable address and the replace flag let a later run take this widget's place;
    // OAP versions without that feature ignore the flag. Declaring a policy, even an empty one, is what lets OAP apply the page's inline styles.
    { type: 'resource', resource: { uri: `ui://${config.name}/dashboard`, mimeType: 'text/html', text: html, _meta: { ui: { csp: {} }, 'agentprimitives.authzed.com/replace': true } } },
  ] };
}

// How long a finished page is handed out again instead of running the queries anew.
// Anyone viewing can press Refresh, and each run costs what the queries cost.
const REUSE_MS = 60_000;

export function createServer({ dir, ctx, clock = Date.now }) {
  let running = null, last = null;
  // Calls that overlap share one run, so an impatient refresh costs one set of queries.
  const call = () => {
    if (last && clock() - last.at < REUSE_MS) return last.result;
    return (running ||= showDashboard({ dir, ctx }).then((result) => {
      // A page with a source missing isn't kept, so a retry really retries.
      last = !result.isError && !JSON.parse(result.content[0].text).failed.length ? { at: clock(), result } : null;
      return result;
    }).finally(() => { running = null; }));
  };
  return http.createServer(async (req, res) => {
    const { pathname } = new URL(req.url, 'http://localhost');
    if (pathname === '/healthz') { res.writeHead(200).end('ok'); return; }
    if (pathname !== '/mcp') { res.writeHead(404).end(); return; }
    const mcp = new Server({ name: 'dashboard', version: '0.1.0' }, { capabilities: { tools: {} } });
    mcp.setRequestHandler(ListToolsRequestSchema, () => ({ tools: [TOOL] }));
    mcp.setRequestHandler(CallToolRequestSchema, async ({ params }) => {
      if (params.name !== TOOL.name) return errorResult(`unknown tool ${params.name}`);
      try { return await call(); } catch (err) { console.error('show_dashboard failed:', err); return errorResult(`The dashboard could not be built: ${err.message}`); }
    });
    const transport = new StreamableHTTPServerTransport({ sessionIdGenerator: undefined, enableJsonResponse: true });
    res.on('close', () => { transport.close(); mcp.close(); });
    try { await mcp.connect(transport); await transport.handleRequest(req, res); } catch (err) {
      console.error('request failed:', err);
      if (!res.headersSent) res.writeHead(500).end();
    }
  });
}

if (process.argv[1] === import.meta.filename) {
  const port = Number(process.env.MCP_PORT || 8080);
  createServer({ dir: import.meta.dirname }).listen(port, '0.0.0.0', () => console.log(`dashboard sidecar listening on ${port}`));
}

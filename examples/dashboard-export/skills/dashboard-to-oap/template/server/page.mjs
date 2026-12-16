// Builds the one self-contained HTML document OAP shows as a widget: the
// dashboard's own page code, unchanged, over dash-runtime.js and the loaded data.
import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';

const require = createRequire(import.meta.url);
const here = import.meta.dirname;

const safeJS = (js) => js.replace(/<\/(script)/gi, '<\\/$1').replace(/<!--/g, '<\\!--');
const safeJSON = (v) => JSON.stringify(v).replace(/</g, '\\u003c').replace(/[\u2028\u2029]/g, (c) => `\\u${c.charCodeAt(0).toString(16)}`);
const escapeHTML = (s) => String(s).replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
const attr = (tag, name) => (tag.match(new RegExp(`\\s${name}\\s*=\\s*(?:"([^"]*)"|'([^']*)'|([^\\s>]+))`, 'i')) || []).slice(1).find((v) => v !== undefined);

// assemble splits the stored page into markup and scripts. Claude runs a page's
// scripts in order once its markup is in place, each in its own scope.
export function assemble(dir) {
  const file = (name) => {
    const p = path.join(dir, path.basename(name));
    return fs.existsSync(p) ? fs.readFileSync(p, 'utf8') : null;
  };
  const scripts = [];
  let html = file('index.html');
  if (html === null) throw new Error('page/index.html is missing');
  html = html.replace(/<script\b([^>]*)>([\s\S]*?)<\/script\s*>/gi, (whole, attrs, body) => {
    const tag = `<script ${attrs}>`, type = attr(tag, 'type'), src = attr(tag, 'src');
    if (type && !/javascript/i.test(type)) return type === 'module' ? '' : whole;
    const text = src ? file(src) : body;
    if (text !== null) scripts.push(text);
    return '';
  });
  html = html.replace(/<link\b[^>]*>/gi, (tag) => {
    const css = /stylesheet/i.test(attr(tag, 'rel') || '') ? file(attr(tag, 'href') || '') : null;
    return css === null ? '' : `<style>${css}</style>`;
  }).replace(/<meta\s+name="dash-[^>]*>\s*/gi, '');
  return { html, scripts };
}

export function buildPage({ config, sources, asOf, pageDir = path.join(here, 'page') }) {
  const { html, scripts } = assemble(pageDir);
  // Viewers get which source failed, not the connector's message.
  const sent = Object.fromEntries(Object.entries(sources).map(([id, s]) => {
    if (s.kind === 'error') return [id, { kind: 'error' }];
    const { tables, scanned, ...rest } = s;
    return [id, rest];
  }));
  const boot = { params: config.params || {}, queryParams: config.queryParams || [], sources: sent, titles: Object.fromEntries((config.datasets || []).map((d) => [d.id, d.title || d.id])), asOf, title: config.title };
  const d3 = fs.readFileSync(path.join(path.dirname(require.resolve('d3')), '../dist/d3.min.js'), 'utf8');
  const read = (f) => fs.readFileSync(path.join(here, f), 'utf8');
  return `<!doctype html><html lang="${escapeHTML(config.lang || 'en')}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>${escapeHTML(config.title)}</title><style>${read('theme.css')}</style></head><body>
<div id="oap-bar"><span id="oap-asof">Data loaded ${escapeHTML(asOf)}</span> <span id="oap-refresh-status" role="status"></span> <button id="oap-refresh" type="button" hidden>Refresh</button></div>
<div id="oap-notice" role="alert" hidden></div>
<div id="dash-root">${html}</div>
<script>${safeJS(d3)}</script>
<script type="application/json" id="oap-boot">${safeJSON(boot)}</script>
<script>${safeJS(read('dash-runtime.js'))}</script>
${scripts.map((s) => `<script>(() => {\n${safeJS(s)}\n})();</script>`).join('\n')}
<script>dash.start();</script>
</body></html>`;
}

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

// The page gets d3 from buildPage, so a tag for the same major version isn't missed.
const D3_MAJOR = '7';
function isD3(url) {
  const version = url.match(/\bd3(?:@[~^]?|\/|\.v)(\d+)/)?.[1];
  return (!version || version === D3_MAJOR) && /^d3(@[\w.~^-]*)?(\.v\d+)?(\.min)?(\.js)?$/.test(path.posix.basename(url));
}

// assemble splits the stored page into markup and scripts. Claude runs a page's
// scripts in order once its markup is in place, each in its own scope. read returns
// a page file's text, or null. dropped lists what the page asks for and won't get:
// with breaks, code it may need to draw a figure, else only its looks.
export function assemble(read) {
  const scripts = [], dropped = [];
  const name = (url) => path.posix.basename(url.replace(/[?#].*$/s, ''));
  const file = (url) => (name(url) ? read(name(url)) : null);
  const short = (s) => (s.length > 120 ? `${s.slice(0, 120)}...` : s);
  let html = read('index.html');
  if (html === null) throw new Error('page/index.html is missing');
  // Matching comments too keeps what is commented out from running or being reported.
  html = html.replace(/<!--[\s\S]*?-->|<script\b([^>]*)>([\s\S]*?)<\/script\s*>/gi, (whole, attrs, body) => {
    if (attrs === undefined) return whole;
    const tag = `<script ${attrs}>`, type = attr(tag, 'type'), src = attr(tag, 'src'), which = src ? `the script ${short(src)}` : 'an inline script';
    if (type && !/(java|ecma)script/i.test(type)) {
      const isModule = /^\s*module\s*$/i.test(type);
      if (!isModule && !/babel|jsx|tsx|typescript/i.test(type)) return whole;
      dropped.push({ breaks: true, what: `${which} is ${isModule ? 'a module' : `of type ${short(type)}`}, which doesn't run in an exported page: rewrite it as an ordinary script, or remove its tag` });
      return '';
    }
    const text = src ? file(src) : body;
    if (text !== null) scripts.push(text);
    else if (!isD3(src.replace(/[?#].*$/s, ''))) dropped.push({ breaks: true, what: `${which} isn't in page/, so it can't run: save a copy as page/${short(name(src))}, or remove its tag` });
    return '';
  });
  html = html.replace(/<!--[\s\S]*?-->|<link\b[^>]*>/gi, (tag) => {
    if (tag.startsWith('<!--')) return tag;
    if (!/stylesheet/i.test(attr(tag, 'rel') || '')) return '';
    const href = attr(tag, 'href'), css = href ? file(href) : null;
    if (css !== null) return `<style>${css}</style>`;
    dropped.push({ breaks: false, what: href ? `the stylesheet ${short(href)} isn't in page/, so its styling is left out: save a copy as page/${short(name(href))}, or check the page looks right without it` : 'a stylesheet with no address is left out' });
    return '';
  }).replace(/<meta\s+name="dash-[^>]*>\s*/gi, '');
  return { html, scripts, dropped };
}

// readPage assembles a saved page, and refuses one that lost a script. A script that
// never ran raises no error, so its figures would stay blank and the refresh would
// still look like a success.
export function readPage(dir) {
  const page = assemble((name) => {
    const p = path.join(dir, name);
    return fs.statSync(p, { throwIfNoEntry: false })?.isFile() ? fs.readFileSync(p, 'utf8') : null;
  });
  const lost = page.dropped.filter((d) => d.breaks).map((d) => d.what);
  if (lost.length) throw new Error(`page/index.html needs code this export can't run: ${lost.join('; ')}`);
  return page;
}

export function buildPage({ config, sources, asOf, pageDir = path.join(here, 'page') }) {
  const { html, scripts } = readPage(pageDir);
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

// The part of Claude's dashboard page API (`dash`) that a page needs to draw data
// that is already loaded. Not here, because nothing on OAP answers them: saved rows
// (claude.use('db')), connectors called from the page, and loaders that page with call().
(() => {
  const boot = JSON.parse(document.getElementById('oap-boot').textContent);
  const root = document.getElementById('dash-root');
  const copy = (v) => JSON.parse(JSON.stringify(v));
  let params = copy(boot.params), memo = new Map(), started = false, scheduled = false;
  const calcs = new Map(), loaders = new Map(), draws = new Map(), listeners = [], mounted = new Map();
  const loaded = new Map();
  const errors = [], blocked = new Set();
  let broken = false;
  const fail = (what, err) => { if (what !== 'filter') broken = true; console.error(`[dash] ${what}`, err); errors.push(`${what}: ${err?.message || err}`); };
  const asRows = (v) => [v, v?.rows, v?.data, v?.results].find((x) => Array.isArray(x) && x.every((r) => r && typeof r === 'object' && !Array.isArray(r)));
  const result = (status, data, extra = {}) => ({ status, data, message: undefined, refreshing: false, truncated: false, meta: [], ...extra });
  const rowsResult = (rows, columns, truncated) => Object.assign(result('ok', rows, { truncated: Boolean(truncated) }), { columns: columns || Object.keys(rows[0] || {}) });

  const unsupported = (name) => () => { throw new Error(`${name} isn't available in an exported dashboard`); };
  const parsed = async (answer) => {
    const rows = asRows(answer);
    if (!rows) throw new Error('the answer holds no rows this export can read');
    return { data: rows, columns: Object.keys(rows[0] || {}), truncated: Boolean(answer.truncated), meta: [] };
  };
  const read = { bigquery: parsed, snowflake: parsed, databricks: parsed, governed: unsupported('read.governed'), sheet: unsupported('read.sheet') };

  // load settles one source: a loader where the page has one, else rows as they came.
  async function load(id, src) {
    if (src.kind === 'error') return result('error', [], { message: 'This source did not load.' });
    const loader = loaders.get(id);
    if (!loader || src.finished) {
      const rows = src.kind === 'rows' ? src.data : asRows(src.answer);
      return rows ? rowsResult(rows, src.columns, src.truncated) : result('ok', src.answer, { truncated: Boolean(src.truncated) });
    }
    const answer = src.kind === 'rows' ? (src.text ?? { rows: src.data, truncated: src.truncated }) : src.answer;
    const out = await loader.fn({ answer, items: src.items || [answer], args: src.args || {}, read, call: unsupported('call()') });
    const rows = Array.isArray(out) ? out : out?.rows ?? out?.data;
    return Array.isArray(rows) ? Object.assign(rowsResult(rows, out.columns, out.truncated || src.truncated), { meta: out.meta || [] }) : result('ok', rows ?? out, { truncated: Boolean(src.truncated) });
  }

  function data(id) {
    if (calcs.has(id)) {
      if (memo.has(id)) return memo.get(id);
      const { inputs, fn } = calcs.get(id);
      memo.set(id, result('error', null, { message: `${id} depends on itself` }));
      const ins = inputs.map(data);
      const bad = ins.find((d) => d.status !== 'ok');
      let out;
      if (bad) out = result(bad.status, null, { message: bad.message });
      else {
        try {
          const v = fn(...ins.map((d) => d.data));
          out = Array.isArray(v) ? rowsResult(v) : result('ok', v);
          out.truncated = ins.some((d) => d.truncated);
        } catch (err) { fail(`calc ${id}`, err); out = result('error', null, { message: String(err?.message || err) }); }
      }
      memo.set(id, out);
      return out;
    }
    return loaded.get(id) || (id in boot.sources ? result('loading', []) : result('missing', []));
  }

  // States the page's CSS may use, and skeletons the type would have removed.
  function stamp() {
    root.querySelectorAll('[data-source]').forEach((el) => {
      const states = el.getAttribute('data-source').split(/\s+/).filter(Boolean).map((id) => data(id));
      const s = states.some((d) => d.status === 'loading') ? 'loading' : states.some((d) => d.status !== 'ok') ? 'error'
        : states.length && states.every((d) => Array.isArray(d.data) && !d.data.length) ? 'empty' : '';
      if (s) el.setAttribute('data-dash-source-state', s); else el.removeAttribute('data-dash-source-state');
      if (s !== 'loading') el.classList.remove('dash-skeleton');
    });
  }

  function drawOne(name) {
    const def = draws.get(name);
    if (!def) return;
    root.querySelectorAll('[data-draw]').forEach((el) => {
      if (el.getAttribute('data-draw') !== name || el.closest('[hidden]') || el.parentElement.closest('[data-draw]')) return;
      try {
        if (typeof def === 'function') { def(el); return; }
        if (!mounted.has(el)) { el.replaceChildren(); mounted.set(el, { made: def.mount?.(el), def }); }
        def.update?.(el, mounted.get(el).made);
      } catch (err) {
        fail(`draw ${name}`, err);
        const m = mounted.get(el);
        mounted.delete(el);
        if (m) try { def.unmount?.(el, m.made); } catch (e) { fail(`unmount ${name}`, e); }
      }
    });
  }

  // notice says what can't be trusted. A page that reads a failed source's rows gets
  // none, and would otherwise draw a zero that looks real.
  function notice() {
    const named = (test) => Object.keys(boot.sources).filter((id) => test(data(id))).map((id) => boot.titles[id] || id).join(', ');
    const failed = named((d) => d.status === 'error'), cut = named((d) => d.truncated);
    const text = [failed && `Did not load: ${failed}. Figures that use it are missing or wrong.`, cut && `Incomplete: ${cut}. Figures that use it are too low.`,
      blocked.size && `Can't be changed here: ${[...blocked].join(', ')}. The figures still use the original setting.`,
      broken && 'Part of this dashboard failed to draw.'].filter(Boolean).join(' ');
    const el = document.getElementById('oap-notice');
    if (el.textContent !== text) el.textContent = text;
    el.hidden = !text;
  }

  function render() {
    scheduled = false;
    mounted.forEach((m, el) => { if (!el.isConnected) { mounted.delete(el); try { m.def.unmount?.(el, m.made); } catch (e) { fail('unmount', e); } } });
    listeners.forEach((fn) => { try { fn(); } catch (err) { fail('onData', err); } });
    draws.forEach((_, name) => drawOne(name));
    stamp();
    notice();
  }
  const schedule = () => { if (started && !scheduled) { scheduled = true; requestAnimationFrame(render); } };

  function setAll(next) {
    if (JSON.stringify(next) === JSON.stringify(params)) return;
    // These values are part of a query's text, and queries only run in the sidecar.
    const fixed = boot.queryParams.filter((p) => JSON.stringify(next[p]) !== JSON.stringify(params[p]));
    if (fixed.length) {
      fail('filter', new Error(`${fixed.join(', ')} is part of a query and is fixed in this export`));
      for (const p of fixed) { next[p] = params[p]; blocked.add(p); }
    }
    params = next; memo = new Map(); schedule();
  }

  // requestRefresh asks the agent for new data. The page can't load any itself: the
  // agent runs the queries and its new page takes this one's place for everyone.
  // Going through the agent, not straight to the sidecar, is what wakes a session
  // whose pods are asleep, which a daily dashboard's nearly always are.
  const framed = window.parent !== window;
  const button = document.getElementById('oap-refresh'), status = document.getElementById('oap-refresh-status');
  const ACK_MS = 5_000, GIVE_UP_MS = 5 * 60_000;
  let waiting = null;
  function settle(text) {
    clearTimeout(waiting?.timer);
    waiting = null; button.disabled = false; status.textContent = text;
  }
  function requestRefresh() {
    // Only a person's click counts. A page that refreshes itself as it loads would
    // otherwise replace itself, load, and ask again without end.
    if (!framed || waiting || !navigator.userActivation?.isActive) return;
    const id = `refresh-${Date.now()}`;
    button.disabled = true; status.textContent = 'Asking for new data…';
    waiting = { id, timer: setTimeout(() => settle("This view can't ask for a refresh."), ACK_MS) };
    window.parent.postMessage({ type: 'intent', messageId: id, payload: { intent: 'refresh_dashboard', params: {} } }, '*');
  }
  window.addEventListener('message', (e) => {
    if (e.source !== window.parent || !waiting || e.data?.type !== 'ui-message-received' || e.data.messageId !== waiting.id) return;
    clearTimeout(waiting.timer);
    status.textContent = 'Refreshing. This page updates when the new data is ready.';
    waiting.timer = setTimeout(() => settle('No new data yet. The conversation may say why.'), GIVE_UP_MS);
  });
  button.hidden = !framed;
  button.addEventListener('click', requestRefresh);

  window.dash = {
    data, errors,
    colors: ['1', '2', '3', '4', '5', '6', '7', '8'].map((n) => `var(--dash-series-${n})`),
    calc: (id, def) => { calcs.set(id, { inputs: def.inputs || [], fn: def.fn }); },
    loader: (id, def) => { loaders.set(id, typeof def === 'function' ? { fn: def } : def); },
    draw(name, def) { if (def === undefined) drawOne(name); else { draws.set(name, def); if (started) schedule(); } },
    onData(fn) { listeners.push(fn); try { fn(); } catch (err) { fail('onData', err); } },
    params: () => ({ ...params }),
    setParams: (p) => setAll({ ...params, ...p }),
    resetParams: () => setAll(copy(boot.params)),
    setLink() {}, refresh: requestRefresh,
    async start() {
      started = true;
      render();
      await Promise.all(Object.entries(boot.sources).map(async ([id, src]) => {
        try { loaded.set(id, await load(id, src)); } catch (err) { fail(`loader ${id}`, err); loaded.set(id, result('error', [], { message: String(err?.message || err) })); }
      }));
      memo = new Map();
      render();
      let width = root.clientWidth;
      new ResizeObserver(() => { if (root.clientWidth !== width) { width = root.clientWidth; schedule(); } }).observe(root);
      new MutationObserver(schedule).observe(root, { subtree: true, attributes: true, attributeFilter: ['hidden'] });
      document.documentElement.dataset.ready = errors.length ? 'errors' : 'ok';
    },
  };
  window.claude = { use: async (name) => { throw new Error(`${name} isn't available in an exported dashboard`); } };

  // Tells OAP how tall the dashboard is, so its frame can fit it.
  new ResizeObserver(() => {
    window.parent.postMessage({ type: 'ui-size-change', payload: { height: Math.ceil(document.body.getBoundingClientRect().height) } }, '*');
  }).observe(document.body);
})();

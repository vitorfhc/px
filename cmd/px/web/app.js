'use strict';
// px ui: read-only. Everything here is GET; payloads are shown with textContent only.

const $ = (id) => document.getElementById(id);
const h = (tag, cls, ...kids) => {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  for (const k of kids) if (k != null) e.append(k);
  return e;
};
const api = async (path, params) => {
  const u = new URL('/api/' + path, location.origin);
  for (const [k, v] of Object.entries(params || {})) if (v !== '' && v != null) u.searchParams.set(k, v);
  const r = await fetch(u);
  const j = await r.json();
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j;
};

const S = {
  target: '', q: '', host: '', status: '', live: true,
  rows: new Map(), els: new Map(), cursor: 0, oldest: 0, more: false,
  sel: 0, tab: 'resp', unseen: 0, gen: 0, loading: false, watch: new Set(),
};
const list = $('list');

// ---------- formatting ----------
const size = (n) => n < 1024 ? n + ' B' : n < 1048576 ? (n / 1024).toFixed(1) + ' KB' : (n / 1048576).toFixed(1) + ' MB';
const dur = (r) => r.state !== 'done' ? r.state : r.dur_ms < 1000 ? r.dur_ms + ' ms' : (r.dur_ms / 1000).toFixed(1) + ' s';
const pad = (n, w = 2) => String(n).padStart(w, '0');
const clock = (ms) => { const d = new Date(ms); return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`; };
const sclass = (r) => r.state === 'error' || r.state === 'aborted' ? 's0e' : r.status ? 's' + String(r.status)[0] : '';
const ccls = (r) => r.status ? 'c' + String(r.status)[0] : 'text-[var(--dim)]';
const durMax = 2000;

// ---------- list ----------
function rowEl(r) {
  const li = h('li', 'row ' + sclass(r));
  li.dataset.id = r.id;
  li.setAttribute('role', 'option');
  li.append(
    h('div', 'flex items-baseline gap-2',
      h('span', 'm w-11 shrink-0 ' + (r.method === 'GET' ? 'text-[var(--dim)]' : 'text-[var(--accent)]'), r.method),
      h('span', 'st mono tabular-nums w-8 shrink-0 ' + ccls(r), r.status || '–'),
      h('span', 'truncate font-medium path', r.path),
      h('span', 'ml-auto pl-2 shrink-0 text-[var(--dim)] tabular-nums tm', clock(r.t))),
    h('div', 'flex gap-2 mt-0.5 text-[var(--dim)] text-xs',
      h('span', 'truncate', r.host + (r.label ? '  ·  ' + r.label : '')),
      h('span', 'ml-auto shrink-0 tabular-nums meta', metaText(r))),
    h('div', 'bar'));
  paintBar(li, r);
  return li;
}
const metaText = (r) => [r.kind !== 'http' ? r.kind : '', r.size ? size(r.size) : '', dur(r)].filter(Boolean).join('  ·  ');
function paintBar(li, r) {
  li.querySelector('.bar').style.width = r.state === 'done' ? Math.max(2, Math.min(100, r.dur_ms / durMax * 100)) + '%' : '100%';
}
function patchRow(r) {
  const li = S.els.get(r.id);
  S.rows.set(r.id, r);
  if (!li) return;
  li.className = li.className.replace(/\bs[0-5]e?\b/g, '').trim() + ' ' + sclass(r);
  const st = li.querySelector('.st');
  st.textContent = r.status || '–';
  st.className = 'st mono tabular-nums w-8 shrink-0 ' + ccls(r);
  li.querySelector('.meta').textContent = metaText(r);
  paintBar(li, r);
}

// Prepend rows (newest first in `rows`) without moving what the reader is looking at.
function prepend(rows, quiet) {
  rows = rows.filter((r) => !S.rows.has(r.id));
  if (!rows.length) return;
  const atTop = list.scrollTop < 4;
  const before = list.scrollHeight;
  const frag = document.createDocumentFragment();
  for (const r of rows) {
    S.rows.set(r.id, r);
    const li = rowEl(r);
    if (!quiet) li.classList.add('fresh', ...(atTop ? ['enter'] : []));
    if (r.id === S.sel) li.setAttribute('aria-selected', 'true');
    S.els.set(r.id, li);
    frag.append(li);
  }
  list.prepend(frag);
  if (!atTop) {
    list.scrollTop += list.scrollHeight - before; // keep the same rows under the cursor
    S.unseen += rows.length;
    showPill();
  }
  S.cursor = Math.max(S.cursor, rows[0].id);
  trim();
  updateCount();
}
const CAP = 1000;
// Drop the oldest rows below the viewport once the list is long; older ones stay one scroll away.
function trim() {
  const edge = list.getBoundingClientRect().bottom;
  let cut = false;
  while (S.rows.size > CAP && list.lastElementChild && list.lastElementChild.getBoundingClientRect().top > edge) {
    const id = +list.lastElementChild.dataset.id;
    list.lastElementChild.remove(); S.rows.delete(id); S.els.delete(id);
    cut = true;
  }
  if (cut) { S.oldest = +list.lastElementChild.dataset.id; S.more = true; }
}
// A late row (it was in flight when the cursor passed it) goes where its id belongs.
function insertSorted(r) {
  if (S.rows.has(r.id)) return;
  S.rows.set(r.id, r);
  const li = rowEl(r);
  li.classList.add('fresh');
  S.els.set(r.id, li);
  for (const x of list.children) if (+x.dataset.id < r.id) { x.before(li); return updateCount(); }
  list.append(li);
  updateCount();
}

function append(rows) {
  const frag = document.createDocumentFragment();
  for (const r of rows) {
    if (S.rows.has(r.id)) continue;
    S.rows.set(r.id, r);
    const li = rowEl(r);
    if (r.id === S.sel) li.setAttribute('aria-selected', 'true');
    S.els.set(r.id, li);
    frag.append(li);
    S.oldest = r.id;
  }
  list.append(frag);
  updateCount();
}
function showPill() {
  const p = $('pill');
  p.classList.toggle('hidden', !S.unseen);
  p.textContent = `↑ ${S.unseen} new request${S.unseen > 1 ? 's' : ''}`;
}
$('pill').onclick = () => toTop();
function toTop() {
  const reduce = matchMedia('(prefers-reduced-motion: reduce)').matches;
  list.scrollTo({ top: 0, behavior: reduce ? 'auto' : 'smooth' });
}
list.addEventListener('scroll', () => {
  if (list.scrollTop < 4 && S.unseen) { S.unseen = 0; showPill(); }
  if (S.more && list.scrollHeight - list.scrollTop - list.clientHeight < 400) loadOlder();
}, { passive: true });
const updateCount = () => { $('count').textContent = S.rows.size + ' loaded'; };

const params = () => ({ target: S.target, q: S.q, host: S.host, status: S.status });

async function reload() {
  const gen = ++S.gen;
  S.loading = true; S.watch.clear();
  S.rows.clear(); S.els.clear(); list.replaceChildren(); S.unseen = 0; showPill();
  $('empty').classList.add('hidden');
  try {
    const j = await api('requests', { ...params(), limit: 60 });
    if (gen !== S.gen) return;
    S.cursor = j.max_id; S.more = j.more;
    for (const id of j.pending) S.watch.add(id);
    prepend(j.rows, true);
    S.cursor = Math.max(S.cursor, j.max_id);
    S.oldest = j.rows.length ? j.rows[j.rows.length - 1].id : 0;
    $('empty').classList.toggle('hidden', j.rows.length > 0);
    $('empty').textContent = S.q || S.host || S.status
      ? 'Nothing matches these filters.'
      : 'No traffic yet. Send requests through px: eval "$(px env -t ' + S.target + ' --label me)" && curl https://example.com';
    setDot('ok');
  } catch (e) { fail(e); }
  if (gen === S.gen) S.loading = false;
}
let loadingOlder = false;
async function loadOlder() {
  if (loadingOlder || !S.oldest) return;
  loadingOlder = true;
  const gen = S.gen;
  try {
    const j = await api('requests', { ...params(), limit: 60, before_id: S.oldest });
    if (gen === S.gen) { S.more = j.more; append(j.rows); }
  } catch (e) { fail(e); }
  loadingOlder = false;
}

// ---------- live ----------
function setDot(state) {
  const d = $('dot');
  d.style.background = !S.live ? 'var(--dim)' : state === 'ok' ? 'var(--ok)' : 'var(--warn)';
  d.title = state === 'ok' ? '' : 'Reconnecting…';
}
function fail(e) { console.warn(e); setDot('bad'); }

async function poll() {
  if (S.live && !document.hidden && S.target && !S.loading) {
    const gen = S.gen;
    try {
      const j = await api('requests', { ...params(), after_id: S.cursor, limit: 200 });
      if (gen === S.gen) {
        S.cursor = Math.max(S.cursor, j.more ? (j.rows[0]?.id || S.cursor) : j.max_id);
        prepend(j.rows);
        for (const id of j.pending) S.watch.add(id);
        // Rows still in flight, shown or not: read them again until they finish.
        const open = new Set(S.watch);
        for (const r of S.rows.values()) if (r.state === 'pending') open.add(r.id);
        if (open.size) {
          const ids = [...open].sort((a, b) => b - a).slice(0, 200);
          const u = await api('requests', { ...params(), ids: ids.join(',') });
          if (gen === S.gen) {
            for (const r of u.rows) {
              const was = S.rows.get(r.id);
              if (!was) insertSorted(r);
              else {
                patchRow(r);
                if (r.id === S.sel && was.state !== r.state) openDetail(r.id, true);
              }
            }
            S.watch = new Set(u.pending);
          }
        }
        setDot('ok');
      }
    } catch (e) { fail(e); }
  }
  setTimeout(poll, 1000);
}

// ---------- detail ----------
const detail = $('detail');
async function select(id) {
  S.sel = id;
  for (const [i, el] of S.els) el.setAttribute('aria-selected', String(i === id));
  S.els.get(id)?.scrollIntoView({ block: 'nearest' });
  await openDetail(id, false);
}
let detailData = null;
async function openDetail(id, keepScroll) {
  try {
    const d = await api('requests/' + id, { target: S.target });
    if (id !== S.sel) return;
    detailData = d;
    renderDetail(keepScroll);
  } catch (e) { detail.replaceChildren(h('div', 'm-auto text-[var(--bad)] p-8', e.message)); }
}

function parseHeaders(raw) {
  return (raw || '').split('\n').filter(Boolean).map((l) => {
    const i = l.indexOf(': ');
    return i < 0 ? [l, ''] : [l.slice(0, i), l.slice(i + 2)];
  });
}
const hdr = (list, name) => (list.find(([k]) => k.toLowerCase() === name)?.[1]) || '';

function renderDetail(keepScroll) {
  const d = detailData, r = d.row;
  const pane = detail.querySelector('[data-pane]');
  const top = keepScroll && pane ? pane.scrollTop : 0;
  const reqH = parseHeaders(d.req.headers), respH = parseHeaders(d.resp.headers);
  const side = S.tab === 'req' ? { h: reqH, b: d.req.body, frames: null } : { h: respH, b: d.resp.body, frames: d.resp.frames };
  const tab = (key, label) => {
    const b = h('button', 'tab px-3 h-9 border-b-2 border-transparent text-[var(--dim)] font-medium', label);
    b.setAttribute('role', 'tab');
    b.setAttribute('aria-selected', String(S.tab === key));
    b.onclick = () => { S.tab = key; renderDetail(false); };
    return b;
  };
  const head = h('div', 'px-4 pt-3 pb-0 border-b border-[var(--line)] bg-[var(--panel)] shrink-0',
    h('div', 'flex items-baseline gap-2',
      h('span', 'm text-[var(--accent)]', r.method),
      h('span', 'mono tabular-nums font-semibold ' + ccls(r), r.status || r.state),
      h('span', 'text-[var(--dim)] text-xs', [d.proto, clock(r.t), dur(r), r.size ? size(r.size) : '', d.ttfb_ms ? 'first byte ' + d.ttfb_ms + ' ms' : ''].filter(Boolean).join('  ·  ')),
      h('span', 'ml-auto flex gap-1', copyBtn('Copy URL', () => d.url), copyBtn('Copy as cURL', () => curl(d, reqH)))),
    h('div', 'mono text-[12px] break-all mt-1.5 mb-2 select-text', d.url),
    h('div', 'flex', tab('req', 'Request'), tab('resp', 'Response')));
  head.lastChild.setAttribute('role', 'tablist');

  const body = h('div', 'flex-1 overflow-y-auto min-h-0 px-4 py-3');
  body.dataset.pane = '1';
  body.append(headersTable(side.h), bodyView(side));
  detail.replaceChildren(head, body);
  body.scrollTop = top;
}

function copyBtn(label, get) {
  const b = h('button', 'chip hover:text-[var(--fg)]', label);
  b.onclick = async () => {
    try { await navigator.clipboard.writeText(get()); b.textContent = 'Copied'; }
    catch { b.textContent = 'Copy blocked'; }
    setTimeout(() => (b.textContent = label), 1200);
  };
  return b;
}
const q1 = (s) => "'" + s.replace(/'/g, "'\\''") + "'";
function curl(d, reqH) {
  const parts = ['curl', '-X', d.row.method, q1(d.url)];
  for (const [k, v] of reqH) if (!/^(host|content-length)$/i.test(k)) parts.push('-H', q1(k + ': ' + v));
  if (d.req.body && d.req.body.text) parts.push('--data-raw', q1(d.req.body.text));
  return parts.join(' ');
}

function headersTable(hs) {
  const t = h('div', 'mono text-[12px] leading-5 mb-4 select-text');
  if (!hs.length) { t.append(h('div', 'text-[var(--dim)]', 'No headers recorded.')); return t; }
  for (const [k, v] of hs) {
    const val = h('span', 'break-all');
    val.append(...linkify(v));
    t.append(h('div', 'flex gap-2', h('span', 'tok-k shrink-0 w-[11rem] truncate', k), val));
  }
  return t;
}
// Highlights JWTs and URLs inside a header value.
function linkify(v) {
  const out = [];
  let last = 0;
  for (const m of v.matchAll(/eyJ[\w-]+\.[\w-]+\.[\w-]*|https?:\/\/[^\s;,"']+/g)) {
    out.push(v.slice(last, m.index), h('span', m[0].startsWith('eyJ') ? 'tok-l' : 'tok-s', m[0]));
    last = m.index + m[0].length;
  }
  out.push(v.slice(last));
  return out;
}

// ---------- body ----------
const MAX_HL = 200000;
let pretty = true, wrap = false;
function bodyView(side) {
  const wrapEl = h('div');
  if (side.frames) return framesView(side.frames);
  const b = side.b;
  if (!b || b.error) return h('div', 'text-[var(--dim)]', b?.error || 'No body.');
  if (b.binary) return h('div', 'text-[var(--dim)]', `Binary body, ${size(b.size || 0)}. Not shown. px body ID saves it.`);
  if (!b.text) return h('div', 'text-[var(--dim)]', 'Empty body.');
  const ct = hdr(side.h, 'content-type');
  const kind = detectKind(ct, b.text);
  let text = b.text;
  if (pretty && kind === 'json') text = prettyJSON(text);
  const pre = h('pre', 'body mono text-[12px] select-text' + (wrap ? ' wrap' : ''));
  pre.append(...(text.length > MAX_HL ? [text] : highlight(text, kind)));
  const bar = h('div', 'flex items-center gap-2 mb-2 text-[var(--dim)] text-xs',
    h('span', '', (kind === 'text' ? 'text' : kind) + ' · ' + size(b.size)),
    h('span', 'flex-1'),
    toggle('Pretty', pretty, kind === 'json', (v) => { pretty = v; }),
    toggle('Wrap', wrap, true, (v) => { wrap = v; }),
    copyBtn('Copy body', () => text));
  wrapEl.append(bar);
  if (b.truncated) wrapEl.append(h('div', 'mb-2 text-[var(--warn)] text-xs', 'Cut at 1 MB. px body ID prints the whole body.'));
  wrapEl.append(pre);
  return wrapEl;
}
// Re-indents the text as sent. Parsing and stringifying would round big integers,
// drop duplicate keys and reorder numeric keys, which hides what a tester looks for.
function prettyJSON(t) {
  try { JSON.parse(t); } catch { return t; }
  let o = '', ind = 0, str = false, esc = false;
  const nl = () => '\n' + '  '.repeat(ind);
  for (let i = 0; i < t.length; i++) {
    const c = t[i];
    if (str) { o += c; if (esc) esc = false; else if (c === '\\') esc = true; else if (c === '"') str = false; continue; }
    if (c === '"') { str = true; o += c; }
    else if (c === '{' || c === '[') {
      let j = i + 1;
      while (/\s/.test(t[j])) j++;
      if (t[j] === (c === '{' ? '}' : ']')) { o += c + t[j]; i = j; } else { ind++; o += c + nl(); }
    }
    else if (c === '}' || c === ']') { ind--; o += nl() + c; }
    else if (c === ',') o += c + nl();
    else if (c === ':') o += ': ';
    else if (!/\s/.test(c)) o += c;
  }
  return o;
}
function toggle(label, on, enabled, set) {
  const b = h('button', 'chip', label);
  b.setAttribute('aria-pressed', String(on));
  b.disabled = !enabled; b.style.opacity = enabled ? 1 : .4;
  b.onclick = () => { set(!on); renderDetail(true); };
  return b;
}
function framesView(frames) {
  if (!frames.length) return h('div', 'text-[var(--dim)]', 'No frames recorded.');
  const box = h('div', 'mono text-[12px] select-text');
  for (const f of frames) {
    box.append(h('div', 'flex gap-2 py-0.5 border-b border-[var(--line)]',
      h('span', f.dir === 'sent' ? 'c3 w-4' : 'c2 w-4', f.dir === 'sent' ? '→' : '←'),
      h('span', 'text-[var(--dim)] w-16 shrink-0 tabular-nums', '+' + (f.t_ms / 1000).toFixed(2) + 's'),
      h('span', 'break-all', f.text || `${f.op} · ${f.len} bytes`)));
  }
  return box;
}

function detectKind(ct, text) {
  ct = ct.toLowerCase();
  if (/json/.test(ct)) return 'json';
  if (/html|xml/.test(ct)) return 'html';
  if (/javascript|ecmascript/.test(ct)) return 'js';
  if (/css/.test(ct)) return 'css';
  if (/x-www-form-urlencoded/.test(ct)) return 'form';
  const t = text.trimStart();
  if (/^[\[{]/.test(t)) { try { JSON.parse(text); return 'json'; } catch { /* not json */ } }
  if (/^<(!doctype|html|\?xml|svg)/i.test(t)) return 'html';
  return 'text';
}

// One small regex tokenizer per language; groups name the token class.
const LANGS = {
  json: [[/"(?:[^"\\]|\\.)*"(?=\s*:)/y, 'k'], [/"(?:[^"\\]|\\.)*"/y, 's'], [/-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/y, 'n'], [/\b(?:true|false|null)\b/y, 'l'], [/[{}\[\],:]/y, 'p']],
  html: [[/<!--[\s\S]*?-->/y, 'c'], [/<\/?[a-zA-Z][\w:-]*/y, 't'], [/\s[\w:-]+(?==)/y, 'k'], [/"[^"]*"|'[^']*'/y, 's'], [/\/?>/y, 't']],
  js: [[/\/\/[^\n]*|\/\*[\s\S]*?\*\//y, 'c'], [/"(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*'|`(?:[^`\\]|\\.)*`/y, 's'], [/\b(?:const|let|var|function|return|if|else|for|while|new|class|import|export|from|async|await|try|catch|throw|typeof|this|switch|case|break|default)\b/y, 'k'], [/\b(?:true|false|null|undefined)\b/y, 'l'], [/\b\d+(?:\.\d+)?\b/y, 'n']],
  css: [[/\/\*[\s\S]*?\*\//y, 'c'], [/"[^"]*"|'[^']*'/y, 's'], [/[.#]?[\w-]+(?=[^{}]*\{)/y, 't'], [/[\w-]+(?=\s*:)/y, 'k'], [/-?\d+(?:\.\d+)?(?:px|em|rem|%|vh|vw|s|ms)?/y, 'n']],
  form: [[/[^&=]+(?==)/y, 'k'], [/=[^&]*/y, 's'], [/&/y, 'p']],
};
function highlight(text, kind) {
  const rules = LANGS[kind];
  if (!rules) return [text];
  const out = [];
  let plain = 0, i = 0;
  const flush = (to) => { if (to > plain) out.push(text.slice(plain, to)); };
  while (i < text.length) {
    let hit = null;
    for (const [re, cls] of rules) {
      re.lastIndex = i;
      const m = re.exec(text);
      if (m && m[0].length) { hit = [m[0], cls]; break; }
    }
    if (hit) { flush(i); out.push(h('span', 'tok-' + hit[1], hit[0])); i += hit[0].length; plain = i; }
    else i++;
  }
  flush(text.length);
  return out;
}

// ---------- controls ----------
function chips() {
  const box = $('status');
  for (const [label, val] of [['2xx', '2..'], ['3xx', '3..'], ['4xx', '4..'], ['5xx', '5..']]) {
    const b = h('button', 'chip', label);
    b.setAttribute('aria-pressed', 'false');
    b.onclick = () => {
      const on = S.status !== val;
      S.status = on ? val : '';
      for (const c of box.children) c.setAttribute('aria-pressed', String(c === b && on));
      reload();
    };
    box.append(b);
  }
}
let qTimer;
$('q').addEventListener('input', (e) => { clearTimeout(qTimer); qTimer = setTimeout(() => { S.q = e.target.value.trim(); reload(); }, 200); });
$('host').onchange = (e) => { S.host = e.target.value ? e.target.value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') : ''; reload(); };
$('target').onchange = (e) => switchTarget(e.target.value);
$('live').onclick = () => {
  S.live = !S.live;
  $('live').setAttribute('aria-pressed', String(S.live));
  setDot('ok');
};
list.addEventListener('click', (e) => {
  const li = e.target.closest('.row');
  if (li) select(+li.dataset.id);
});

function move(d) {
  const ids = [...list.children].map((li) => +li.dataset.id);
  if (!ids.length) return;
  const i = ids.indexOf(S.sel);
  select(ids[Math.min(ids.length - 1, Math.max(0, i < 0 ? 0 : i + d))]);
}
document.addEventListener('keydown', (e) => {
  const typing = /^(INPUT|SELECT|TEXTAREA)$/.test(document.activeElement.tagName);
  if (e.key === 'Escape') { document.activeElement.blur(); return; }
  if (typing || e.metaKey || e.ctrlKey || e.altKey) return;
  if (e.key === '/') { e.preventDefault(); $('q').focus(); }
  else if (e.key === 'j' || e.key === 'ArrowDown') { e.preventDefault(); move(1); }
  else if (e.key === 'k' || e.key === 'ArrowUp') { e.preventDefault(); move(-1); }
  else if (e.key === 'g') toTop();
  else if ((e.key === '1' || e.key === '2') && detailData) { S.tab = e.key === '1' ? 'req' : 'resp'; renderDetail(false); }
});

async function loadHosts() {
  try {
    const j = await api('hosts', { target: S.target });
    const sel = $('host');
    sel.replaceChildren(h('option', '', 'All hosts'));
    sel.firstChild.value = '';
    for (const x of j.hosts) { const o = h('option', '', `${x.host} (${x.n})`); o.value = x.host; sel.append(o); }
  } catch (e) { fail(e); }
}
async function switchTarget(name) {
  S.target = name; S.host = ''; S.sel = 0; detailData = null;
  detail.replaceChildren(h('div', 'm-auto text-[var(--dim)] p-8', 'Select a request to read it.'));
  localStorage.setItem('px.target', name);
  await Promise.all([loadHosts(), reload()]);
}

chips();
let polling = false;
async function init() {
  const msg = (t) => { $('empty').classList.remove('hidden'); $('empty').textContent = t; };
  try {
    const { targets } = await api('targets');
    if (!targets.length) { msg('No targets yet. Add one: px target add NAME'); return setTimeout(init, 3000); }
    $('target').replaceChildren();
    for (const t of targets) { const o = h('option', '', `${t.name} (${t.requests})`); o.value = t.name; $('target').append(o); }
    const saved = localStorage.getItem('px.target');
    const name = targets.some((t) => t.name === saved) ? saved : targets[0].name;
    $('target').value = name;
    await switchTarget(name);
    if (!polling) { polling = true; poll(); }
  } catch (e) { fail(e); msg(e.message + ' Retrying…'); setTimeout(init, 3000); }
}
init();

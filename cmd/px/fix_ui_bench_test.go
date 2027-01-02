//go:build e2e

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// uiBench loads web/app.js into node with a stub DOM and times its body and
// header views on hostile input at the page's limits: 200,000 characters for
// highlighting, 1 MB for a body. Each case must finish in a second; before
// they were rewritten, several took minutes. It also checks that ordinary
// input highlights as it did.
const uiBench = `
const fs = require('fs'), vm = require('vm');
class El {
  constructor(tag) { this.tagName = String(tag || 'div').toUpperCase(); this.children = []; this.className = ''; this.dataset = {}; this.style = {}; }
  get classList() { return { add() {}, remove() {}, toggle() {}, contains: () => false }; }
  append(...k) { for (const x of k) this.children.push(x); }
  prepend() {} replaceChildren() {} setAttribute() {} addEventListener() {}
  querySelector() { return new El(); }
  get lastElementChild() { return null; } get firstChild() { return null; }
  getBoundingClientRect() { return { top: 0, bottom: 0 }; }
  focus() {} blur() {} scrollIntoView() {} scrollTo() {}
}
const els = {};
const ctx = vm.createContext({
  document: { getElementById: (id) => (els[id] = els[id] || new El()), createElement: (t) => new El(t), createDocumentFragment: () => new El(), addEventListener() {}, activeElement: new El(), hidden: true },
  console, URL, location: { origin: 'http://127.0.0.1:1', href: 'http://127.0.0.1:1/' }, history: { replaceState() {} },
  AbortController, fetch: () => new Promise(() => {}), setTimeout: () => 0, clearTimeout() {}, matchMedia: () => ({ matches: false }),
  localStorage: { getItem() { return null; }, setItem() {} }, navigator: {},
});
vm.runInContext(fs.readFileSync(process.argv[2], 'utf8'), ctx);
const run = (code, args) => { Object.assign(ctx, args); return vm.runInContext(code, ctx, { timeout: 30000 }); };
const flat = (x) => typeof x === 'string' ? x : '[' + x.className.replace('tok-', '') + ':' + x.children.map(flat).join('') + ']';
let failed = false;
const fail = (msg) => { failed = true; console.log('FAIL ' + msg); };

const L = 200000, BODY = 1 << 20, BT = String.fromCharCode(96);
const fit = (s) => s.slice(0, L);
let x = 12345;
let b64 = '';
for (let i = 0; i < L; i++) { x = (x * 1103515245 + 12345) & 0x7fffffff; b64 += 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/'[x % 64]; }
const cases = [
  ['form', 'a body without =', 'v'.repeat(L)],
  ['form', 'JSON sent as a form', fit('{"k":"' + 'v'.repeat(L))],
  ['css', 'an inlined base64 font', fit('.a{color:red}\n@font-face{font-family:x;src:url(data:font/woff2;base64,' + b64)],
  ['css', 'one long word', 'a'.repeat(L)],
  ['css', 'hyphenated words', 'a-'.repeat(L / 2)],
  ['css', 'words, then a brace', fit('a '.repeat(L / 2 - 1) + '}')],
  ['js', 'unclosed comments', fit('/* '.repeat(L / 3 + 1))],
  ['js', 'unclosed template strings', (BT + '\\').repeat(L / 2)],
  ['js', 'unclosed escaped quotes', fit('"' + '\\"'.repeat(L / 2))],
  ['html', 'unclosed comments', '<!--'.repeat(L / 4)],
  ['html', 'one long tag', fit('<a ' + 'b'.repeat(L))],
  ['json', 'unclosed escaped quotes', fit('"' + '\\"'.repeat(L / 2))],
];
for (const [kind, name, text] of cases) {
  const t0 = Date.now();
  try { run('highlight(__t, __k)', { __t: text, __k: kind }); } catch (e) { fail(kind + ' ' + name + ': ' + e); continue; }
  const ms = Date.now() - t0;
  console.log(kind + ' ' + name + ': ' + ms + ' ms');
  if (ms > 1000) fail(kind + ' ' + name + ' took ' + ms + ' ms');
}
for (const [name, text] of [['[[[…]]] at 1 MB', '['.repeat(BODY / 2) + ']'.repeat(BODY / 2)], ['[[[…]]] at 10 KB', '['.repeat(5000) + ']'.repeat(5000)]]) {
  const t0 = Date.now();
  let out;
  try {
    out = run('prettyJSON(__t)', { __t: text });
    run('bodyView({ h: [["Content-Type", "application/json"]], b: { text: __t, size: __t.length }, frames: null })', { __t: text });
  } catch (e) { fail('prettyJSON ' + name + ': ' + e); continue; }
  const ms = Date.now() - t0;
  console.log('prettyJSON ' + name + ': ' + ms + ' ms, ' + out.length + ' chars');
  if (ms > 1000 || out.length > 4 * text.length + 65536) fail('prettyJSON ' + name + ': ' + ms + ' ms, ' + out.length + ' chars');
}
{
  const t0 = Date.now();
  run('linkify(__t)', { __t: 'eyJ'.repeat(BODY / 3) });
  const ms = Date.now() - t0;
  console.log('linkify eyJeyJ… at 1 MB: ' + ms + ' ms');
  if (ms > 1000) fail('linkify took ' + ms + ' ms');
}

// Ordinary input highlights as before.
const want = [
  ['json', '{"a" : 1,"b":[true,null],"c":"x\\"y"}', '[p:{][k:"a"] [p::] [n:1][p:,][k:"b"][p::][p:[][l:true][p:,][l:null][p:]][p:,][k:"c"][p::][s:"x\\"y"][p:}]'],
  ['css', 'a:hover, .b > #c { margin-top: -10px; font: 1.5em "x" }', '[t:a]:[t:hover], [t:.b] > [t:#c] { [k:margin-top]: [n:-10px]; [k:font]: [n:1.5em] [s:"x"] }'],
  ['css', '@media (max-width: 600px) { .x { width: 50% } } /* c */', '@[t:media] ([t:max-width]: [t:600px]) { [t:.x] { [k:width]: [n:50%] } } [c:/* c */]'],
  ['form', 'a=1&b&=x&c==2', '[k:a][s:=1][p:&]b[p:&][s:=x][p:&][k:c][s:==2]'],
  ['html', '<!-- c --><a href="/x" id=\'y\'>t "q"</a>', '[c:<!-- c -->][t:<a][k: href]=[s:"/x"][k: id]=[s:\'y\'][t:>]t [s:"q"][t:</a][t:>]'],
  ['js', 'const a = "x\\"y"; // c\nif (b) return 1.5;', '[k:const] a = [s:"x\\"y"]; [c:// c]\n[k:if] (b) [k:return] [n:1.5];'],
];
for (const [kind, text, exp] of want) {
  const got = run('highlight(__t, __k)', { __t: text, __k: kind }).map(flat).join('');
  if (got !== exp) fail(kind + ' ' + JSON.stringify(text) + ':\n  got  ' + got + '\n  want ' + exp);
}
const pj = run('prettyJSON(__t)', { __t: '{"a":[1,{}],"b":{"c":"x,y"}}' });
if (pj !== '{\n  "a": [\n    1,\n    {}\n  ],\n  "b": {\n    "c": "x,y"\n  }\n}') fail('prettyJSON: ' + JSON.stringify(pj));
const lk = run('linkify(__t)', { __t: 'Bearer eyJa.b.c; see https://x.test/p, ok' }).map(flat).join('');
if (lk !== 'Bearer [l:eyJa.b.c]; see [s:https://x.test/p], ok') fail('linkify: ' + lk);
process.exit(failed ? 1 : 0);
`

func TestUIBodiesStayFast(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	js := filepath.Join(t.TempDir(), "bench.js")
	os.WriteFile(js, []byte(uiBench), 0600)
	app, _ := filepath.Abs("web/app.js")
	out, err := exec.Command(node, js, app).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

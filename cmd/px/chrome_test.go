//go:build chrome

package main

// Gate 4: the extension in a real Chrome. It runs only the repo's own copy of
// Chrome for Testing, launched here with a new temporary profile and
// --remote-debugging-port=0, and stops only the browser it launched.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

const chromePage = `<!doctype html><meta charset="utf-8"><title>px gate 4</title>
<style>body{font:16px system-ui;margin:20px} #log{font:12px ui-monospace,monospace;color:#555;white-space:pre}</style>
<h3>An SSE reply through px</h3><p id="text"></p><div id="log"></div>
<script>
window.arrivals = []; window.done = false;
const t0 = Date.now(), es = new EventSource("/chat");
es.onmessage = (e) => {
  const tok = JSON.parse(e.data).choices[0].delta.content;
  arrivals.push({t: Date.now(), tok});
  document.getElementById("text").textContent += tok;
  document.getElementById("log").textContent += "+" + (Date.now() - t0) + " ms  " + JSON.stringify(tok) + "\n";
};
es.addEventListener("done", () => { es.close(); window.done = true; });
</script>`

// startChrome starts Chrome with a new profile and a copy of the extension that
// uses p's control port, not the one of the px this machine runs. It returns
// the browser and the extension's id, and ends the browser with the test.
func startChrome(t *testing.T, p *pxi) (context.Context, string) {
	exe, _ := filepath.Abs("../../.chrome/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing")
	if _, err := os.Stat(exe); err != nil {
		t.Skip("no Chrome for Testing in .chrome/")
	}
	ext, err := filepath.EvalSymlinks(t.TempDir())
	if err == nil {
		err = os.CopyFS(ext, os.DirFS("../../extension"))
	}
	js, _ := os.ReadFile(filepath.Join(ext, "background.js"))
	if err == nil {
		err = os.WriteFile(filepath.Join(ext, "background.js"), bytes.Replace(js, []byte("controlPort = 8089"), []byte("controlPort = "+strconv.Itoa(p.ext)), 1), 0644)
	}
	if err != nil {
		t.Fatal(err)
	}
	var spki string
	for _, l := range strings.Split(p.pxOK("ca"), "\n") {
		if v, ok := strings.CutPrefix(l, "spki: "); ok {
			spki = v
		}
	}

	profile, err := os.MkdirTemp("", "px-chrome-profile")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(profile) })
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(exe),
		chromedp.UserDataDir(profile),
		remote.WebSocket,
		chromedp.Flag("remote-debugging-port", "0"),
		chromedp.Flag("disable-extensions", false),
		chromedp.Flag("load-extension", ext),
		chromedp.Flag("ignore-certificate-errors-spki-list", spki),
		chromedp.WindowSize(800, 600),
	)
	actx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	t.Cleanup(cancelAlloc)
	bctx, cancelBrowser := chromedp.NewContext(actx)
	t.Cleanup(cancelBrowser)
	if err := chromedp.Do(bctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { chromedp.Cancel(bctx) }) // closes the browser this test started

	// Chrome names an unpacked extension by the SHA-256 of its path, in a-p.
	sum := sha256.Sum256([]byte(ext))
	extID := strings.Map(func(r rune) rune {
		if r <= '9' {
			return 'a' + r - '0'
		}
		return 'k' + r - 'a'
	}, hex.EncodeToString(sum[:16]))
	var workers []string
	for i := 0; i < 100; i++ {
		ts, _ := chromedp.Targets(bctx)
		workers = workers[:0]
		for _, tg := range ts {
			if tg.Type == "service_worker" {
				workers = append(workers, tg.URL)
			}
		}
		if slices.Contains(workers, "chrome-extension://"+extID+"/background.js") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !slices.Contains(workers, "chrome-extension://"+extID+"/background.js") {
		t.Fatalf("the extension %s didn't load; service workers: %v", extID, workers)
	}

	return bctx, extID
}

func TestChrome(t *testing.T) {
	shots := os.Getenv("PX_SHOTS") // a folder for the screenshots, if set
	shot := func(ctx context.Context, name string) {
		if shots == "" {
			return
		}
		b, err := chromedp.Run(ctx, chromedp.CaptureScreenshot())
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(shots, name), b, 0644)
	}

	p := startPx(t)
	tokens := []string{"px ", "streams ", "this ", "reply ", "one ", "token ", "at ", "a ", "time ", "through ", "Chrome", "."}
	var mu sync.Mutex
	written := make([]time.Time, len(tokens))
	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, chromePage)
	})
	mux.HandleFunc("/direct", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><title>direct</title><p>Loaded without px.`)
	})
	mux.HandleFunc("/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		for i, tok := range tokens {
			time.Sleep(300 * time.Millisecond)
			mu.Lock()
			written[i] = time.Now()
			mu.Unlock()
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", tok)
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, "event: done\ndata: {}\n\n")
	})
	site := lanServer(t, mux)
	// Plain HTTP for loads that skip px: Chrome trusts the site's cert only through px.
	ln, err := net.Listen("tcp", lanIP(t)+":0")
	if err != nil {
		t.Fatal(err)
	}
	plain := httptest.NewUnstartedServer(mux)
	plain.Listener.Close()
	plain.Listener = ln
	plain.Start()
	defer plain.Close()

	bctx, extID := startChrome(t, p)

	// The popup, opened as a tab.
	pop, cancelPop := chromedp.NewContext(bctx)
	defer cancelPop()
	wait := func(ctx context.Context, js string) {
		t.Helper()
		if _, err := chromedp.Run(ctx, chromedp.Poll[bool](js, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
			status, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`document.getElementById("status")?.textContent ?? ""`))
			t.Fatalf("waiting for %s: %v (status %q)", js, err, status)
		}
	}
	status := func() string {
		t.Helper()
		s, err := chromedp.Run(pop, chromedp.Text("#status"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	port := strconv.Itoa(p.port)
	retype := func(sel, v string) chromedp.Action[chromedp.Void] {
		return chromedp.Steps(chromedp.Evaluate[chromedp.Void](`document.querySelector("`+sel+`").select()`), chromedp.SendKeys(sel, v))
	}
	// A new profile starts on, without fallback, with no target and a random adjective_noun label.
	if err := chromedp.Do(pop, chromedp.EmulateViewport(300, 400), chromedp.Navigate("chrome-extension://"+extID+"/popup.html")); err != nil {
		t.Fatal(err)
	}
	wait(pop, `document.getElementById("label").value !== ""`)
	type form struct {
		Target, Label string
		On, Fallback  bool
	}
	f, err := chromedp.Run(pop, chromedp.Evaluate[form](`({Target: $("target").value, Label: $("label").value, On: $("on").checked, Fallback: $("fallback").checked})`))
	if err != nil || f.Target != "" || !regexp.MustCompile(`^[a-z]+_[a-z]+$`).MatchString(f.Label) || !f.On || f.Fallback {
		t.Fatalf("a new profile's popup: %+v, %v", f, err)
	}
	t.Logf("a new profile's label: %s", f.Label)
	// The port has no field: px names this px's test port on the control port.
	wait(pop, `port === `+port+` && document.getElementById("status").textContent !== ""`)
	if s := status(); s != "type a target: px ps lists them" {
		t.Fatalf("popup with no target: %q", s)
	}
	proxied := `chrome.proxy.settings.get({}).then(d => d.value.mode === "fixed_servers" && d.value.rules.singleProxy.port === ` + port + `)`
	badge := func(want string) { t.Helper(); wait(pop, `chrome.action.getBadgeText({}).then(b => b === "`+want+`")`) }
	wait(pop, proxied)
	badge("SET")
	shot(pop, "popup-no-target.png")
	// With no target, pages fail and px records nothing: nothing goes around px.
	page, cancelPage := chromedp.NewContext(bctx)
	defer cancelPage()
	chromedp.Do(page, chromedp.Navigate(plain.URL+"/direct?n=0"))
	if title, _ := chromedp.Run(page, chromedp.Title()); title == "direct" {
		t.Fatal("a page loaded with no target set")
	}
	if ls, _, _ := p.px("ls"); ls != "" {
		t.Fatalf("px recorded traffic with no target:\n%s", ls)
	}
	t.Logf("popup, no target: badge SET, and the page didn't load")
	if err := chromedp.Do(pop, retype("#label", "gate4"), retype("#target", "nope")); err != nil {
		t.Fatal(err)
	}
	wait(pop, `document.getElementById("status").textContent.includes("nope")`)
	if s := status(); s != "px has no target nope: px target add nope" {
		t.Fatalf("popup with an unknown target: %q", s)
	}
	if err := chromedp.Do(pop, retype("#target", "t")); err != nil {
		t.Fatal(err)
	}
	want := "px target t on 127.0.0.1:" + port
	wait(pop, `document.getElementById("status").textContent === "`+want+`"`)
	t.Logf("popup, px running: %s", want)
	shot(pop, "popup-running.png")
	wait(pop, proxied)
	badge("ON")
	shot(pop, "popup-on.png")

	// Without fallback, a page fails while px is stopped: nothing goes around px.
	p.stop()
	chromedp.Do(pop, chromedp.Reload())
	wait(pop, `document.getElementById("status").textContent !== ""`)
	want = "nothing answers on 127.0.0.1:" + port + ": run px start"
	if s := status(); s != want {
		t.Fatalf("popup with px stopped: %q, want %q", s, want)
	}
	t.Logf("popup, px stopped: %s", want)
	shot(pop, "popup-stopped.png")
	if err := chromedp.Do(page, chromedp.Navigate(plain.URL+"/direct")); err == nil || !strings.Contains(err.Error(), "ERR_PROXY_CONNECTION_FAILED") {
		t.Fatalf("a page with px stopped and no fallback: %v, want ERR_PROXY_CONNECTION_FAILED", err)
	}
	wait(pop, proxied)
	badge("ON")

	// Fallback on: with px stopped, the profile browses directly.
	if err := chromedp.Do(pop, chromedp.Click("#fallback")); err != nil {
		t.Fatal(err)
	}
	notProxied := `chrome.proxy.settings.get({}).then(d => d.value.mode !== "fixed_servers")`
	wait(pop, notProxied)
	badge("DOWN")
	shot(pop, "popup-fallback.png")
	if err := chromedp.Do(page, chromedp.Navigate(plain.URL+"/direct?n=1")); err != nil {
		t.Fatalf("a page with px stopped and fallback on: %v", err)
	}
	t.Logf("fallback on, px stopped: the page loads directly and the badge shows DOWN")

	// px is back: the next page load finds it and goes back through px.
	p.serve()
	chromedp.Do(page, chromedp.Navigate(plain.URL+"/direct?n=2"))
	wait(pop, proxied)
	badge("ON")
	t.Logf("fallback on, px back: the next page load set the proxy again")

	// px stops while on: the failed page load reloads directly.
	p.stop()
	chromedp.Do(page, chromedp.Navigate(plain.URL+"/direct?n=3")) // fails, then the extension reloads it
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		// The reload can land mid-evaluation, so errors here are retried.
		if ok, _ := chromedp.Run(page, chromedp.Evaluate[bool](`location.href === "`+plain.URL+`/direct?n=3" && document.title === "direct"`)); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the page that failed with px stopped wasn't reloaded directly")
		}
	}
	wait(pop, notProxied)
	badge("DOWN")
	t.Logf("fallback on, px stopped mid-session: the failed page reloaded directly")

	// Fallback off again, px back.
	p.serve()
	if err := chromedp.Do(pop, chromedp.Click("#fallback")); err != nil {
		t.Fatal(err)
	}
	wait(pop, proxied)
	badge("ON")

	// A page that streams an SSE reply, through px.
	if err := chromedp.Do(page, chromedp.Navigate(site.URL+"/")); err != nil {
		t.Fatal(err)
	}
	wait(page, `window.arrivals.length >= 6`)
	id := strings.TrimSpace(p.pxOK("ls", "--sse", "--ids", "--limit", "1"))
	pending := p.pxOK("ls", "--pending", "--ids")
	partial := p.pxOK("show", id, "--sse-text", "--sse-path", "choices.delta.content")
	shot(page, "page-streaming.png")
	full := strings.Join(tokens, "")
	if !strings.Contains(pending, id) || !strings.HasPrefix(full, strings.TrimSpace(partial)) || len(strings.TrimSpace(partial)) >= len(full) {
		t.Errorf("mid-stream: pending %q, text so far %q", pending, partial)
	}
	t.Logf("mid-stream, request %s is pending; px show --sse-text so far: %q", id, strings.TrimSpace(partial))
	wait(page, `window.done`)
	shot(page, "page-done.png")

	type arrival struct {
		T   int64  `json:"t"`
		Tok string `json:"tok"`
	}
	got, err := chromedp.Run(page, chromedp.Evaluate[[]arrival](`window.arrivals`))
	if err != nil || len(got) != len(tokens) {
		t.Fatalf("arrivals %v, %v", got, err)
	}
	log := "token  written       shown in the page\n"
	mu.Lock()
	for i, a := range got {
		lag := time.UnixMilli(a.T).Sub(written[i])
		log += fmt.Sprintf("%2d %-10q %s  +%d ms\n", i+1, a.Tok, written[i].Format("15:04:05.000"), lag.Milliseconds())
		if a.Tok != tokens[i] || lag > 100*time.Millisecond {
			t.Errorf("token %d: %q after %s", i+1, a.Tok, lag)
		}
	}
	mu.Unlock()
	t.Logf("timing log (written by the server, shown by Chrome):\n%s", log)

	p.waitDone(id)
	ls := p.pxOK("ls")
	t.Logf("px ls:\n%s", ls)
	for _, r := range p.rows() {
		if strings.HasPrefix(fmt.Sprint(r["url"]), site.URL) && r["label"] != "gate4" {
			t.Errorf("a request without the label: %v", r)
		}
	}
	if strings.Count(p.pxOK("ls", "--label", "gate4", "--ids"), "\n") < 2 {
		t.Errorf("the page and its stream aren't both labeled gate4:\n%s", ls)
	}
	text := p.pxOK("show", id, "--sse-text", "--sse-path", "choices.delta.content")
	if strings.TrimSpace(text) != full {
		t.Errorf("--sse-text: %q, want %q", text, full)
	}
	t.Logf("px show %s --sse-text --sse-path choices.delta.content:\n%s", id, text)
}

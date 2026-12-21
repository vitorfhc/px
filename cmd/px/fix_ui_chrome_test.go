//go:build chrome

package main

// px ui in Chrome for Testing: the token stays with the page's own origin,
// and hostile bodies don't freeze the tab. Like TestChrome, it runs only the
// repo's own copy of Chrome for Testing, with a new temporary profile.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

func TestChromeUIToken(t *testing.T) {
	exe, _ := filepath.Abs("../../.chrome/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing")
	if _, err := os.Stat(exe); err != nil {
		t.Skip("no Chrome for Testing in .chrome/")
	}
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/form": // a form type with no = scanned the rest of the body at each character
			w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			io.WriteString(w, strings.Repeat("v", 150000))
		case "/deep": // indenting it took 20,000² characters
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, strings.Repeat("[", 20000)+strings.Repeat("]", 20000))
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ok":true}`)
		}
	}), false)
	p := startPx(t, "--no-mirror")
	c := p.client("me", false)
	for _, path := range []string{"/account", "/form", "/deep"} {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Cookie", "session=SECRET-SESSION")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	p.lastID()
	// Another server on 127.0.0.1, as an app under test or a dev server would be.
	var mu sync.Mutex
	var seen []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Values("Cookie")...)
		mu.Unlock()
		io.WriteString(w, "<title>other</title>")
	}))
	defer other.Close()
	port := freePort(t)
	link := strings.TrimPrefix(strings.TrimSpace(p.pxOK("ui", "--port", fmt.Sprint(port))), "px ui on ")
	t.Cleanup(func() { p.px("ui", "stop") })
	token := link[strings.Index(link, "token=")+6:]
	base := fmt.Sprintf("http://127.0.0.1:%d/", port)

	profile, err := os.MkdirTemp("", "px-chrome-profile")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(profile)
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(exe),
		chromedp.UserDataDir(profile),
		remote.WebSocket,
		chromedp.Flag("remote-debugging-port", "0"),
		chromedp.WindowSize(1200, 800),
	)
	actx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancelAlloc()
	page, cancel := chromedp.NewContext(actx)
	defer cancel()
	defer chromedp.Cancel(page) // closes the browser this test started
	wait := func(js string) {
		t.Helper()
		// A load can land mid-evaluation, so errors are retried.
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			ok, err := chromedp.Run(page, chromedp.Evaluate[bool](js))
			if ok {
				return
			}
			if time.Now().After(deadline) {
				msg, _ := chromedp.Run(page, chromedp.Evaluate[string](`document.body ? document.body.innerText.slice(0, 300) : ""`))
				t.Fatalf("waiting for %s: %v (page: %q)", js, err, msg)
			}
		}
	}
	eval := func(js string) string {
		t.Helper()
		v, err := chromedp.Run(page, chromedp.Evaluate[string](js, chromedp.EvalAwaitPromise))
		if err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return v
	}
	rows := `document.querySelectorAll("#list .row").length === 3`

	if err := chromedp.Do(page, chromedp.Navigate(link)); err != nil {
		t.Fatal(err)
	}
	wait(rows)
	if got := eval(`location.href + " " + localStorage.getItem("px.token")`); got != base+" "+token {
		t.Errorf("after the link: %q, want the token out of the address and in localStorage", got)
	}
	// Another port on 127.0.0.1 gets no token.
	if err := chromedp.Do(page, chromedp.Navigate(other.URL+"/")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if strings.Contains(strings.Join(seen, "; "), token) {
		t.Errorf("another server on 127.0.0.1 received the px ui token: %q", seen)
	}
	mu.Unlock()
	// Back without the token in the address: the page still has it.
	if err := chromedp.Do(page, chromedp.Navigate(base)); err != nil {
		t.Fatal(err)
	}
	wait(rows)

	// Hostile bodies show, and quickly.
	open := func(path string) string {
		t.Helper()
		return eval(`(async () => {
  const li = [...document.querySelectorAll("#list .row")].find((x) => x.querySelector(".path").textContent === "` + path + `");
  document.querySelector("#detail").replaceChildren();
  const t0 = performance.now();
  li.click();
  while (!document.querySelector("#detail pre")) {
    if (performance.now() - t0 > 30000) return "no body after 30 s: " + document.querySelector("#detail").innerText.slice(0, 200);
    await new Promise((r) => setTimeout(r, 20));
  }
  return Math.round(performance.now() - t0) + " ms, " + document.querySelector("#detail pre").textContent.length + " chars";
})()`)
	}
	for _, c := range []struct{ path, chars string }{{"/form", "150000 chars"}, {"/deep", "40000 chars"}} {
		got := open(c.path)
		var ms int
		fmt.Sscanf(got, "%d ms", &ms)
		if !strings.HasSuffix(got, " ms, "+c.chars) || ms > 3000 {
			t.Errorf("%s: %s, want %s within 3 s", c.path, got, c.chars)
		}
		t.Logf("%s: %s", c.path, got)
	}

	// Without a token the page says how to get one, not a JSON parse error.
	eval(`localStorage.removeItem("px.token"), ""`)
	if err := chromedp.Do(page, chromedp.Reload()); err != nil {
		t.Fatal(err)
	}
	wait(`document.getElementById("empty").textContent.includes("open the link that px ui prints")`)
}

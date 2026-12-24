//go:build chrome

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/serviceworker"
	"github.com/chromedp/chromedp"
)

// px ext against the extension in a real Chrome: changes reach the next
// request, commands at once don't mix, and the extension finds px again after
// px moves to another port and after Chrome stops its worker.
func TestChromeExt(t *testing.T) {
	p := startPx(t)
	p.pxOK("target", "add", "u")
	hold := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<!doctype html><title>loaded</title>")
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-hold
	})
	ln, err := net.Listen("tcp", lanIP(t)+":0")
	if err != nil {
		t.Fatal(err)
	}
	site := httptest.NewUnstartedServer(mux)
	site.Listener.Close()
	site.Listener = ln
	site.Start()
	defer site.Close()
	defer close(hold)

	bctx, extID := startChrome(t, p)
	pop, cancelPop := chromedp.NewContext(bctx)
	defer cancelPop()
	page, cancelPage := chromedp.NewContext(bctx)
	defer cancelPage()
	wait := func(ctx context.Context, js string) {
		t.Helper()
		if _, err := chromedp.Run(ctx, chromedp.Poll[bool](js, chromedp.WithPollingTimeout(10*time.Second))); err != nil {
			t.Fatalf("waiting for %s: %v", js, err)
		}
	}
	// list polls px ext until it shows want, for a profile that is reconnecting.
	list := func(want string, within time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		for {
			out, errs, _ := p.px("ext")
			if strings.Contains(out, want) {
				return time.Since(start)
			}
			if time.Since(start) > within {
				t.Fatalf("px ext never showed %q within %s:\n%s%s", want, within, out, errs)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// load opens a page and returns the target:label it was recorded under.
	n := 0
	load := func() string {
		t.Helper()
		n++
		path := fmt.Sprintf("/p%d", n)
		if err := chromedp.Do(page, chromedp.Navigate(site.URL+path)); err != nil {
			t.Fatalf("page %s: %v", path, err)
		}
		time.Sleep(250 * time.Millisecond) // the writer commits every 100 ms
		for _, target := range []string{"t", "u"} {
			if l := strings.Fields(p.pxOK("ls", "-t", target, "--path", path+"$")); len(l) > 2 {
				return target + ":" + l[2]
			}
		}
		return "not recorded"
	}

	list("  -  ", 5*time.Second)
	id := strings.Fields(strings.Split(p.pxOK("ext"), "\n")[1])[0]
	if err := chromedp.Do(pop, chromedp.Navigate("chrome-extension://"+extID+"/popup.html")); err != nil {
		t.Fatal(err)
	}
	if out := p.pxOK("ext", "set", "--target", "t", "--label", "alice"); !strings.HasSuffix(out, "\n"+id+"  t  alice  on  off  ON\n") {
		t.Fatalf("px ext set:\n%s", out)
	}
	wait(pop, `$("target").value === "t" && $("label").value === "alice"`)
	if got := load(); got != "t:alice" {
		t.Errorf("after the first set: %s", got)
	}

	// An open stream keeps its label; the next page has the new one.
	chromedp.Do(page, chromedp.Evaluate[chromedp.Void](`void (window.s = new EventSource("/stream"))`))
	stream, cancelStream := chromedp.NewContext(bctx)
	defer cancelStream()
	chromedp.Do(stream, chromedp.Navigate(site.URL+"/keeps"))
	chromedp.Do(stream, chromedp.Evaluate[chromedp.Void](`void (window.s = new EventSource("/stream"))`))
	time.Sleep(300 * time.Millisecond)
	if _, errs, code := p.px("ext", "set", "--target", "u", "--label", "bob"); code != 0 || !strings.Contains(errs, "2 still open as t:alice") {
		t.Errorf("a set with two streams open: exit %d, %q", code, errs)
	}
	if got := load(); got != "u:bob" {
		t.Errorf("after a new target and label: %s", got)
	}

	// Agents at once: each is told its own label.
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			label := fmt.Sprintf("agent%d", i)
			if out, errs, code := p.px("ext", "set", id, "--label", label); code != 0 || !strings.Contains(out, "  "+label+"  ") {
				t.Errorf("set %s at once with others: exit %d\n%s%s", label, code, out, errs)
			}
		})
	}
	wg.Wait()

	// Off browses directly, and on comes back.
	if out := p.pxOK("ext", "set", "--proxy", "off", "--label", "carol"); !strings.HasSuffix(out, "  u  carol  off  off  -\n") {
		t.Errorf("--proxy off:\n%s", out)
	}
	wait(pop, `!$("on").checked`)
	if got := load(); got != "not recorded" {
		t.Errorf("a page with the proxy off: %s", got)
	}
	p.pxOK("ext", "set", "--proxy", "on")
	if got := load(); got != "u:carol" {
		t.Errorf("a page with the proxy on again: %s", got)
	}

	// What a person changes in the popup shows in px ext, typed text intact.
	if err := chromedp.Do(pop, chromedp.Evaluate[chromedp.Void](`$("label").select()`), chromedp.SendKeys("#label", "typed_by_hand")); err != nil {
		t.Fatal(err)
	}
	list("  typed_by_hand  ", 3*time.Second)
	time.Sleep(1200 * time.Millisecond)
	wait(pop, `$("label").value === "typed_by_hand"`)

	// px moves to another port: the extension follows without being told.
	p.stop()
	time.Sleep(1500 * time.Millisecond)
	p.port = freePort(t)
	p.serve()
	t.Logf("px back on another port: the extension is back after %s", list(id, 5*time.Second))
	wait(pop, `chrome.proxy.settings.get({}).then(d => d.value.rules.singleProxy.port === `+strconv.Itoa(p.port)+`)`)
	wait(pop, `$("status").textContent === "px target u on 127.0.0.1:`+strconv.Itoa(p.port)+`"`)
	if got := load(); got != "u:typed_by_hand" {
		t.Errorf("a page after px moved: %s", got)
	}

	// Chrome stops idle workers: the next page load starts this one again, and
	// without one its alarm does within 30 s.
	stopWorker := func() {
		t.Helper()
		if _, err := chromedp.Call(pop, serviceworker.Enable, cdp.Empty{}); err != nil {
			t.Fatal(err)
		}
		if _, err := chromedp.Call(pop, serviceworker.StopAllWorkers, cdp.Empty{}); err != nil {
			t.Fatal(err)
		}
		for i := 0; strings.Contains(p.pxOK("ext"), id); i++ {
			if i > 100 {
				t.Fatal("the extension's worker never stopped")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	stopWorker()
	if got := load(); got != "u:typed_by_hand" {
		t.Errorf("a page with the worker stopped: %s", got)
	}
	t.Logf("worker stopped, then a page load: back after %s more", list(id+"  u  typed_by_hand  on", 3*time.Second))
	stopWorker()
	t.Logf("worker stopped, no page load: back after %s", list(id+"  u  typed_by_hand  on", 32*time.Second))
}

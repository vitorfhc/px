//go:build e2e

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStreamingSSE(t *testing.T) {
	p := startPx(t)
	written := make(chan time.Time, 100)
	release := make(chan struct{})
	var full bytes.Buffer
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		for i := 0; i < 20; i++ {
			ev := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"tok%d \"}}],\"meta\":{\"thinking\":\"x\"}}\n\n", i)
			io.WriteString(w, ev)
			w.(http.Flusher).Flush()
			written <- time.Now()
			if r.URL.Query().Get("hold") == "1" && i == 9 {
				<-release
			}
			time.Sleep(200 * time.Millisecond)
		}
	}), true)
	for i := 0; i < 20; i++ {
		full.WriteString(fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"tok%d \"}}],\"meta\":{\"thinking\":\"x\"}}\n\n", i))
	}

	check := func(name string, lines <-chan time.Time) {
		for i := 0; i < 20; i++ {
			got := <-lines
			w := <-written
			if d := got.Sub(w); d > 100*time.Millisecond {
				t.Errorf("%s: event %d arrived %v after it was written", name, i, d)
			}
		}
	}
	// A Go client over h2.
	resp, err := p.client("goclient", true).Get(s.URL + "/chat")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Proto != "HTTP/2.0" {
		t.Errorf("go client proto %s", resp.Proto)
	}
	lines := make(chan time.Time, 100)
	go func() {
		br := bufio.NewReader(resp.Body)
		for {
			l, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(l, "data:") {
				lines <- time.Now()
			}
		}
	}()
	check("go", lines)
	resp.Body.Close()
	id := p.lastID()
	body := p.pxOK("body", id)
	if body != full.String() {
		t.Errorf("stored body differs:\n%q", body)
	}

	// curl, in its own tunnel.
	cmd := exec.Command("curl", "-sN", "--cacert", p.caFile(), "-x", p.proxyURL("curl").String(), s.URL+"/chat")
	out, _ := cmd.StdoutPipe()
	cmd.Start()
	clines := make(chan time.Time, 100)
	go func() {
		br := bufio.NewReader(out)
		for {
			l, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(l, "data:") {
				clines <- time.Now()
			}
		}
	}()
	check("curl", clines)
	cmd.Wait()

	// Mid-stream: pending, with the body so far.
	go func() {
		resp, err := p.client("mid", true).Get(s.URL + "/chat?hold=1")
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	for i := 0; i < 10; i++ {
		<-written
	}
	time.Sleep(300 * time.Millisecond)
	out1 := p.pxOK("ls", "--pending")
	if !strings.Contains(out1, "pending") || !strings.Contains(out1, "/chat?hold=1") {
		t.Errorf("mid-stream ls --pending:\n%s", out1)
	}
	mid := strings.Fields(out1)[0]
	so := p.pxOK("show", mid, "--resp", "--body", "--max", "100000")
	if !strings.Contains(so, "tok9 ") || strings.Contains(so, "tok10 ") {
		t.Errorf("mid-stream body:\n%s", so)
	}
	close(release)
	for i := 10; i < 20; i++ {
		<-written
	}
	p.waitDone(mid)

	// SSE text and candidates.
	txt := p.pxOK("show", id, "--sse-text", "--sse-path", "choices.delta.content")
	want := ""
	for i := 0; i < 20; i++ {
		want += fmt.Sprintf("tok%d ", i)
	}
	if strings.TrimSpace(txt) != strings.TrimSpace(want) {
		t.Errorf("sse-text: %q", txt)
	}
	cands, errs, _ := p.px("show", id, "--sse-text")
	if !strings.HasPrefix(cands, "choices.delta.content  20 events") || !strings.Contains(cands, "meta.thinking") || !strings.Contains(errs, "--sse-path") {
		t.Errorf("candidates:\n%s%s", cands, errs)
	}
	evs := p.pxOK("show", id, "--sse", "--max", "100000")
	if n := strings.Count(evs, "\n"); n != 20 || !strings.HasPrefix(evs, "1  +") {
		t.Errorf("--sse: %d lines\n%s", n, evs)
	}
}

func TestPassthroughProtocols(t *testing.T) {
	p := startPx(t)
	h2s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	h1s := tlsServer(t, http.HandlerFunc(echoHandler), false)
	get := func(c *http.Client, u string) echoed {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var e echoed
		json.NewDecoder(resp.Body).Decode(&e)
		e.Proto = resp.Proto + " " + e.Proto
		return e
	}
	if e := get(p.client("a", true), h2s.URL); e.Proto != "HTTP/2.0 HTTP/2.0" {
		t.Errorf("h2 client to h2 server: %s", e.Proto)
	}
	if e := get(p.client("a", false), h2s.URL); e.Proto != "HTTP/1.1 HTTP/1.1" {
		t.Errorf("h1 client to h2 server: %s", e.Proto)
	}
	if e := get(p.client("a", true), h1s.URL); e.Proto != "HTTP/1.1 HTTP/1.1" {
		t.Errorf("h2-offering client to h1 server: %s", e.Proto)
	}
	p.lastID()
	ls := p.pxOK("ls")
	if strings.Count(ls, "\n") != 3 {
		t.Errorf("ls:\n%s", ls)
	}

	// Connection: close after each response, then GOAWAY: the tunnel survives.
	closer := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		io.WriteString(w, "ok")
	}), false)
	tc := p.tunnel(t, "a", strings.TrimPrefix(closer.URL, "https://"), []string{"http/1.1"})
	br := bufio.NewReader(tc)
	for i := 0; i < 3; i++ {
		fmt.Fprintf(tc, "GET /c%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("request %d in the same tunnel: %v", i, err)
		}
		b, _ := io.ReadAll(resp.Body)
		if string(b) != "ok" || resp.Close {
			t.Errorf("request %d: %q close=%v", i, b, resp.Close)
		}
	}
	tc.Close()

	// GOAWAY: the server closes idle conns after 100 ms, so each request
	// after a pause needs a fresh upstream conn in the same tunnel.
	goaway := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	goaway.EnableHTTP2 = true
	goaway.Config.IdleTimeout = 100 * time.Millisecond
	goaway.StartTLS()
	defer goaway.Close()
	c := p.client("a", true)
	for i := 0; i < 4; i++ {
		resp, err := c.Get(goaway.URL + "/g" + strconv.Itoa(i))
		if err != nil {
			t.Fatalf("after GOAWAY, request %d: %v", i, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Proto != "HTTP/2.0" {
			t.Errorf("request %d: %d %s", i, resp.StatusCode, resp.Proto)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func TestNothingChanges(t *testing.T) {
	p := startPx(t)
	s := tlsServer(t, http.HandlerFunc(echoHandler), false)
	host := strings.TrimPrefix(s.URL, "https://")
	tc := p.tunnel(t, "a", host, []string{"http/1.1"})
	fmt.Fprintf(tc, "GET /a|b^c?x=%%zz;y=1&z=2 HTTP/1.1\r\nHost: %s\r\nX-Test: one\r\n\r\n", host)
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	var e echoed
	json.NewDecoder(resp.Body).Decode(&e)
	if e.URI != "/a|b^c?x=%zz;y=1&z=2" {
		t.Errorf("target arrived as %q", e.URI)
	}
	if len(e.Header) != 1 || e.Header.Get("X-Test") != "one" {
		t.Errorf("headers arrived as %v", e.Header)
	}

	// h2: still nothing added.
	h2s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	req, _ := http.NewRequest("GET", h2s.URL+"/x", nil)
	req.Header["User-Agent"] = []string{""}
	req.Header.Set("X-Test", "two")
	r2, err := p.client("a", true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(r2.Body).Decode(&e)
	r2.Body.Close()
	for _, h := range []string{"User-Agent", "Accept-Encoding", "X-Forwarded-For"} {
		if e.Header.Get(h) != "" {
			t.Errorf("h2: px added %s", h)
		}
	}

	// No Content-Type or Date upstream: none downstream.
	bare := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Content-Type"] = nil
		w.Header()["Date"] = nil
		w.Write([]byte("\x00\x01binary-ish"))
	}), false)
	r3, err := p.client("a", false).Get(bare.URL)
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if _, ok := r3.Header["Content-Type"]; ok {
		t.Errorf("Content-Type added: %v", r3.Header)
	}
	if _, ok := r3.Header["Date"]; ok {
		t.Errorf("Date added: %v", r3.Header)
	}
}

func TestFailureTrailersDuplex(t *testing.T) {
	p := startPx(t)
	// A failed dial: a 502 row with state error.
	dead := freePort(t)
	resp, err := p.client("a", false).Get(fmt.Sprintf("https://127.0.0.1:%d/dead", dead))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Errorf("dead host: %d", resp.StatusCode)
	}
	id := p.lastID()
	ls := p.pxOK("ls")
	if !strings.Contains(ls, "GET 502") || !strings.Contains(ls, "  error  ") {
		t.Errorf("ls after dead dial:\n%s", ls)
	}
	if show := p.pxOK("show", id); !strings.Contains(show, "refused") {
		t.Errorf("show of a dead dial:\n%s", show)
	}

	// Trailers, h1 and h2.
	tr := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Sum")
		io.WriteString(w, "body")
		w.(http.Flusher).Flush()
		w.Header().Set("X-Sum", "42")
	})
	for _, h2 := range []bool{false, true} {
		s := tlsServer(t, tr, h2)
		resp, err := p.client("a", h2).Get(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.Trailer.Get("X-Sum") != "42" {
			t.Errorf("h2=%v trailer: %v", h2, resp.Trailer)
		}
		if h := p.pxOK("show", p.lastID(), "--resp", "--header", "x-sum"); h != "X-Sum: 42\n" {
			t.Errorf("h2=%v stored trailer: %q", h2, h)
		}
	}

	// h2 full duplex: the server echoes each line as it arrives.
	dup := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		br := bufio.NewReader(r.Body)
		for {
			l, err := br.ReadString('\n')
			if err != nil {
				return
			}
			io.WriteString(w, "echo "+l)
			w.(http.Flusher).Flush()
		}
	}), true)
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", dup.URL, pr)
	r2, err := p.client("a", true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(r2.Body)
	for i := 0; i < 3; i++ {
		fmt.Fprintf(pw, "line%d\n", i)
		l, err := br.ReadString('\n')
		if err != nil || l != fmt.Sprintf("echo line%d\n", i) {
			t.Fatalf("duplex %d: %q %v", i, l, err)
		}
	}
	pw.Close()
	r2.Body.Close()
	did := p.lastID()
	if b := p.pxOK("body", did, "--req"); b != "line0\nline1\nline2\n" {
		t.Errorf("duplex request body %q", b)
	}
}

func TestTargetsAndLabels(t *testing.T) {
	p := startPx(t)
	s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	connect := func(auth string) (*http.Response, string) {
		t.Helper()
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if auth != "" {
			auth = "Proxy-Authorization: Basic " + base64std(auth) + "\r\n"
		}
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: x\r\n%s\r\n", strings.TrimPrefix(s.URL, "https://"), auth)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	// No credentials: 407 with the hint, for plain requests and CONNECT.
	resp, b := connect("")
	if resp.StatusCode != 407 || !strings.Contains(resp.Status, `px env -t acme --label me`) || !strings.Contains(b, "curl -x http://acme:me@") ||
		resp.Header.Get("Proxy-Authenticate") != `Basic realm="px"` {
		t.Errorf("407: %s %v %s", resp.Status, resp.Header, b)
	}
	out, err := exec.Command("curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "-x", p.proxyURL("").String(), "http://127.0.0.1:1/").Output()
	if string(out) != "407" {
		t.Errorf("plain request without credentials: %s %v", out, err)
	}
	// An unknown target, a target without a label, and a bad label each say what's wrong.
	for auth, want := range map[string]string{
		"nope:me": "px has no target nope: px target add nope",
		"t:":      `bad label "": the proxy password is the label`,
		"t":       `bad label "": the proxy password is the label`,
		"t:a@b":   `bad label "a@b"`,
		"../x:me": `bad target "../x"`,
	} {
		if resp, _ := connect(auth); resp.StatusCode != 407 || !strings.Contains(resp.Status, want) {
			t.Errorf("%s: %s, want %q", auth, resp.Status, want)
		}
	}
	// The label is recorded, and --label filters on it.
	for _, l := range []string{"alice", "bob.2"} {
		resp, err := p.client(l, true).Get(s.URL + "/" + l)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	p.lastID()
	ls := p.pxOK("ls", "--label", "bob\\.2")
	if strings.Count(ls, "\n") != 1 || !strings.Contains(ls, "  bob.2  ") {
		t.Errorf("--label:\n%s", ls)
	}
	if _, errs, _ := p.px("ls", "--label", "bo"); !strings.Contains(errs, "0 matches") {
		t.Errorf("--label matches the whole value: %s", errs)
	}

	// A target added while px runs takes traffic at once, into its own store.
	if out := p.pxOK("target", "add", "beta"); !strings.HasPrefix(out, "added target beta: ") {
		t.Errorf("target add: %s", out)
	}
	if out := p.pxOK("target", "add", "beta"); !strings.HasPrefix(out, "target beta exists") {
		t.Errorf("target add again: %s", out)
	}
	beta := &pxi{t: t, home: p.home, name: "beta", port: p.port}
	resp, err = beta.client("carol", true).Get(s.URL + "/beta-only")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	time.Sleep(300 * time.Millisecond)
	if _, errs, code := p.px("ls"); code != 2 || !strings.Contains(errs, "several targets (beta, t): add -t NAME") {
		t.Errorf("ls with two targets and no -t: %d %s", code, errs)
	}
	// Names that differ only in case are one name: macOS folders ignore case.
	if _, errs, code := p.px("target", "add", "Beta"); code != 2 || !strings.Contains(errs, "target beta exists, and names differ in case only: use beta") {
		t.Errorf("target add Beta: %d %s", code, errs)
	}
	if resp, _ := connect("T:me"); resp.StatusCode != 407 || !strings.Contains(resp.Status, "px has no target T, but t: names differ in case only") {
		t.Errorf("T:me: %s", resp.Status)
	}
	if _, errs, code := p.px("ls", "-t", "BETA"); code != 2 || !strings.Contains(errs, "no target BETA, but beta: names differ in case only, so use -t beta") {
		t.Errorf("ls -t BETA: %d %s", code, errs)
	}
	if ls := p.pxOK("-t", "beta", "ls"); strings.Count(ls, "\n") != 1 || !strings.Contains(ls, "  carol  ") || !strings.Contains(ls, "/beta-only") {
		t.Errorf("ls -t beta:\n%s", ls)
	}
	if ls := p.pxOK("ls", "-t", "t"); strings.Contains(ls, "beta-only") || strings.Count(ls, "\n") != 2 {
		t.Errorf("ls -t t holds beta's request:\n%s", ls)
	}
	if out, errs, code := p.px("ls", "-t", "gamma"); code != 2 || !strings.Contains(errs, "no target gamma: px target add gamma") {
		t.Errorf("ls -t gamma: %d %s%s", code, out, errs)
	}
	if out, _, _ := p.px("env", "-t", "gamma", "--label", "x"); out != "false\n" {
		t.Errorf("env for a missing target printed %q", out)
	}
	ps := p.pxOK("ps")
	if !strings.HasPrefix(ps, fmt.Sprintf("px running on 127.0.0.1:%d, pid ", p.port)) || !strings.Contains(ps, "\nbeta  1  ") || !strings.Contains(ps, "\nt  2  ") {
		t.Errorf("ps:\n%s", ps)
	}
	// GET / names the targets, for the extension's popup.
	r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", p.port))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Px      string
		Targets []string
	}
	json.NewDecoder(r.Body).Decode(&v)
	r.Body.Close()
	if v.Px == "" || strings.Join(v.Targets, ",") != "beta,t" {
		t.Errorf("GET /: %+v", v)
	}
}

func TestCrashRecovery(t *testing.T) {
	p := startPx(t)
	written := make(chan struct{}, 10)
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 3; i++ {
			fmt.Fprintf(w, "data: part%d\n\n", i)
			w.(http.Flusher).Flush()
		}
		written <- struct{}{}
		<-r.Context().Done()
	}), true)
	go func() {
		resp, err := p.client("a", true).Get(s.URL + "/stream")
		if err == nil {
			io.Copy(io.Discard, resp.Body)
		}
	}()
	<-written
	time.Sleep(300 * time.Millisecond)
	p.cmd.Process.Kill()
	p.cmd.Wait()
	if entries, _ := os.ReadDir(filepath.Join(p.home, "targets", "t", "tmp")); len(entries) == 0 {
		t.Fatal("no part file left by the crash")
	}
	p.serve()
	rows := p.rows()
	if len(rows) != 1 || rows[0]["state"] != "aborted" {
		t.Fatalf("after restart: %v", rows)
	}
	if b := p.pxOK("body", fmt.Sprint(rows[0]["id"])); b != "data: part0\n\ndata: part1\n\ndata: part2\n\n" {
		t.Errorf("partial body %q", b)
	}
	if entries, _ := os.ReadDir(filepath.Join(p.home, "targets", "t", "tmp")); len(entries) != 0 {
		t.Errorf("tmp/ not empty: %v", entries)
	}
}

func TestShowViews(t *testing.T) {
	p := startPx(t)
	csp := "default-src 'self'; " + strings.Repeat("script-src https://cdn.example.com; ", 60)
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("Set-Cookie", "sid=abc; Path=/")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"resp":"`+strings.Repeat("r", 3000)+`"}`)
	}), true)
	req, _ := http.NewRequest("POST", s.URL+"/api?q=1", strings.NewReader(`{"req":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Req-Only", "yes")
	resp, err := p.client("a", true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// Read it all: closing early resets the h2 stream, and the row is aborted.
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	id := p.lastID()

	full := p.pxOK("show", id)
	if !strings.Contains(full, "POST "+s.URL+"/api?q=1 HTTP/2") || !strings.Contains(full, "HTTP/2 200") ||
		!strings.Contains(full, `{"req":"hello"}`) || !strings.Contains(full, "…+1,") || !strings.Contains(full, "chars: --max 3011") {
		t.Errorf("show:\n%s", full)
	}
	if len(full) > 10000 {
		t.Errorf("show printed %d", len(full))
	}
	head := p.pxOK("show", id, "--resp", "--head")
	if !strings.HasPrefix(head, "HTTP/2 200\n") || strings.Contains(head, `"resp"`) || strings.Contains(head, "X-Req-Only") {
		t.Errorf("--resp --head:\n%s", head)
	}
	rhead := p.pxOK("show", id, "--req", "--head")
	if !strings.HasPrefix(rhead, "POST ") || !strings.Contains(rhead, "X-Req-Only: yes") || strings.Contains(rhead, "hello") {
		t.Errorf("--req --head:\n%s", rhead)
	}
	body := p.pxOK("show", id, "--body")
	if !strings.HasPrefix(body, `{"resp":"rrr`) || strings.Contains(body, "HTTP/2") {
		t.Errorf("--body:\n%s", body)
	}
	if rb := p.pxOK("show", id, "--req", "--body"); rb != "{\"req\":\"hello\"}\n" {
		t.Errorf("--req --body: %q", rb)
	}
	hdr := p.pxOK("show", id, "--header", "content-security-policy")
	if hdr != "Content-Security-Policy: "+csp+"\n" {
		t.Errorf("--header CSP cut or wrong: %d chars", len(hdr))
	}
	if h := p.pxOK("show", id, "--req", "--header", "x-req-only|set-cookie"); h != "X-Req-Only: yes\n" {
		t.Errorf("--req --header: %q", h)
	}
	if h := p.pxOK("show", id, "--resp", "--header", "x-req-only|set-cookie"); h != "Set-Cookie: sid=abc; Path=/\n" {
		t.Errorf("--resp --header: %q", h)
	}
	cutHead := p.pxOK("show", id, "--resp", "--head")
	if !strings.Contains(cutHead, "…+") || !strings.Contains(cutHead, "--max") {
		t.Errorf("long header not cut with a note:\n%s", cutHead)
	}

	// An SSE stream that gunzips to 25 MB is read only to 20 MB.
	bomb := gz(bytes.Repeat([]byte("data: x\n\n"), 25<<20/9))
	s2 := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(bomb)
	}), true)
	if resp, err = p.client("a", true).Get(s2.URL + "/bomb"); err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	id = p.lastID()
	if _, errs, code := p.px("show", id, "--sse"); code != 0 || !strings.Contains(errs, "only the events in the first 20 MB are shown; all of them: px body "+id) {
		t.Errorf("show --sse on 25 MB: exit %d %s", code, errs)
	}
}

func TestEncodings(t *testing.T) {
	p := startPx(t)
	text := strings.Repeat("the quick brown fox needle ", 200)
	encs := map[string][]byte{"gzip": gz([]byte(text)), "br": br([]byte(text)), "zstd": zst([]byte(text)), "gzip, br": br(gz([]byte(text)))}
	for enc, b := range encs {
		b := b
		enc := enc
		s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", enc)
			w.Header().Set("Content-Type", "text/plain")
			w.Write(b)
		}), true)
		resp, err := p.client("a", true).Get(s.URL + "/" + strings.ReplaceAll(enc, ", ", "-"))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if sha(got) != sha(b) {
			t.Errorf("%s: client got different bytes", enc)
		}
		id := p.lastID()
		if raw := p.pxOK("body", id, "--raw"); sha([]byte(raw)) != sha(b) {
			t.Errorf("%s: stored bytes differ", enc)
		}
		if dec := p.pxOK("body", id); dec != text {
			t.Errorf("%s: decoded body differs", enc)
		}
		if show := p.pxOK("show", id, "--body"); !strings.HasPrefix(show, "the quick brown fox") {
			t.Errorf("%s: show --body: %q", enc, show[:min(80, len(show))])
		}
		if ls := p.pxOK("ls", "--resp", "needle", "--path", "/"+strings.ReplaceAll(enc, ", ", "-")+"$"); strings.Count(ls, "\n") != 1 {
			t.Errorf("%s: --resp didn't see the decoded text:\n%s", enc, ls)
		}
	}
	if _, errs, _ := p.px("ls", "--resp", "nothere"); !strings.Contains(errs, "0 matches") {
		t.Errorf("--resp nothere: %s", errs)
	}
}

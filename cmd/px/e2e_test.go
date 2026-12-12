//go:build e2e

package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var pxBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "px-e2e-bin")
	if err != nil {
		panic(err)
	}
	pxBin = filepath.Join(dir, "px")
	if out, err := exec.Command("go", "build", "-o", pxBin, ".").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build px: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func freePort(t testing.TB) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// pxi is one px daemon under test.
type pxi struct {
	t    testing.TB
	home string
	name string
	port int
	cmd  *exec.Cmd
	log  *bytes.Buffer
}

func newHome(t testing.TB) string {
	h, err := os.MkdirTemp("", "pxhome")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(h) })
	return h
}

func startPx(t testing.TB, args ...string) *pxi {
	p := &pxi{t: t, home: newHome(t), name: "t", port: freePort(t)}
	p.serve(args...)
	return p
}

func (p *pxi) serve(args ...string) {
	p.t.Helper()
	p.log = &bytes.Buffer{}
	p.cmd = exec.Command(pxBin, append([]string{"serve", p.name, "--port", strconv.Itoa(p.port)}, args...)...)
	p.cmd.Env = p.env()
	p.cmd.Stderr = p.log
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	cmd := p.cmd
	p.t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", p.port))
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	p.t.Fatalf("px serve didn't listen: %s", p.log)
}

// stop sends SIGTERM and waits for the daemon to exit.
func (p *pxi) stop() {
	p.cmd.Process.Signal(syscall.SIGTERM)
	p.cmd.Wait()
}

func (p *pxi) env() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToLower(e), "http_proxy=") && !strings.HasPrefix(strings.ToLower(e), "https_proxy=") &&
			!strings.HasPrefix(e, "PX_") {
			env = append(env, e)
		}
	}
	return append(env, "PX_HOME="+p.home)
}

// px runs a px command against this instance's home.
func (p *pxi) px(args ...string) (string, string, int) {
	p.t.Helper()
	cmd := exec.Command(pxBin, args...)
	cmd.Env = p.env()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		p.t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// pxOK runs a px command and fails the test unless it exits 0.
func (p *pxi) pxOK(args ...string) string {
	p.t.Helper()
	out, errs, code := p.px(args...)
	if code != 0 {
		p.t.Fatalf("px %v: exit %d\n%s%s", args, code, out, errs)
	}
	return out
}

func (p *pxi) proxyURL(label string) *url.URL {
	u, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", p.port))
	if label != "" {
		u.User = url.UserPassword(label, "x")
	}
	return u
}

func (p *pxi) caFile() string { return filepath.Join(p.home, "ca", "ca.crt") }

func (p *pxi) pool() *x509.CertPool {
	b, err := os.ReadFile(p.caFile())
	if err != nil {
		p.t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(b)
	return pool
}

// client is a Go client through px with a label, trusting px's CA.
func (p *pxi) client(label string, h2 bool) *http.Client {
	tr := &http.Transport{Proxy: http.ProxyURL(p.proxyURL(label)), TLSClientConfig: &tls.Config{RootCAs: p.pool()},
		DisableCompression: true, ForceAttemptHTTP2: h2, MaxIdleConnsPerHost: 100}
	if !h2 {
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

// waitRow polls until the latest row matching args is in a final state.
func (p *pxi) waitDone(id string) {
	p.t.Helper()
	for i := 0; i < 100; i++ {
		out, _, _ := p.px("ls", "--json", "--limit", "500")
		for _, l := range strings.Split(out, "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && fmt.Sprint(m["id"]) == id && m["state"] != "pending" {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.t.Fatalf("request %s never finished", id)
}

// lastID returns the newest request id once it is final.
func (p *pxi) lastID() string {
	p.t.Helper()
	time.Sleep(250 * time.Millisecond) // the writer commits every 100 ms
	for i := 0; i < 100; i++ {
		out, _, _ := p.px("ls", "--ids", "--limit", "1")
		id := strings.TrimSpace(out)
		if id != "" {
			p.waitDone(id)
			return id
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.t.Fatal("no request recorded")
	return ""
}

func (p *pxi) rows() []map[string]any {
	out := p.pxOK("ls", "--json", "--limit", "100000")
	var rows []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			p.t.Fatalf("bad json line %q", l)
		}
		rows = append(rows, m)
	}
	return rows
}

func tlsServer(t testing.TB, h http.Handler, h2 bool) *httptest.Server {
	s := httptest.NewUnstartedServer(h)
	s.EnableHTTP2 = h2
	s.Config.ErrorLog = nil
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// echo answers with what it received.
type echoed struct {
	Method, URI, Proto, Host string
	Header                   http.Header
	Body                     string
}

func echoHandler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	json.NewEncoder(w).Encode(echoed{r.Method, r.RequestURI, r.Proto, r.Host, r.Header, string(b)})
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// tunnel opens a CONNECT tunnel through px and starts TLS in it.
func (p *pxi) tunnel(t testing.TB, label, target string, protos []string) *tls.Conn {
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port))
	if err != nil {
		t.Fatal(err)
	}
	auth := ""
	if label != "" {
		auth = "Proxy-Authorization: Basic " + basic(label) + "\r\n"
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, auth)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	tc := tls.Client(c, &tls.Config{RootCAs: p.pool(), NextProtos: protos, ServerName: "127.0.0.1"})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	return tc
}

func basic(label string) string {
	return base64std(label + ":x")
}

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

func TestLabels(t *testing.T) {
	p := startPx(t)
	s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	// No credentials: 407 with the hint, for plain requests and CONNECT.
	c, _ := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: x\r\n\r\n", strings.TrimPrefix(s.URL, "https://"))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	c.Close()
	if resp.StatusCode != 407 || !strings.Contains(resp.Status, "px env --label") || !strings.Contains(string(b), "curl -x http://agentA:x@") ||
		resp.Header.Get("Proxy-Authenticate") != `Basic realm="px"` {
		t.Errorf("407: %s %v %s", resp.Status, resp.Header, b)
	}
	out, err := exec.Command("curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "-x", p.proxyURL("").String(), "http://127.0.0.1:1/").Output()
	if string(out) != "407" {
		t.Errorf("plain request without label: %s %v", out, err)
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
	if entries, _ := os.ReadDir(filepath.Join(p.home, "instances", "t", "tmp")); len(entries) == 0 {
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
	if entries, _ := os.ReadDir(filepath.Join(p.home, "instances", "t", "tmp")); len(entries) != 0 {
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

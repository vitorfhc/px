package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// inProxy runs px's proxy in this process, so -race sees its goroutines, with
// target t in a new PX_HOME. It returns the proxy's address and its CA.
func inProxy(t *testing.T) (string, *x509.CertPool) {
	t.Setenv("PX_HOME", t.TempDir())
	if err := setupTarget(flag.NewFlagSet("target", flag.ContinueOnError))([]string{"add", "t"}); err != nil {
		t.Fatal(err)
	}
	ca, err := loadCA()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rg := newRegistry(true)
	p := newProxy(ln.Addr().(*net.TCPAddr).Port, ca, rg)
	// A handler may still be storing a body once the client has its response,
	// and stop doesn't wait: the test's folder has to outlive every handler.
	var busy sync.RWMutex
	p.srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		busy.RLock()
		defer busy.RUnlock()
		p.ServeHTTP(w, r)
	})
	p.serve(ln)
	t.Cleanup(func() {
		p.stop()
		busy.Lock()
		rg.closeAll()
	})
	b, err := os.ReadFile(filepath.Join(caDir(), "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(b)
	return ln.Addr().String(), pool
}

// inTunnel opens a CONNECT tunnel through the proxy at px and starts TLS in it.
func inTunnel(t *testing.T, px string, pool *x509.CertPool, target string, protos []string) *tls.Conn {
	t.Helper()
	c, err := net.Dial("tcp", px)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n",
		target, target, base64.StdEncoding.EncodeToString([]byte("t:l")))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	host, _, _ := net.SplitHostPort(target)
	tc := tls.Client(c, &tls.Config{RootCAs: pool, NextProtos: protos, ServerName: host})
	tc.SetDeadline(time.Now().Add(30 * time.Second))
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	return tc
}

// h2Over speaks h2 over a tunnel's conn.
func h2Over(t *testing.T, tc *tls.Conn) *http.ClientConn {
	t.Helper()
	var protos http.Protocols
	protos.SetHTTP2(true)
	tr := &http.Transport{Protocols: &protos, DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return tc, nil }}
	cc, err := tr.NewClientConn(context.Background(), "https", tc.ConnectionState().ServerName+":443")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func inClient(px string, pool *x509.CertPool, h2 bool) *http.Client {
	u := &url.URL{Scheme: "http", Host: px, User: url.UserPassword("t", "l")}
	tr := &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{RootCAs: pool}, ForceAttemptHTTP2: h2}
	if !h2 {
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

func testCert(t *testing.T) tls.Certificate {
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.StartTLS()
	c := s.TLS.Certificates[0]
	s.Close()
	return c
}

// rawServer is an HTTP/1.1 TLS server that hands each conn to serve.
func rawServer(t *testing.T, serve func(c net.Conn, br *bufio.Reader)) string {
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{testCert(t)}, NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				serve(c, bufio.NewReader(c))
			}()
		}
	}()
	return ln.Addr().String()
}

// readHead reads a request head as raw text.
func readHead(br *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		l, err := br.ReadString('\n')
		b.WriteString(l)
		if err != nil {
			return b.String(), err
		}
		if l == "\r\n" {
			return b.String(), nil
		}
	}
}

// dumpServer answers each request with its raw head, then the body and
// trailer section it read.
func dumpServer(t *testing.T) string {
	return rawServer(t, func(c net.Conn, br *bufio.Reader) {
		for {
			head, err := readHead(br)
			if err != nil {
				return
			}
			out := head
			if req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(head))); err == nil && len(req.TransferEncoding) > 0 {
				body, _ := io.ReadAll(httputil.NewChunkedReader(br))
				tr, _ := readHead(br)
				out += fmt.Sprintf("[body %q trailer %q]", body, tr)
			}
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(out), out)
		}
	})
}

// sendRaw sends raw request bytes in a new tunnel and returns the response body.
func sendRaw(t *testing.T, px string, pool *x509.CertPool, addr, raw string) string {
	t.Helper()
	tc := inTunnel(t, px, pool, addr, []string{"http/1.1"})
	io.WriteString(tc, raw)
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("%q: %v", raw, err)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// Request targets and framing reach the server as received (#17, #19).
func TestFixTargetsInTransit(t *testing.T) {
	px, pool := inProxy(t)
	addr := dumpServer(t)
	H := "Host: " + addr + "\r\n"
	for _, c := range []struct{ name, raw, want string }{
		{"absolute form", "GET https://other.example:9999/abs?q=1 HTTP/1.1\r\n" + H + "\r\n", "GET https://other.example:9999/abs?q=1 HTTP/1.1\r\n"},
		{"//x", "GET //x/y?q HTTP/1.1\r\n" + H + "\r\n", "GET //x/y?q HTTP/1.1\r\n"},
		{"//x that Go would escape", "GET //a|b HTTP/1.1\r\n" + H + "\r\n", "GET https://" + addr + "//a|b HTTP/1.1\r\n"},
		{"OPTIONS *", "OPTIONS * HTTP/1.1\r\n" + H + "\r\n", "OPTIONS * HTTP/1.1\r\n"},
		{"as-is", "GET /a|b^c?x=%zz;y=1&z=2 HTTP/1.1\r\n" + H + "\r\n", "GET /a|b^c?x=%zz;y=1&z=2 HTTP/1.1\r\n"},
		{"HTTP/1.0 without Host", "GET /g HTTP/1.0\r\n\r\n", "Host: " + addr + "\r\n"},
		{"request trailer", "POST /t HTTP/1.1\r\n" + H + "Transfer-Encoding: chunked\r\nTrailer: X-T\r\n\r\n3\r\nabc\r\n0\r\nX-T: 1\r\n\r\n",
			`[body "abc" trailer "X-T: 1\r\n\r\n"]`},
	} {
		if got := sendRaw(t, px, pool, addr, c.raw); !strings.Contains(got, c.want) {
			t.Errorf("%s: the server got\n%s\nwant %q", c.name, got, c.want)
		}
	}

	// h2 keeps :path //x, and request trailers.
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %s body=%s trailer=%s", r.Method, r.RequestURI, r.Proto, b, r.Trailer.Get("X-T"))
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	for _, h2 := range []bool{false, true} {
		c := inClient(px, pool, h2)
		resp, err := c.Get(s.URL + "//x?q")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.HasPrefix(string(b), "GET //x?q ") {
			t.Errorf("h2=%v: //x arrived as %q", h2, b)
		}
		req, _ := http.NewRequest("POST", s.URL+"/t", nil)
		req.Trailer = http.Header{"X-T": nil}
		req.Body, req.ContentLength = &trailerBody{r: strings.NewReader("abc"), set: func() { req.Trailer.Set("X-T", "1") }}, -1
		resp, err = c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.HasSuffix(string(b), "body=abc trailer=1") {
			t.Errorf("h2=%v: trailer: %q", h2, b)
		}
	}
}

// trailerBody sets its request's trailer at EOF, as a client would.
type trailerBody struct {
	r   io.Reader
	set func()
}

func (b *trailerBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.set()
	}
	return n, err
}

func (b *trailerBody) Close() error { return nil }

// readLine reads one status line, failing after d.
func readLine(t *testing.T, c net.Conn, br *bufio.Reader, d time.Duration) string {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(d))
	l, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %q %v", l, err)
	}
	return l
}

// Expect: 100-continue: the client's 100 comes from the server, and a body
// the server refused isn't sent (#18). A 1xx after the 100 still arrives.
func TestFixExpectContinue(t *testing.T) {
	px, pool := inProxy(t)
	got := make(chan string, 1)
	// After 300 ms: 100, 103, then the body is read and counted.
	slow := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		if _, err := readHead(br); err != nil {
			return
		}
		time.Sleep(300 * time.Millisecond)
		io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: </a.css>\r\n\r\n")
		b := make([]byte, 11)
		io.ReadFull(br, b)
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
	})
	// A final 413 without 100, keeping the conn: then report what came.
	refuse := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		if _, err := readHead(br); err != nil {
			return
		}
		io.WriteString(c, "HTTP/1.1 413 Payload Too Large\r\nContent-Length: 4\r\n\r\nnope")
		c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		b, _ := io.ReadAll(br)
		got <- string(b)
	})
	// No 100 at all: px waits a second, then the body goes.
	mute := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		if _, err := readHead(br); err != nil {
			return
		}
		b := make([]byte, 11)
		io.ReadFull(br, b)
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
	})
	req := func(addr string) string {
		return "POST /up HTTP/1.1\r\nHost: " + addr + "\r\nContent-Length: 11\r\nExpect: 100-continue\r\n\r\n"
	}

	tc := inTunnel(t, px, pool, slow, []string{"http/1.1"})
	br := bufio.NewReader(tc)
	t0 := time.Now()
	io.WriteString(tc, req(slow))
	if l := readLine(t, tc, br, 5*time.Second); !strings.Contains(l, " 100 ") || time.Since(t0) < 250*time.Millisecond {
		t.Fatalf("slow server: first %q after %v, want the server's 100", l, time.Since(t0))
	}
	io.WriteString(tc, "hello world")
	tc.SetReadDeadline(time.Now().Add(5 * time.Second))
	readHead(br) // the rest of the 100
	if hint, err := http.ReadResponse(br, nil); err != nil || hint.StatusCode != 103 || hint.Header.Get("Link") != "</a.css>" {
		t.Fatalf("slow server: after the 100, %v %v", hint, err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "hello world" || resp.Header.Get("Link") != "" {
		t.Errorf("slow server: %d %q %v", resp.StatusCode, b, resp.Header)
	}

	tc = inTunnel(t, px, pool, refuse, []string{"http/1.1"})
	br = bufio.NewReader(tc)
	io.WriteString(tc, req(refuse))
	if l := readLine(t, tc, br, 5*time.Second); !strings.Contains(l, " 413 ") {
		t.Errorf("refusing server: first %q, want 413", l)
	}
	if b := <-got; b != "" {
		t.Errorf("refusing server got the body %q", b)
	}

	tc = inTunnel(t, px, pool, mute, []string{"http/1.1"})
	br = bufio.NewReader(tc)
	t0 = time.Now()
	io.WriteString(tc, req(mute))
	if l := readLine(t, tc, br, 5*time.Second); !strings.Contains(l, " 100 ") || time.Since(t0) < 900*time.Millisecond {
		t.Errorf("mute server: first %q after %v, want 100 after a second", l, time.Since(t0))
	}
	readHead(br)
	io.WriteString(tc, "hello world")
	tc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 200 {
		t.Errorf("mute server: %v %v", resp, err)
	}
}

// 1xx responses reach the client, on h1 and h2, and their headers stay out
// of the final response (#21).
func TestFixEarlyHints(t *testing.T) {
	px, pool := inProxy(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload; as=style")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		io.WriteString(w, "final")
	})
	for _, h2 := range []bool{false, true} {
		s := httptest.NewUnstartedServer(h)
		s.EnableHTTP2 = h2
		s.StartTLS()
		t.Cleanup(s.Close)
		var hints []string
		trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
			hints = append(hints, fmt.Sprintf("%d %s", code, h.Get("Link")))
			return nil
		}}
		req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), "GET", s.URL, nil)
		resp, err := inClient(px, pool, h2).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		major := 1
		if h2 {
			major = 2
		}
		if len(hints) != 1 || hints[0] != "103 </style.css>; rel=preload; as=style" || string(b) != "final" || resp.Header.Get("Link") != "" ||
			resp.ProtoMajor != major {
			t.Errorf("h2=%v: hints %q, final %s %q %v", h2, hints, resp.Proto, b, resp.Header)
		}
	}
}

// idleServer closes each conn a second after accepting it: a server that
// dropped the conn px dialed during the client's handshake.
func idleServer(t *testing.T, h2 bool) *httptest.Server {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %q", r.Method, r.Proto, b)
	}))
	s.EnableHTTP2 = h2
	s.Config.ConnState = func(c net.Conn, st http.ConnState) {
		if st == http.StateNew {
			time.AfterFunc(time.Second, func() { c.Close() })
		}
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// The tunnel's first request survives a handshake conn the server closed
// while the client was idle (#9).
func TestFixStaleFirstConn(t *testing.T) {
	px, pool := inProxy(t)
	h1 := idleServer(t, false)
	addr := strings.TrimPrefix(h1.URL, "https://")
	for _, c := range []struct{ raw, want string }{
		{"GET /a HTTP/1.1\r\nHost: " + addr + "\r\n\r\n", `GET HTTP/1.1 ""`},
		{"POST /b HTTP/1.1\r\nHost: " + addr + "\r\nContent-Length: 0\r\n\r\n", `POST HTTP/1.1 ""`},
	} {
		tc := inTunnel(t, px, pool, addr, []string{"http/1.1"})
		time.Sleep(1500 * time.Millisecond)
		io.WriteString(tc, c.raw)
		resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(b) != c.want {
			t.Errorf("%q after the server closed the handshake conn: %d %q", c.raw, resp.StatusCode, b)
		}
	}
	// A body px never read can go again: Expect holds it back.
	tc := inTunnel(t, px, pool, addr, []string{"http/1.1"})
	time.Sleep(1500 * time.Millisecond)
	br := bufio.NewReader(tc)
	io.WriteString(tc, "POST /c HTTP/1.1\r\nHost: "+addr+"\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n")
	if l := readLine(t, tc, br, 5*time.Second); !strings.Contains(l, " 100 ") {
		t.Fatalf("Expect after the server closed the handshake conn: %q", l)
	}
	readHead(br)
	io.WriteString(tc, "hi")
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 200 {
		t.Errorf("Expect: %v %v", resp, err)
	}

	h2 := idleServer(t, true)
	cc := h2Over(t, inTunnel(t, px, pool, strings.TrimPrefix(h2.URL, "https://"), []string{"h2"}))
	time.Sleep(1500 * time.Millisecond)
	req, _ := http.NewRequest("GET", h2.URL+"/h2", nil)
	resp, err := cc.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != `GET HTTP/2.0 ""` {
		t.Errorf("h2 after the server closed the handshake conn: %d %q", resp.StatusCode, b)
	}
}

// A request the server may have acted on before the handshake's conn broke
// goes again only if it is idempotent: a GET is resent, a POST isn't.
func TestFixFirstConnNoDuplicate(t *testing.T) {
	px, pool := inProxy(t)
	var mu sync.Mutex
	seen := map[string]int{}
	conns := 0
	// The first conn reads one request and drops it unanswered; later ones answer.
	addr := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		mu.Lock()
		conns++
		first := conns == 1
		mu.Unlock()
		for {
			head, err := readHead(br)
			if err != nil {
				return
			}
			method, _, _ := strings.Cut(head, " ")
			mu.Lock()
			seen[method]++
			mu.Unlock()
			if first {
				return
			}
			io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}
	})
	const none, empty = "Content-Length: 0\r\n\r\n", "Transfer-Encoding: chunked\r\n\r\n0\r\n\r\n"
	for _, c := range []struct {
		method string
		body   string
		status int
		times  int
	}{{"GET", none, 200, 2}, {"POST", none, 502, 1},
		{"GET", empty, 200, 2}, // an empty body of unknown length is read, and still whole
	} {
		mu.Lock()
		conns, seen = 0, map[string]int{}
		mu.Unlock()
		tc := inTunnel(t, px, pool, addr, []string{"http/1.1"})
		fmt.Fprintf(tc, "%s /x HTTP/1.1\r\nHost: %s\r\n%s", c.method, addr, c.body)
		resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mu.Lock()
		n := seen[c.method]
		mu.Unlock()
		if resp.StatusCode != c.status || n != c.times {
			t.Errorf("%s on a handshake conn that broke unanswered: %d, and the server saw it %d times (want %d, %d)", c.method, resp.StatusCode, n, c.status, c.times)
		}
	}
}

// keepListener hands a test the raw conns a server accepts.
type keepListener struct {
	net.Listener
	ch chan net.Conn
}

func (l *keepListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.ch <- c
	}
	return c, err
}

// The handshake's upstream conn waits parkFor for the tunnel's first request;
// then px closes it and the request dials anew. Nothing reads the conn while
// it waits, so px can't tell when it dies: used late, a dead one cost a POST
// with a body a 502 (`px: write ...: broken pipe` on h2), which px can't
// send twice. Here the server resets it, closes it, or leaves it open.
func TestFixParkedConnExpires(t *testing.T) {
	old := parkFor
	parkFor = 100 * time.Millisecond
	t.Cleanup(func() { parkFor = old })
	px, pool := inProxy(t)
	for _, proto := range []string{"h2", "http/1.1"} {
		up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "%s %s %s", r.Method, r.Proto, b)
		}))
		kl := &keepListener{up.Listener, make(chan net.Conn, 16)}
		up.Listener = kl
		up.EnableHTTP2 = proto == "h2"
		up.Config.ErrorLog = log.New(io.Discard, "", 0)
		up.StartTLS()
		t.Cleanup(up.Close)
		addr := strings.TrimPrefix(up.URL, "https://")
		for _, kill := range []string{"reset", "close", ""} {
			tc := inTunnel(t, px, pool, addr, []string{proto})
			parked := <-kl.ch
			switch kill {
			case "reset":
				parked.(*net.TCPConn).SetLinger(0)
				parked.Close()
			case "close":
				parked.Close()
			}
			time.Sleep(3 * parkFor)
			var resp *http.Response
			var err error
			if proto == "h2" {
				req, _ := http.NewRequest("POST", up.URL+"/x", strings.NewReader("a=1"))
				resp, err = h2Over(t, tc).RoundTrip(req)
			} else {
				io.WriteString(tc, "POST /x HTTP/1.1\r\nHost: "+addr+"\r\nContent-Length: 3\r\n\r\na=1")
				resp, err = http.ReadResponse(bufio.NewReader(tc), nil)
			}
			if err != nil {
				t.Fatalf("%s, parked conn %q: %v", proto, kill, err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			want := "POST HTTP/1.1 a=1"
			if proto == "h2" {
				want = "POST HTTP/2.0 a=1"
			}
			fresh := 0
			for len(kl.ch) > 0 {
				<-kl.ch
				fresh++
			}
			if resp.StatusCode != 200 || string(b) != want || fresh != 1 {
				t.Errorf("%s, parked conn %q: %d %q after %d fresh dials (want 200 %q, 1)", proto, kill, resp.StatusCode, b, fresh, want)
			}
		}
	}
}

// A request whose body px has begun to read is not sent again, even when the
// read gave no bytes: the transport sends the head before it reads the body,
// so the server may be acting on it. Here nothing fails upstream: a POST's
// chunked body is malformed from its first byte.
func TestFixBodyBegunNoResend(t *testing.T) {
	px, pool := inProxy(t)
	var mu sync.Mutex
	conns := 0
	addr := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		mu.Lock()
		conns++ // before the TLS handshake, so before px can use the conn
		mu.Unlock()
		for {
			if _, err := readHead(br); err != nil {
				return
			}
		}
	})
	tc := inTunnel(t, px, pool, addr, []string{"http/1.1"})
	io.WriteString(tc, "POST /x HTTP/1.1\r\nHost: "+addr+"\r\nTransfer-Encoding: chunked\r\n\r\nZZ\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	mu.Lock()
	n := conns
	mu.Unlock()
	if resp.StatusCode != 502 || n != 1 {
		t.Errorf("POST with a body that fails at its first byte: %d, and px dialed the server %d times (want 502, 1)", resp.StatusCode, n)
	}
}

func deadAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	return ln.Addr().String()
}

// A failed dial answers 502s: h1 with Connection: close, h2-only clients over
// h2, and a host that comes back is reached in the same tunnel (#10). A
// client waiting on Expect gets the 502, not a 100.
func TestFixDeadHost(t *testing.T) {
	px, pool := inProxy(t)
	dead := deadAddr(t)
	tc := inTunnel(t, px, pool, dead, []string{"h2", "http/1.1"})
	io.WriteString(tc, "GET /x HTTP/1.1\r\nHost: "+dead+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 502 || !resp.Close || !strings.Contains(string(b), "refused") {
		t.Errorf("h1, dead host: %d close=%v %q", resp.StatusCode, resp.Close, b)
	}

	tc = inTunnel(t, px, pool, dead, []string{"http/1.1"})
	br := bufio.NewReader(tc)
	io.WriteString(tc, "POST /x HTTP/1.1\r\nHost: "+dead+"\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n")
	if l := readLine(t, tc, br, 5*time.Second); !strings.Contains(l, " 502 ") {
		t.Errorf("Expect to a dead host: %q", l)
	}

	tc = inTunnel(t, px, pool, dead, []string{"h2"})
	if p := tc.ConnectionState().NegotiatedProtocol; p != "h2" {
		t.Fatalf("h2-only client to a dead host got %q", p)
	}
	cc := h2Over(t, tc)
	get := func() (int, string) {
		req, _ := http.NewRequest("GET", "https://"+dead+"/h2", nil)
		resp, err := cc.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	if code, b := get(); code != 502 || !strings.Contains(b, "refused") {
		t.Errorf("h2, dead host: %d %q", code, b)
	}
	ln, err := net.Listen("tcp", dead)
	if err != nil {
		t.Skip(err)
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "back "+r.Proto) }))
	s.Listener.Close()
	s.Listener = ln
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	time.Sleep(1100 * time.Millisecond)
	if code, b := get(); code != 200 || b != "back HTTP/2.0" {
		t.Errorf("h2, host back, same tunnel: %d %q", code, b)
	}
}

// Without credentials, a client that sends its whole body before reading,
// as Python's requests does, reads the 407 instead of a reset (#20).
func TestFix407BeforeBody(t *testing.T) {
	px, _ := inProxy(t)
	body := bytes.Repeat([]byte("a"), 16<<20)
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", px)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "POST http://example.invalid/up HTTP/1.1\r\nHost: example.invalid\r\nContent-Length: %d\r\n\r\n", len(body))
		_, werr := c.Write(body)
		b, err := io.ReadAll(c)
		c.Close()
		if werr != nil || err != nil || !bytes.HasPrefix(b, []byte("HTTP/1.1 407 ")) {
			t.Errorf("try %d: write %v, read %q %v", i, werr, b[:min(len(b), 40)], err)
		}
	}
}

// The dial refusal states the rule (#minor).
func TestFixDialRefusal(t *testing.T) {
	p := newProxy(0, nil, nil)
	for _, h := range []string{"127.0.0.2", "169.254.169.254"} {
		_, err := p.dial(context.Background(), net.JoinHostPort(h, "80"), h)
		if err == nil || !strings.Contains(err.Error(), "reached only as localhost, 127.0.0.1 or ::1") {
			t.Errorf("%s: %v", h, err)
		}
	}
}

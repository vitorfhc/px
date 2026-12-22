package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// deadConn fails every write with EPIPE once dead is set, and its reads
// never wake: a socket the system dropped on a network change (issue #1).
type deadConn struct {
	net.Conn
	dead *atomic.Bool
}

func (c *deadConn) Write(b []byte) (int, error) {
	if c.dead.Load() {
		return 0, &net.OpError{Op: "write", Net: "tcp", Source: c.LocalAddr(), Addr: c.RemoteAddr(),
			Err: os.NewSyscallError("write", syscall.EPIPE)}
	}
	return c.Conn.Write(b)
}

// deadNet dials h2 upstream conns that all go dead on change. Its first
// stillborn conns are dead as the transport gets them, as the handshake's
// conn is when it died waiting for the tunnel's first request.
type deadNet struct {
	mu        sync.Mutex
	flags     []*atomic.Bool
	stillborn int
}

func (n *deadNet) transport(t *testing.T) *http.Transport {
	var protos http.Protocols
	protos.SetHTTP2(true)
	tr := &http.Transport{Proxy: nil, DisableCompression: true, Protocols: &protos,
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			dead := &atomic.Bool{}
			n.mu.Lock()
			stillborn := len(n.flags) < n.stillborn
			n.flags = append(n.flags, dead)
			n.mu.Unlock()
			uc := tls.Client(&deadConn{raw, dead}, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
			err = uc.HandshakeContext(ctx)
			dead.Store(stillborn)
			return uc, err
		}}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

func (n *deadNet) change() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, f := range n.flags {
		f.Store(true)
	}
}

func (n *deadNet) dials() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.flags)
}

// tunnelTo gives a px target in a new PX_HOME and returns a func that sends
// one request through forward to addr over tr.
func tunnelTo(t *testing.T, addr string, tr http.RoundTripper) func(method, path, body string) *httptest.ResponseRecorder {
	send, _ := tunnelRec(t, addr, tr)
	return send
}

// tunnelRec is tunnelTo, with a func that returns the last request's row and
// the request body px recorded for it.
func tunnelRec(t *testing.T, addr string, tr http.RoundTripper) (func(method, path, body string) *httptest.ResponseRecorder, func() (*row, string)) {
	t.Setenv("PX_HOME", t.TempDir())
	if err := setupTarget(flag.NewFlagSet("target", flag.ContinueOnError))([]string{"add", "t"}); err != nil {
		t.Fatal(err)
	}
	rg := newRegistry(true)
	t.Cleanup(rg.closeAll)
	tg, err := rg.get("t")
	if err != nil {
		t.Fatal(err)
	}
	host, port := splitHostPort(addr, 443)
	p := newProxy(0, nil, rg)
	tn := &tunnel{tg: tg, label: "l", scheme: "https", host: host, port: port, tr: tr}
	return func(method, path, body string) *httptest.ResponseRecorder {
			var rb io.Reader
			if body != "" {
				rb = strings.NewReader(body)
			}
			w := httptest.NewRecorder()
			p.forward(w, httptest.NewRequest(method, path, rb), tn)
			return w
		}, func() (*row, string) {
			t.Helper()
			tg.w.commit()
			var id int64
			if err := tg.db.QueryRow("SELECT max(id) FROM requests").Scan(&id); err != nil {
				t.Fatal(err)
			}
			r, err := getRow(tg.db, id)
			if err != nil {
				t.Fatal(err)
			}
			if r.reqHash == "" {
				return r, ""
			}
			rc, err := openBody(tg.dir, r.reqHash)
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			b, _ := io.ReadAll(rc)
			return r, string(b)
		}
}

// Pooled h2 conns that died with the network cost a bodyless request
// retries until a fresh conn, not a 502. A request with a body is never resent.
func TestDeadPooledConn(t *testing.T) {
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/slow" {
			arrived <- struct{}{}
			<-release
		}
		io.WriteString(w, "ok "+r.Proto)
	}))
	up.EnableHTTP2 = true
	up.Config.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: 1} // a second request at once needs a second conn
	up.StartTLS()
	t.Cleanup(up.Close)
	var n deadNet
	send := tunnelTo(t, strings.TrimPrefix(up.URL, "https://"), n.transport(t))
	ok := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != 200 || w.Body.String() != "ok HTTP/2.0" {
			t.Fatalf("%s: %d %q", what, w.Code, w.Body)
		}
	}

	ok("before", send("GET", "/x", ""))
	n.change()
	ok("GET after network change", send("GET", "/x", ""))
	if d := n.dials(); d != 2 {
		t.Fatalf("dials %d, want 2", d)
	}

	// Two conns in the pool, both dead after the change.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := send("GET", "/slow", ""); w.Code != 200 {
				t.Errorf("slow: %d %q", w.Code, w.Body)
			}
		}()
		<-arrived
	}
	close(release)
	wg.Wait()
	if d := n.dials(); d != 3 {
		t.Fatalf("dials %d, want 3: the second slow request had its own conn", d)
	}
	n.change()
	ok("GET with two dead conns", send("GET", "/x", ""))
	if d := n.dials(); d != 4 {
		t.Errorf("dials %d, want 4", d)
	}

	n.change()
	if w := send("POST", "/x", "a=1"); w.Code != 502 || !strings.Contains(w.Body.String(), "broken pipe") {
		t.Fatalf("POST after network change: %d %q", w.Code, w.Body)
	}
	if d := n.dials(); d != 4 {
		t.Errorf("POST was resent: dials %d, want 4", d)
	}
}

// A bodyless POST the server already has is not resent when a later write on
// its conn fails: here the read loop's PING ack, after the server has the
// request's HEADERS.
func TestNoResendOnceWritten(t *testing.T) {
	var n deadNet
	tr := n.transport(t)
	var headers atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	send := tunnelTo(t, ln.Addr().String(), tr)
	ca, err := loadCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.leaf("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	frame := func(typ byte, payload []byte) []byte {
		return append([]byte{0, 0, byte(len(payload)), typ, 0, 0, 0, 0, 0}, payload...)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*cert}, NextProtos: []string{"h2"}})
				br := bufio.NewReader(tc)
				if _, err := io.ReadFull(br, make([]byte, 24)); err != nil { // client preface
					return
				}
				tc.Write(frame(0x4, nil)) // SETTINGS
				for {
					var h [9]byte
					if _, err := io.ReadFull(br, h[:]); err != nil {
						return
					}
					if _, err := io.CopyN(io.Discard, br, int64(h[0])<<16|int64(h[1])<<8|int64(h[2])); err != nil {
						return
					}
					if h[3] == 0x1 { // HEADERS: the server has the request
						headers.Add(1)
						n.change()
						tc.Write(frame(0x6, make([]byte, 8))) // PING, whose ack now fails
					}
				}
			}()
		}
	}()

	w := send("POST", "/x", "")
	if w.Code != 502 || !strings.Contains(w.Body.String(), "broken pipe") {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	if h := headers.Load(); h != 1 {
		t.Errorf("server got the POST %d times, want 1", h)
	}
}

// A request with a body goes again when no try got a conn: the handshake's h2
// conn died waiting for the tunnel's first request, so the preface failed to
// write and nothing of the request was sent (`px: write ...: broken pipe`).
// The server gets the body once and whole, and so does the record. Once is
// all: a second dead conn is a 502 that says how often px tried.
func TestNoConnResend(t *testing.T) {
	var mu sync.Mutex
	var got []string
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+string(b))
		mu.Unlock()
		io.WriteString(w, "ok")
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	t.Cleanup(up.Close)
	addr := strings.TrimPrefix(up.URL, "https://")
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}

	body := strings.Repeat("x", 300<<10) // more than one read
	nw := &deadNet{stillborn: 1}
	send, last := tunnelRec(t, addr, nw.transport(t))
	w := send("POST", "/x", body)
	if s := seen(); w.Code != 200 || len(s) != 1 || s[0] != "POST "+body || nw.dials() != 2 {
		t.Errorf("POST with a body, the first conn dead: %d %q, the server saw it %d times, %d dials (want 200, once, 2)",
			w.Code, strings.TrimSpace(w.Body.String()), len(s), nw.dials())
	}
	if r, rec := last(); r.state != "done" || r.reqLen != int64(len(body)) || rec != body {
		t.Errorf("its row: state %s, %d bytes of body recorded (want done, %d)", r.state, len(rec), len(body))
	}

	nw = &deadNet{stillborn: 2}
	send, last = tunnelRec(t, addr, nw.transport(t))
	w = send("POST", "/x", "a=1")
	want := "broken pipe (tried 2 times)\n"
	if s := seen(); w.Code != 502 || !strings.HasSuffix(w.Body.String(), want) || strings.Contains(w.Body.String(), version) ||
		len(s) != 1 || nw.dials() != 2 {
		t.Errorf("POST with a body, two conns dead: %d %q, the server saw %d requests, %d dials (want 502 ending in %q, 1, 2)",
			w.Code, w.Body.String(), len(s), nw.dials(), want)
	}
	if r, rec := last(); r.state != "error" || rec != "a=1" {
		t.Errorf("its row: state %s, body %q (want error, a=1)", r.state, rec)
	}
}

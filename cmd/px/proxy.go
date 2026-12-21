package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type proxy struct {
	port  int
	ca    *authority
	rg    *registry
	plain *http.Transport
	srv   *http.Server
	inner *chanListener
	conns sync.Map // net.Conn pushed to inner -> *tunnel

	mu      sync.Mutex
	flights map[flight]time.Time
	stopped bool
}

// flight is a request in progress; ids repeat across targets' stores.
type flight struct {
	tg *target
	id int64
}

// tunnel is what a CONNECT (or one plain proxy request) knows: the px target
// and label its client sent, and the server it goes to.
type tunnel struct {
	tg      *target
	label   string
	scheme  string
	host    string
	port    int
	tr      http.RoundTripper
	dialErr error

	mu    sync.Mutex
	first net.Conn // the upstream conn from the handshake, used once
}

func (t *tunnel) takeFirst() net.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.first
	t.first = nil
	return c
}

func (t *tunnel) close() {
	if c := t.takeFirst(); c != nil {
		c.Close()
	}
	if tr, ok := t.tr.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

type tunnelKey struct{}

var allSuites = func() []uint16 {
	var ids []uint16
	for _, s := range tls.CipherSuites() {
		ids = append(ids, s.ID)
	}
	for _, s := range tls.InsecureCipherSuites() {
		ids = append(ids, s.ID)
	}
	return ids
}()

func newProxy(port int, ca *authority, rg *registry) *proxy {
	p := &proxy{port: port, ca: ca, rg: rg,
		inner:   &chanListener{ch: make(chan net.Conn), done: make(chan struct{})},
		flights: map[flight]time.Time{}}
	p.plain = &http.Transport{
		Proxy:               nil,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 64,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, CipherSuites: allSuites},
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			h, _, _ := net.SplitHostPort(addr)
			return p.dial(ctx, addr, h)
		},
	}
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetHTTP2(true)
	p.srv = &http.Server{
		Handler:   p,
		Protocols: &protos,
		ErrorLog:  log.New(io.Discard, "", 0),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if t, ok := p.conns.Load(c); ok {
				return context.WithValue(ctx, tunnelKey{}, t)
			}
			return ctx
		},
		ConnState: func(c net.Conn, s http.ConnState) {
			if s == http.StateClosed || s == http.StateHijacked {
				if t, ok := p.conns.LoadAndDelete(c); ok {
					t.(*tunnel).close()
				}
			}
		},
	}
	return p
}

// serve answers on ln and on the conns CONNECT tunnels hand over.
func (p *proxy) serve(ln net.Listener) {
	go p.srv.Serve(p.inner)
	go p.srv.Serve(ln)
}

// stop closes the listeners and ends requests in flight as aborted. Their
// part files stay for the next start's recovery, so stopping stays fast.
func (p *proxy) stop() {
	p.srv.Close()
	p.mu.Lock()
	p.stopped = true
	now := time.Now()
	for f, start := range p.flights {
		f.tg.w.finish(row{id: f.id, end: now.UnixMilli(), dur: now.Sub(start).Milliseconds(), state: "aborted"}, "", nil)
	}
	p.mu.Unlock()
}

type chanListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// bufConn reads through the bufio.Reader a hijack returned.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(b []byte) (int, error) { return c.r.Read(b) }

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if t, _ := r.Context().Value(tunnelKey{}).(*tunnel); t != nil {
		p.forward(w, r, t)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	if !r.URL.IsAbs() {
		p.direct(w, r)
		return
	}
	tg, label, ok := p.auth(w, r)
	if !ok {
		return
	}
	def := 80
	if r.URL.Scheme == "https" {
		def = 443
	}
	host, port := splitHostPort(r.URL.Host, def)
	p.forward(w, r, &tunnel{tg: tg, label: label, scheme: r.URL.Scheme, host: host, port: port, tr: p.plain})
}

// direct answers requests to px's own port: GET / says this is px, and
// which targets it has.
func (p *proxy) direct(w http.ResponseWriter, r *http.Request) {
	port := strconv.Itoa(p.port)
	if r.Host != "127.0.0.1:"+port && r.Host != "localhost:"+port {
		http.Error(w, "px: this is a proxy; send absolute-form requests or CONNECT", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/" {
		http.Error(w, "px: only GET / is answered here", http.StatusBadRequest)
		return
	}
	names := targetNames(listTargets())
	if names == nil {
		names = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Px      string   `json:"px"`
		Port    int      `json:"port"`
		Pid     int      `json:"pid"`
		Targets []string `json:"targets"`
	}{version, p.port, os.Getpid(), names})
}

var labelRE = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)

// auth reads target:label from Proxy-Authorization (the target as the
// username, the label as the password), or answers 407 with a hint.
func (p *proxy) auth(w http.ResponseWriter, r *http.Request) (*target, string, bool) {
	hint := fmt.Sprintf(`px needs TARGET:LABEL as proxy credentials: curl -x http://acme:me@127.0.0.1:%d ... or eval "$(px env -t acme --label me)"`, p.port)
	code := http.StatusProxyAuthRequired
	a := r.Header.Get("Proxy-Authorization")
	if len(a) > 6 && strings.EqualFold(a[:6], "basic ") {
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(a[6:])); err == nil {
			name, label, _ := strings.Cut(string(b), ":")
			tg, err := p.rg.get(name)
			switch {
			case errors.Is(err, errNoTarget):
				hint = fmt.Sprintf("px has no target %s: px target add %s", name, name)
				if d := diskName(name); d != "" && d != name {
					hint = fmt.Sprintf("px has no target %s, but %s: names differ in case only", name, d)
				}
				if checkName(name) != nil {
					hint = fmt.Sprintf("bad target %q: the proxy username is the target, 1-64 of [A-Za-z0-9._-]", name)
				}
			case err != nil:
				log.Printf("target %s: %v", name, err)
				hint, code = fmt.Sprintf("px can't open target %s: %v", name, err), http.StatusBadGateway
			case !labelRE.MatchString(label):
				hint = fmt.Sprintf("bad label %q: the proxy password is the label, 1-64 of [A-Za-z0-9._+-]", label)
			default:
				return tg, label, true
			}
		}
	}
	hint = strings.NewReplacer("\r", " ", "\n", " ").Replace(hint)
	body := hint + "\nThe proxy username is the target (px target add NAME), the password the label (1-64 of [A-Za-z0-9._+-]).\n"
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, "", false
	}
	defer conn.Close()
	auth := ""
	if code == http.StatusProxyAuthRequired {
		auth = "Proxy-Authenticate: Basic realm=\"px\"\r\n"
	}
	fmt.Fprintf(brw, "HTTP/1.1 %d %s\r\n%sContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", code, hint, auth, len(body), body)
	brw.Flush()
	return nil, "", false
}

// connect answers 200, then peeks: a TLS ClientHello means MITM, anything
// else is plain HTTP inside the tunnel.
func (p *proxy) connect(w http.ResponseWriter, r *http.Request) {
	tg, label, ok := p.auth(w, r)
	if !ok {
		return
	}
	host, port := splitHostPort(r.Host, 443)
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		conn.Close()
		return
	}
	conn.SetReadDeadline(time.Now().Add(time.Minute))
	b, err := brw.Reader.Peek(1)
	conn.SetReadDeadline(time.Time{})
	if err != nil {
		conn.Close()
		return
	}
	t := &tunnel{tg: tg, label: label, host: host, port: port}
	var c net.Conn = &bufConn{conn, brw.Reader}
	if b[0] == 0x16 {
		t.scheme = "https"
		tc := tls.Server(c, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			return p.mitm(t, h)
		}})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := tc.HandshakeContext(ctx)
		cancel()
		if err != nil {
			t.close()
			conn.Close()
			return
		}
		c = tc
	} else {
		t.scheme, t.tr = "http", p.plain
	}
	p.conns.Store(c, t)
	if !p.inner.push(c) {
		p.conns.Delete(c)
		t.close()
		c.Close()
	}
}

// mitm dials the server first, offering the client's ALPN list and SNI, and
// answers the client with the protocol the server chose.
func (p *proxy) mitm(t *tunnel, h *tls.ClientHelloInfo) (*tls.Config, error) {
	sni := h.ServerName
	name := sni
	if name == "" {
		name = t.host
	}
	cert, err := p.ca.leaf(name)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{*cert}}
	ctx, cancel := context.WithTimeout(h.Context(), 10*time.Second)
	defer cancel()
	uc, err := p.dialTLS(ctx, net.JoinHostPort(t.host, strconv.Itoa(t.port)), t.host, sni, h.SupportedProtos)
	if err != nil {
		// Finish as http/1.1 and answer each request with a 502, so dead hosts stay in history.
		t.dialErr = err
		cfg.NextProtos = []string{"http/1.1"}
		return cfg, nil
	}
	chosen := uc.ConnectionState().NegotiatedProtocol
	t.first = uc
	t.tr = p.tunnelTransport(t, sni, chosen)
	if chosen != "" {
		cfg.NextProtos = []string{chosen}
	}
	return cfg, nil
}

// tunnelTransport survives Connection: close and GOAWAY by dialing fresh,
// offering only the protocol the server chose.
func (p *proxy) tunnelTransport(t *tunnel, sni, chosen string) *http.Transport {
	var next []string
	if chosen != "" {
		next = []string{chosen}
	}
	var protos http.Protocols
	if chosen == "h2" {
		protos.SetHTTP2(true)
	} else {
		protos.SetHTTP1(true)
	}
	return &http.Transport{
		Proxy:               nil,
		DisableCompression:  true,
		Protocols:           &protos,
		MaxIdleConnsPerHost: 64,
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if c := t.takeFirst(); c != nil {
				return c, nil
			}
			return p.dialTLS(ctx, addr, t.host, sni, next)
		},
	}
}

func (p *proxy) dialTLS(ctx context.Context, addr, host, sni string, protos []string) (*tls.Conn, error) {
	raw, err := p.dial(ctx, addr, host)
	if err != nil {
		return nil, err
	}
	uc := tls.Client(raw, &tls.Config{ServerName: sni, NextProtos: protos, InsecureSkipVerify: true,
		MinVersion: tls.VersionTLS10, CipherSuites: allSuites})
	if err := uc.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return uc, nil
}

// dial refuses loopback and link-local addresses unless the requested host is
// literally local: behind a proxy Chrome lets px resolve names, so a hostile
// page could otherwise reach local services through DNS rebinding.
func (p *proxy) dial(ctx context.Context, addr, host string) (net.Conn, error) {
	local := host == "localhost" || host == "127.0.0.1" || host == "::1"
	d := net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		h, _, _ := net.SplitHostPort(address)
		ip := net.ParseIP(h)
		if !local && ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
			return fmt.Errorf("px refuses %s for host %s: loopback and link-local need the literal host", h, host)
		}
		return nil
	}}
	return d.DialContext(ctx, "tcp", addr)
}

func splitHostPort(hp string, def int) (string, int) {
	h, ps, err := net.SplitHostPort(hp)
	if err != nil {
		return strings.Trim(hp, "[]"), def
	}
	port, err := strconv.Atoi(ps)
	if err != nil {
		port = def
	}
	return h, port
}

// splitTarget splits a request target into its raw path and query, untouched.
func splitTarget(uri string) (path, query string, hasQuery bool) {
	if i := strings.Index(uri, "://"); i >= 0 && !strings.HasPrefix(uri, "/") {
		rest := uri[i+3:]
		j := strings.IndexAny(rest, "/?")
		if j < 0 {
			return "/", "", false
		}
		uri = rest[j:]
	}
	path, query, hasQuery = strings.Cut(uri, "?")
	if path == "" {
		path = "/"
	}
	return
}

// headerText serializes headers one per line, sorted, Host first.
func headerText(host string, h http.Header) string {
	var b strings.Builder
	if host != "" {
		b.WriteString("Host: " + host + "\n")
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range h[k] {
			b.WriteString(k + ": " + v + "\n")
		}
	}
	return b.String()
}

func (p *proxy) track(f flight, start time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flights[f] = start
	return !p.stopped
}

// untrack reports false once stop has already recorded the row as aborted.
func (p *proxy) untrack(f flight) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.flights, f)
	return !p.stopped
}

// teeBody copies the request body into its sink as the upstream reads it.
type teeBody struct {
	r    io.ReadCloser
	s    *sink
	once sync.Once
	done chan struct{}
}

func (t *teeBody) Read(b []byte) (int, error) {
	n, err := t.r.Read(b)
	t.s.write(b[:n])
	if err != nil {
		t.once.Do(func() { close(t.done) })
	}
	return n, err
}

func (t *teeBody) Close() error {
	t.once.Do(func() { close(t.done) })
	return t.r.Close()
}

func isSSE(ct string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/event-stream")
}

// forward sends one request upstream unchanged and streams the response back,
// recording both.
func (p *proxy) forward(w http.ResponseWriter, r *http.Request, t *tunnel) {
	start := time.Now()
	path, query, hasQuery := splitTarget(r.RequestURI)
	host := r.Host
	if host == "" {
		host = t.host
	}
	hdr := r.Header.Clone()
	for k := range hdr {
		if strings.HasPrefix(k, "Proxy-") {
			delete(hdr, k)
		}
	}
	proto := "h1"
	if r.ProtoMajor == 2 {
		proto = "h2"
	}
	// The row names the server px dials; a different Host header stays in the headers.
	rec := row{start: start.UnixMilli(), label: t.label, proto: proto, scheme: t.scheme, host: strings.ToLower(t.host),
		port: t.port, method: r.Method, path: path, query: query}
	tg := t.tg
	id := tg.w.begin(&rec, headerText(host, hdr))
	p.track(flight{tg, id}, start)
	rec.state = "done"

	reqSink := &sink{path: tg.tmp(id, ".req.part")}
	respSink := &sink{path: tg.tmp(id, ".part")}
	var tee *teeBody
	end := func(times string) {
		if tee != nil {
			select {
			case <-tee.done:
			case <-time.After(time.Second):
			}
		}
		rec.reqHash, rec.reqLen = reqSink.store(tg.dir)
		rec.respHash, rec.respLen = respSink.store(tg.dir)
		now := time.Now()
		rec.end, rec.dur = now.UnixMilli(), now.Sub(start).Milliseconds()
		if !p.untrack(flight{tg, id}) {
			return
		}
		parts := []string{reqSink.path, respSink.path}
		tg.w.finish(rec, times, func() {
			for _, f := range parts {
				removeQuiet(f)
			}
		})
	}
	fail := func(err error) {
		if r.Context().Err() != nil {
			rec.state = "aborted"
		} else {
			rec.state, rec.err = "error", err.Error()
			msg := "px: " + err.Error() + "\n"
			tg.w.respond(id, http.StatusBadGateway, "Content-Type: text/plain; charset=utf-8\n", time.Since(start).Milliseconds(), "text/plain; charset=utf-8", "", "http")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, msg)
		}
		end("")
	}
	if t.dialErr != nil {
		fail(t.dialErr)
		return
	}

	rc := http.NewResponseController(w)
	if r.ProtoMajor == 1 {
		rc.EnableFullDuplex()
	}
	var body io.ReadCloser = http.NoBody
	if r.ContentLength != 0 {
		tee = &teeBody{r: r.Body, s: reqSink, done: make(chan struct{})}
		body = tee
	}
	authority := net.JoinHostPort(t.host, strconv.Itoa(t.port))
	u := &url.URL{Scheme: t.scheme, Host: authority, Opaque: path, RawQuery: query, ForceQuery: hasQuery && query == ""}
	if strings.HasPrefix(path, "//") {
		u.Opaque = "//" + host + path // a bare "//x" would read as an authority
	}
	// h2 reports a request written once its frames are flushed; h1 reports it
	// before the flush, so only h2's report proves the server has it.
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) { wrote.Store(i.Err == nil) }}
	out := (&http.Request{Method: r.Method, URL: u, Header: hdr, Host: host, Body: body, ContentLength: r.ContentLength,
		Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor}).WithContext(httptrace.WithClientTrace(r.Context(), trace))
	if _, ok := hdr["User-Agent"]; !ok {
		hdr["User-Agent"] = nil // keeps Go from adding its own
	}
	resp, err := t.tr.RoundTrip(out)
	// After a network change pooled conns can be dead while Go still holds
	// them, and its h2 client doesn't retry the failed write. Resend a
	// bodyless request if it is idempotent or was never written. Each failure
	// closes its conn and the next pooled one may be dead too, so try a few.
	idempotent := r.Method == "GET" || r.Method == "HEAD" || r.Method == "OPTIONS" || r.Method == "TRACE"
	var oe *net.OpError
	for i := 0; i < 6 && err != nil && body == http.NoBody && errors.As(err, &oe) && oe.Op == "write" &&
		(idempotent || !wrote.Load()); i++ {
		resp, err = t.tr.RoundTrip(out)
	}
	if err != nil {
		fail(err)
		return
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	kind := "http"
	if isSSE(ct) {
		kind = "sse"
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		kind = "ws"
	}
	rec.status, rec.ctype, rec.cenc = resp.StatusCode, ct, resp.Header.Get("Content-Encoding")
	tg.w.respond(id, resp.StatusCode, headerText("", resp.Header), time.Since(start).Milliseconds(), ct, rec.cenc, kind)
	if kind == "ws" {
		p.relay(w, r, tg, resp, &rec, start, end)
		return
	}
	h := w.Header()
	for k, v := range resp.Header {
		h[k] = v
	}
	for _, k := range []string{"Content-Type", "Date"} {
		if _, ok := resp.Header[k]; !ok {
			h[k] = nil // keeps Go from adding them
		}
	}
	w.WriteHeader(resp.StatusCode)
	werr := rc.Flush()

	var times strings.Builder
	var off int64
	buf := make([]byte, 32<<10)
	var rerr error
	for werr == nil {
		var n int
		n, rerr = resp.Body.Read(buf)
		if n > 0 {
			if _, werr = w.Write(buf[:n]); werr == nil {
				werr = rc.Flush()
			}
			respSink.write(buf[:n])
			off += int64(n)
			if kind == "sse" {
				fmt.Fprintf(&times, "%d:%d,", off, time.Since(start).Milliseconds())
			}
		}
		if rerr != nil {
			break
		}
	}
	for k, vv := range resp.Trailer {
		for _, v := range vv {
			h.Add(http.TrailerPrefix+k, v)
		}
	}
	if raw := headerText("", resp.Trailer); raw != "" {
		tg.w.trailers(id, raw)
	}
	// An h2 stream with a Content-Length may close, and cancel the context,
	// as soon as its last byte is written, so a full copy is done regardless.
	switch {
	case werr == nil && rerr == io.EOF:
	case werr != nil || r.Context().Err() != nil:
		rec.state = "aborted"
	default:
		rec.state, rec.err = "error", rerr.Error()
	}
	end(times.String())
	if rec.state == "done" {
		tg.mirrorJob(&rec, r.Header.Get("Sec-Fetch-Dest"))
	}
}

func removeQuiet(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("remove %s: %v", path, err)
	}
}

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
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"slices"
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
	proxied bool // one absolute-form request to px itself, not a tunnel
	tr      http.RoundTripper
	re      *redial // set when the handshake's dial failed

	mu     sync.Mutex
	first  net.Conn // the upstream conn from the handshake, used once
	orig   net.Conn // first, kept to know it again
	closed bool
}

// redial is a tunnel whose handshake dial failed. Each request dials again,
// so a host that comes back is reached in the same tunnel; a failure under a
// second old is shared, so requests at once to a dead host cost one dial.
type redial struct {
	sni  string
	next []string // offered to the server: the protocol the client got
	h2   bool

	mu  sync.Mutex // held while dialing
	err error
	at  time.Time
}

func (t *tunnel) takeFirst() net.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.first
	t.first = nil
	return c
}

// expireFirst closes the handshake's conn if no request has taken it after
// parkFor; the first request then dials anew. Nothing reads the conn while it
// waits, so px can't tell when it dies: the server's idle close, a network
// change.
func (t *tunnel) expireFirst() {
	time.AfterFunc(parkFor, func() {
		if c := t.takeFirst(); c != nil {
			c.Close()
		}
	})
}

func (t *tunnel) isFirst(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return c != nil && c == t.orig
}

func (t *tunnel) close() {
	t.mu.Lock()
	c, tr := t.first, t.tr
	t.first, t.closed = nil, true
	t.mu.Unlock()
	if c != nil {
		c.Close()
	}
	if tr, ok := tr.(*http.Transport); ok {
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
		Proxy:                 nil,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       idleFor,
		ExpectContinueTimeout: expectWait,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, CipherSuites: allSuites},
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			h, _, _ := net.SplitHostPort(addr)
			return p.dial(ctx, addr, h)
		},
	}
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetHTTP2(true)
	p.srv = &http.Server{
		Handler:                      p,
		Protocols:                    &protos,
		DisableGeneralOptionsHandler: true, // OPTIONS * goes upstream like any request
		ErrorLog:                     log.New(io.Discard, "", 0),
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
	p.forward(w, r, &tunnel{tg: tg, label: label, scheme: r.URL.Scheme, host: host, port: port, proxied: true, tr: p.plain})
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
	if brw.Flush() != nil {
		return nil, "", false
	}
	// Closing with the request body unread sends a reset, which can reach the
	// client before the hint: end the write side, then read what still comes.
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	io.CopyN(io.Discard, brw, 64<<20)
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
		// Finish the handshake and answer with 502s, so dead hosts stay in
		// history: as http/1.1, or h2 for a client that offers only h2.
		proto := "http/1.1"
		if !slices.Contains(h.SupportedProtos, proto) && slices.Contains(h.SupportedProtos, "h2") {
			proto = "h2"
		}
		t.re = &redial{sni: sni, h2: proto == "h2", err: err, at: time.Now()}
		if len(h.SupportedProtos) > 0 {
			t.re.next = []string{proto}
		}
		cfg.NextProtos = []string{proto}
		return cfg, nil
	}
	chosen := uc.ConnectionState().NegotiatedProtocol
	t.first, t.orig = uc, uc
	t.tr = p.tunnelTransport(t, sni, chosen)
	t.expireFirst()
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
		Proxy:                 nil,
		DisableCompression:    true,
		Protocols:             &protos,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       idleFor,
		ExpectContinueTimeout: expectWait,
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if c := t.takeFirst(); c != nil {
				if chosen == "h2" || !closedIdle(c) {
					return c, nil
				}
				c.Close() // the server closed it while the client was idle: dial anew
			}
			return p.dialTLS(ctx, addr, t.host, sni, next)
		},
	}
}

// idleFor is how long an upstream conn may sit idle. Closing a tunnel closes
// only the conns idle by then: one with an h2 stream still open goes here.
var idleFor = 90 * time.Second

// parkFor is how long the handshake's upstream conn waits for the tunnel's
// first request. A client that takes longer (Chrome's preconnects) costs one
// more dial; a conn that died while it waited would cost the request.
var parkFor = 2 * time.Second

// closedIdle reports whether the server has closed an h1 conn that sat idle
// since the handshake: a read that would block means it is open. Only for
// h1, where a server sends nothing before a request (h2 sends SETTINGS);
// crypto/tls handles a TLS 1.3 session ticket inside Read, and a read timeout
// leaves the conn usable.
func closedIdle(c net.Conn) bool {
	c.SetReadDeadline(time.Now().Add(time.Millisecond))
	var b [1]byte
	n, err := c.Read(b[:])
	c.SetReadDeadline(time.Time{})
	var ne net.Error
	return n > 0 || !errors.As(err, &ne) || !ne.Timeout()
}

// redial returns the transport of a tunnel whose handshake dial failed,
// dialing again unless the last try failed under a second ago.
func (p *proxy) redial(t *tunnel) (http.RoundTripper, error) {
	re := t.re
	re.mu.Lock()
	defer re.mu.Unlock()
	t.mu.Lock()
	tr := t.tr
	t.mu.Unlock()
	if tr != nil {
		return tr, nil
	}
	if time.Since(re.at) < time.Second {
		return nil, re.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	uc, err := p.dialTLS(ctx, net.JoinHostPort(t.host, strconv.Itoa(t.port)), t.host, re.sni, re.next)
	if err == nil && re.h2 && uc.ConnectionState().NegotiatedProtocol != "h2" {
		uc.Close()
		err = errors.New("the server doesn't offer h2, the client's protocol")
	}
	if err != nil {
		re.err, re.at = err, time.Now()
		return nil, err
	}
	tr = p.tunnelTransport(t, re.sni, uc.ConnectionState().NegotiatedProtocol)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		uc.Close()
		return nil, errors.New("the client closed the tunnel")
	}
	t.first, t.orig, t.tr = uc, uc, tr
	t.expireFirst()
	return tr, nil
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
		ip, err := netip.ParseAddr(h) // takes a zone, as in fe80::1%lo0
		ip = ip.Unmap()
		if !local && (err != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
			return fmt.Errorf("px refuses %s for host %s: loopback, link-local and unspecified addresses are reached only as localhost, 127.0.0.1 or ::1", h, host)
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
// Its Close leaves the client's body open (Go's server closes that), so px
// can still resend the request or read the rest into the record.
type teeBody struct {
	r       io.Reader
	s       *sink
	gate    func() error // run before the first read
	mu      sync.Mutex   // held while reading
	n       int64
	began   bool // a read of r has started: the request's head may be sent
	stopped atomic.Bool
	once    sync.Once
	done    chan struct{}
}

var errTaken = errors.New("px took the request body back")

func (t *teeBody) Read(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped.Load() {
		t.Close()
		return 0, errTaken
	}
	if g := t.gate; g != nil {
		t.gate = nil
		if err := g(); err != nil {
			t.stopped.Store(true)
			t.Close()
			return 0, err
		}
	}
	t.began = true
	n, err := t.r.Read(b)
	t.n += int64(n)
	t.s.write(b[:n])
	if err != nil {
		t.Close()
	}
	return n, err
}

func (t *teeBody) Close() error {
	t.once.Do(func() { close(t.done) })
	return nil
}

// stop keeps the transport from reading on. Unless a read is in progress, it
// returns holding the lock, with the bytes read so far; the caller unlocks.
func (t *teeBody) stop() (int64, bool) {
	t.stopped.Store(true)
	if !t.mu.TryLock() {
		return 0, false
	}
	return t.n, true
}

// sinkWriter writes into a sink.
type sinkWriter struct{ s *sink }

func (w sinkWriter) Write(b []byte) (int, error) {
	w.s.write(b)
	return len(b), nil
}

const expectWait = time.Second // ExpectContinueTimeout

var errNoContinue = errors.New("px: the server answered without 100 Continue")

func isSSE(ct string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/event-stream")
}

// forward sends one request upstream unchanged and streams the response back,
// recording both.
func (p *proxy) forward(w http.ResponseWriter, r *http.Request, t *tunnel) {
	start := time.Now()
	path, query, hasQuery := splitTarget(r.RequestURI)
	authority := net.JoinHostPort(t.host, strconv.Itoa(t.port))
	host := r.Host
	if host == "" {
		host = authority // HTTP/1.0 without Host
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
	rc := http.NewResponseController(w)

	// Go's server sends 100 Continue as soon as the body is read (on h2 it
	// also drops the Expect header), so for HTTP/1.1 px holds the body back
	// until the server's 100. mu guards this state and the 1xx writes to w,
	// which come from the transport's goroutines.
	expect := r.ProtoMajor == 1 && r.ProtoMinor >= 1 && strings.Contains(strings.ToLower(r.Header.Get("Expect")), "100-continue")
	var mu sync.Mutex
	var waited time.Time
	var got100, sent100, reading, final bool
	respDone := make(chan struct{})
	doneResp := sync.OnceFunc(func() { close(respDone) })
	// gate runs before the transport first reads an Expect body. Go's
	// transport also sends the body after a final response without 100
	// Continue, to keep its conn, but the client never agreed to send it:
	// that read fails, once the response is relayed.
	gate := func() error {
		mu.Lock()
		ok := got100 || time.Since(waited) >= expectWait
		reading = reading || ok
		mu.Unlock()
		if ok {
			return nil
		}
		<-respDone
		return errNoContinue
	}
	var tee *teeBody
	newBody := func() io.ReadCloser {
		if r.ContentLength == 0 {
			return http.NoBody
		}
		tee = &teeBody{r: r.Body, s: reqSink, done: make(chan struct{})}
		if expect {
			tee.gate = gate
		}
		return tee
	}
	body := newBody()
	sent := false // the transport had the body
	tries := 0    // RoundTrips so far

	end := func(times string) {
		doneResp()
		if tee != nil && sent {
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
	// rest reads what the upstream didn't take of the body into the record,
	// so a failed request keeps all the client sent: for 2 s and 64 MB at
	// most, so a slow or endless body can't hold back the 502. A client
	// still waiting for 100 Continue isn't asked for its body.
	rest := func() {
		if tee == nil {
			return
		}
		if sent {
			select {
			case <-tee.done: // the transport is done with it
			case <-time.After(time.Second):
			}
		}
		n, ok := tee.stop()
		if !ok {
			return
		}
		defer tee.mu.Unlock()
		tee.Close()
		mu.Lock()
		ask := expect && n == 0 && !sent100
		mu.Unlock()
		if ask {
			return
		}
		rc.SetReadDeadline(time.Now().Add(2 * time.Second))
		io.Copy(sinkWriter{reqSink}, io.LimitReader(r.Body, 64<<20))
		rc.SetReadDeadline(time.Time{})
	}
	fail := func(err error) {
		if r.Context().Err() != nil {
			rec.state = "aborted"
		} else {
			rest()
			rec.state, rec.err = "error", err.Error()
			h := w.Header()
			h.Set("Content-Type", "text/plain; charset=utf-8")
			tg.w.respond(id, http.StatusBadGateway, headerText("", h), time.Since(start).Milliseconds(), "text/plain; charset=utf-8", "", "http")
			w.WriteHeader(http.StatusBadGateway)
			// A page can read this body, so it doesn't name px's version.
			msg := "px: " + err.Error()
			if tries > 1 {
				msg += fmt.Sprintf(" (tried %d times)", tries)
			}
			io.WriteString(w, msg+"\n")
		}
		end("")
	}
	tr := t.tr
	if t.re != nil {
		var err error
		if tr, err = p.redial(t); err != nil {
			if r.ProtoMajor == 1 {
				w.Header().Set("Connection", "close") // the client's next try dials anew
			}
			fail(err)
			return
		}
	}

	if r.ProtoMajor == 1 {
		rc.EnableFullDuplex()
	}
	u := &url.URL{Scheme: t.scheme, Host: authority, Opaque: path, RawQuery: query, ForceQuery: hasQuery && query == ""}
	switch {
	case r.URL.IsAbs() && !t.proxied:
		// Absolute form in a tunnel goes on as received. Go's server has
		// already set Host from it, and dropped the Host header.
		u.Opaque, u.RawQuery, u.ForceQuery = r.RequestURI, "", false
	case strings.HasPrefix(path, "//"):
		// Opaque "//x" reads as an authority. Path and RawPath send "//x"
		// as-is when Go's escaping keeps it; anything else goes in absolute form.
		if dec, err := url.PathUnescape(path); err == nil && (&url.URL{Path: dec, RawPath: path}).EscapedPath() == path {
			u.Opaque, u.Path, u.RawPath = "", dec, path
		} else {
			u.Opaque = "//" + host + path
		}
	}
	// h2 reports a request written once its frames are flushed; h1 reports it
	// before the flush, so only h2's report proves the server has it.
	var wrote, onFirst, gotConn, gotByte atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) {
			gotConn.Store(true) // by any try
			onFirst.Store(t.isFirst(i.Conn))
		},
		GotFirstResponseByte: func() { gotByte.Store(true) },
		WroteRequest:         func(i httptrace.WroteRequestInfo) { wrote.Store(i.Err == nil) },
		Wait100Continue: func() {
			mu.Lock()
			waited = time.Now()
			mu.Unlock()
		},
		Got100Continue: func() {
			mu.Lock()
			defer mu.Unlock()
			got100 = true
			if expect && !reading && !final {
				// Before the body is read, so Go's server doesn't send its own.
				w.WriteHeader(http.StatusContinue)
				sent100 = true
			}
		},
		Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
			mu.Lock()
			defer mu.Unlock()
			// 100 goes above. No 1xx to an HTTP/1.0 client, nor while Go's
			// server may be writing its own 100 Continue.
			if code == http.StatusContinue || code == http.StatusSwitchingProtocols || final ||
				!r.ProtoAtLeast(1, 1) || expect && reading && !sent100 {
				return nil
			}
			wh := w.Header()
			for k, v := range h {
				wh[k] = v
			}
			w.WriteHeader(code)
			for k := range h {
				delete(wh, k)
			}
			return nil
		},
	}
	out := (&http.Request{Method: r.Method, URL: u, Header: hdr, Host: host, Body: body, ContentLength: r.ContentLength,
		Trailer: r.Trailer, Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor}).WithContext(httptrace.WithClientTrace(r.Context(), trace))
	if _, ok := hdr["User-Agent"]; !ok {
		hdr["User-Agent"] = nil // keeps Go from adding its own
	}
	sent, tries = true, 1
	resp, err := tr.RoundTrip(out)
	// resend sends the request once more, a body from its start.
	resend := func() {
		if tee != nil {
			out = out.WithContext(out.Context()) // the failed try may still hold the old one
			out.Body = newBody()
			body = out.Body
		}
		tries++
		resp, err = tr.RoundTrip(out)
	}
	idempotent := r.Method == "GET" || r.Method == "HEAD" || r.Method == "OPTIONS" || r.Method == "TRACE"
	// The handshake's conn may have sat idle until the server closed it, and
	// Go retries only on conns it reused: send once more, on a fresh conn, if
	// nothing came back and px still has the whole request. As Go does, only a
	// request that is idempotent or was never written: a server may have acted
	// on a POST before the conn broke. The transport sends the head before it
	// reads the body, so once a read has begun, even one that gave no bytes,
	// only an idempotent request goes again. (closedIdle catches most idle
	// closes before anything is written.)
	if err != nil && onFirst.Load() && !gotByte.Load() && (idempotent || !wrote.Load()) && r.Context().Err() == nil {
		unread := tee == nil
		if !unread {
			n, ok := tee.stop()
			if ok {
				unread = n == 0 && (idempotent || !tee.began)
				tee.mu.Unlock()
			}
		}
		if unread {
			resend()
		}
	}
	// After a network change pooled conns can be dead while Go still holds
	// them, and its h2 client doesn't retry the failed write. Resend a
	// bodyless request if it is idempotent or was never written. Each failure
	// closes its conn and the next pooled one may be dead too, so try a few.
	var oe *net.OpError
	for i := 0; i < 6 && err != nil && body == http.NoBody && errors.As(err, &oe) && oe.Op == "write" &&
		(idempotent || !wrote.Load()); i++ {
		resend()
	}
	// A body can't be replayed once a conn has had the request. But when no
	// try got a conn, none of it was sent: the handshake's h2 conn was dead
	// when the transport took it, and the preface failed to write. Send it
	// once more, then: that try dials anew, and a dial that fails is final.
	if err != nil && tee != nil && !gotConn.Load() && errors.As(err, &oe) && oe.Op == "write" && r.Context().Err() == nil {
		if _, ok := tee.stop(); ok {
			began := tee.began
			tee.mu.Unlock()
			if !began {
				resend()
			}
		}
	}
	mu.Lock()
	final = true // no 1xx after this
	mu.Unlock()
	if err != nil {
		fail(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 100 || resp.StatusCode > 999 { // WriteHeader panics on it
		fail(fmt.Errorf("the server answered with status %03d, which isn't valid HTTP", resp.StatusCode))
		return
	}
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
	switch rec.state {
	case "done":
		tg.mirrorJob(&rec, r.Header.Get("Sec-Fetch-Dest"))
	case "error":
		// The server broke off: end the client's body the same way. Returning
		// would end it cleanly, as if this were all of it.
		panic(http.ErrAbortHandler)
	}
}

func removeQuiet(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("remove %s: %v", path, err)
	}
}

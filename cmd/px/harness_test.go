//go:build e2e || load || chrome

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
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

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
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

// pxi is one px daemon under test, and the target its clients use.
type pxi struct {
	t    testing.TB
	home string
	name string
	port int
	ext  int // the control port; the first serve picks it, and later ones keep it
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

// startPx starts px in a new home with one target, t, whose name every
// client sends as the proxy username.
func startPx(t testing.TB, args ...string) *pxi {
	p := &pxi{t: t, home: newHome(t), name: "t", port: freePort(t)}
	p.pxOK("target", "add", p.name)
	p.serve(args...)
	return p
}

func (p *pxi) serve(args ...string) {
	p.t.Helper()
	p.log = &bytes.Buffer{}
	p.cmd = exec.Command(pxBin, append([]string{"serve", "--port", strconv.Itoa(p.port)}, args...)...)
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
			b, _ := os.ReadFile(filepath.Join(p.home, "px.json"))
			var cfg daemonCfg
			json.Unmarshal(b, &cfg)
			p.ext = cfg.ExtPort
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
	return append(env, "PX_HOME="+p.home, "PX_NO_UPDATE_CHECK=1", "PX_EXT_PORT="+strconv.Itoa(p.ext))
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

// proxyURL sends target p.name with the label; no label sends no credentials.
func (p *pxi) proxyURL(label string) *url.URL {
	u, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", p.port))
	if label != "" {
		u.User = url.UserPassword(p.name, label)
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

// lanIP is this Mac's LAN address: clients skip the proxy for loopback
// (NO_PROXY), and Chrome sends loopback direct, so tests need another one.
func lanIP(t testing.TB) string {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagPointToPoint != 0 || i.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
				return n.IP.String()
			}
		}
	}
	t.Skip("no LAN address")
	return ""
}

func lanServer(t testing.TB, h http.Handler) *httptest.Server {
	ln, err := net.Listen("tcp", lanIP(t)+":0")
	if err != nil {
		t.Skip(err)
	}
	s := httptest.NewUnstartedServer(h)
	s.Listener.Close()
	s.Listener = ln
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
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
		auth = "Proxy-Authorization: Basic " + basic(p.name, label) + "\r\n"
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

func basic(target, label string) string {
	return base64std(target + ":" + label)
}

func base64std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func gz(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func br(b []byte) []byte {
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func zst(b []byte) []byte {
	e, _ := zstd.NewWriter(nil)
	return e.EncodeAll(b, nil)
}

//go:build e2e

package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// fixReplay runs a px curl command line, a few curl flags added, and returns
// what the server saw.
func fixReplay(t *testing.T, p *pxi, got chan echoed, cmdline string) echoed {
	t.Helper()
	if out, err := p.sh(strings.TrimSpace(cmdline) + " -s -o /dev/null -m 2"); err != nil && !strings.Contains(err.Error(), "exit status 28") {
		t.Fatalf("%v %s\n%s", err, out, cmdline)
	}
	select {
	case rep := <-got:
		return rep
	case <-time.After(10 * time.Second):
		t.Fatalf("the replay never reached the server\n%s", cmdline)
	}
	return echoed{}
}

func fixSame(a, b echoed) string {
	for _, e := range []*echoed{&a, &b} {
		e.Header = e.Header.Clone()
		e.Header.Del("Accept-Encoding")
	}
	ah, _ := json.Marshal(a.Header)
	bh, _ := json.Marshal(b.Header)
	if a.Method != b.Method || a.URI != b.URI || a.Body != b.Body || string(ah) != string(bh) || a.Proto != b.Proto || a.Host != b.Host {
		return fmt.Sprintf("orig %s %q %s host %s %s body %d\nrep  %s %q %s host %s %s body %d",
			a.Method, a.URI, a.Proto, a.Host, ah, len(a.Body), b.Method, b.URI, b.Proto, b.Host, bh, len(b.Body))
	}
	return ""
}

func fixRecorder(got chan echoed) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- echoed{r.Method, r.RequestURI, r.Proto, r.Host, r.Header.Clone(), string(b)}
		if r.URL.Query().Get("hold") != "" { // answer the head, then keep the response open
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
		}
	})
}

// #8, #29: px curl repeats requests it used to change, through px and --direct.
func TestFixReadCurlReplays(t *testing.T) {
	p := startPx(t)
	got := make(chan echoed, 10)
	s := tlsServer(t, fixRecorder(got), false)
	plain := httptest.NewServer(fixRecorder(got))
	t.Cleanup(plain.Close)
	c := p.client("a", false)
	do := func(req *http.Request) {
		t.Helper()
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	// raw sends a request line no Go client sends, through px.
	raw := func(scheme, target string) {
		t.Helper()
		var conn net.Conn
		host := strings.TrimPrefix(s.URL, "https://")
		if scheme == "http" {
			var err error
			if conn, err = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port)); err != nil {
				t.Fatal(err)
			}
			host = strings.TrimPrefix(plain.URL, "http://")
			fmt.Fprintf(conn, "GET http://%s%s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", host, target, host, basic(p.name, "a"))
		} else {
			conn = p.tunnel(t, "a", host, []string{"http/1.1"})
			fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, host)
		}
		defer conn.Close()
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	big := make([]byte, 2<<20)
	rand.Read(big)
	cases := []struct {
		name string
		send func()
	}{
		{"body starting with @", func() {
			req, _ := http.NewRequest("POST", s.URL+"/at", strings.NewReader("@admin please reset"))
			req.Header.Set("Content-Type", "text/plain")
			do(req)
		}},
		{"bodyless POST", func() { req, _ := http.NewRequest("POST", s.URL+"/empty", http.NoBody); do(req) }},
		{"bodyless PUT", func() { req, _ := http.NewRequest("PUT", s.URL+"/empty", http.NoBody); do(req) }},
		{"2 MB over h1", func() {
			req, _ := http.NewRequest("POST", s.URL+"/big", bytes.NewReader(big))
			req.Header.Set("Content-Type", "application/octet-stream")
			do(req)
		}},
		{"raw # over http", func() { raw("http", "/p#frag?x=1") }},
		{"raw # over https", func() { raw("https", "/p#frag") }},
		{"raw UTF-8", func() { raw("https", "/caf\xc3\xa9?q=\xc3\xa9") }},
	}
	for _, cs := range cases {
		cs.send()
		orig := <-got
		id := p.lastID()
		for _, flags := range [][]string{nil, {"--direct"}} {
			cmdline := p.pxOK(append([]string{"curl", id}, flags...)...)
			if d := fixSame(orig, fixReplay(t, p, got, cmdline)); d != "" {
				t.Errorf("%s %v: replay differs\n%s\n%s", cs.name, flags, d, cmdline)
			}
		}
	}

	// A request whose response still streams: the body is in tmp/.
	go func() {
		req, _ := http.NewRequest("POST", s.URL+"/hold?hold=1", strings.NewReader(`{"prompt":"hello from the original"}`))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := c.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	orig := <-got
	id := fixPending(t, p)
	if d := fixSame(orig, fixReplay(t, p, got, p.pxOK("curl", id))); d != "" {
		t.Errorf("pending: replay differs\n%s", d)
	}

	// px stop aborts it. Stop and the request race to record the row: stop
	// leaves the body in tmp/ for the next start, and px show says so; a
	// request that saw its connection close first stored the body itself.
	p.stop()
	cmdline := p.pxOK("curl", id, "--direct")
	if d := fixSame(orig, fixReplay(t, p, got, cmdline)); d != "" {
		t.Errorf("aborted by px stop: replay differs\n%s\n%s", d, cmdline)
	}
	if b := p.pxOK("body", id, "--req"); b != orig.Body {
		t.Errorf("px body --req of the aborted row: %q", b)
	}
	out, errs, _ := p.px("show", id, "--req", "--body")
	if out != orig.Body+"\n" {
		t.Errorf("px show --req --body of the aborted row: %q %q", out, errs)
	}
	if !strings.Contains(errs, "aborted") { // no note: the body must be stored, the row aborted
		state := any("no such row")
		for _, r := range p.rows() {
			if fmt.Sprint(r["id"]) == id {
				state = r["state"]
			}
		}
		if _, err := os.Stat(filepath.Join(p.home, "targets", "t", "tmp", id+".req.part")); state != "aborted" || err == nil {
			t.Errorf("px show --req --body gave no note for row %s: state %v, its part file: %v", id, state, err)
		}
	}
}

// fixPending waits for the newest row to be pending with its response head.
func fixPending(t *testing.T, p *pxi) string {
	t.Helper()
	for i := 0; i < 100; i++ {
		out, _, _ := p.px("ls", "--json", "--limit", "1")
		var m map[string]any
		if json.Unmarshal([]byte(out), &m) == nil && m["state"] == "pending" && fmt.Sprint(m["status"]) == "200" {
			return fmt.Sprint(m["id"])
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no pending row")
	return ""
}

// #22: the page's Copy as cURL repeats the request, as px curl --direct does.
func TestFixReadUICurl(t *testing.T) {
	p := startPx(t)
	got := make(chan echoed, 10)
	s := tlsServer(t, fixRecorder(got), true)
	c := p.client("me", true)
	bin := make([]byte, 3000)
	rand.Read(bin)
	type sent struct {
		id   string
		orig echoed
	}
	var all []sent
	send := func(req *http.Request) {
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		all = append(all, sent{p.lastID(), <-got})
	}
	req, _ := http.NewRequest("POST", s.URL+"/gz", bytes.NewReader(gz([]byte("hello=world&x=1"))))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	send(req)
	req, _ = http.NewRequest("POST", s.URL+"/bin", bytes.NewReader(bin))
	req.Header.Set("Content-Type", "application/octet-stream")
	send(req)
	req, _ = http.NewRequest("GET", s.URL+"/vh", nil)
	req.Host = "vhost.test"
	send(req)
	req, _ = http.NewRequest("HEAD", s.URL+"/head", nil)
	send(req)
	req, _ = http.NewRequest("GET", s.URL+"/a", nil)
	req.URL.Opaque = "/x/../a/{b}[c]"
	send(req)

	port := freePort(t)
	p.pxOK("ui", "--port", fmt.Sprint(port))
	t.Cleanup(func() { p.px("ui", "stop") })
	var cfg uiCfg
	b, _ := os.ReadFile(filepath.Join(p.home, "ui.json"))
	json.Unmarshal(b, &cfg)
	for _, x := range all {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/api/requests/%s?target=t", port, x.id), nil)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var d struct{ Curl string }
		json.NewDecoder(resp.Body).Decode(&d)
		resp.Body.Close()
		direct := strings.TrimSpace(p.pxOK("curl", x.id, "--direct"))
		if strings.Contains(direct, "exports/") {
			// px ui writes nothing: it pipes the body from px body instead.
			pipe := fmt.Sprintf("px -t t body %s --req --raw | ", x.id)
			direct = pipe + regexp.MustCompile(`--data-binary '@[^']*'`).ReplaceAllString(direct, "--data-binary @-")
		}
		if d.Curl != direct {
			t.Errorf("request %s: the page's command differs from px curl --direct:\n%s\n%s", x.id, d.Curl, direct)
		}
		if diff := fixSame(x.orig, fixReplay(t, p, got, d.Curl)); diff != "" {
			t.Errorf("request %s: Copy as cURL replay differs\n%s\n%s", x.id, diff, d.Curl)
		}
	}
}

// A --max under the budget asks for less, so the 10,000-character budget
// stays, and the hint it prints gets the rest.
func TestFixReadShowMaxBudget(t *testing.T) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 300; i++ {
			w.Header().Set(fmt.Sprintf("X-H-%03d", i), strings.Repeat("v", 8192))
		}
		io.WriteString(w, "ok")
	}), false)
	p := startPx(t)
	resp, err := p.client("me", false).Get(srv.URL + "/headers")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	id := p.lastID()
	out, errs, _ := p.px("show", id, "--max", "50")
	m := regexp.MustCompile(`output cut at [\d,]+ chars, [\d,]+ more: rerun with --max (\d+)`).FindStringSubmatch(errs)
	if utf8.RuneCountInString(out) > budget || m == nil {
		t.Fatalf("--max 50: %d chars, stderr %q", utf8.RuneCountInString(out), errs)
	}
	out2, errs2, _ := p.px("show", id, "--max", m[1])
	if strings.Contains(errs2, "output cut") || len(out2) < len(out) {
		t.Errorf("--max %s still cuts: %q", m[1], errs2)
	}
}

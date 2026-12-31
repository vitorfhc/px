package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// fixStore is a target store with rows written straight into it.
type fixStore struct {
	t    *testing.T
	dir  string
	db   *sql.DB
	next int64
}

func newFixStore(t *testing.T) *fixStore {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "tmp"), 0700)
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &fixStore{t: t, dir: dir, db: db}
}

// store puts b in the body store and returns its hash and length.
func (s *fixStore) store(b []byte) (string, int64) {
	if len(b) == 0 {
		return "", 0
	}
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	src := filepath.Join(s.dir, "src")
	if err := os.WriteFile(src, b, 0600); err != nil {
		s.t.Fatal(err)
	}
	if err := storeBody(s.dir, src, h); err != nil {
		s.t.Fatal(err)
	}
	return h, int64(len(b))
}

// add inserts r (its id is the next one) with its header blocks, stores the
// bodies of a done or aborted row and leaves those of a pending one in tmp/.
// part keeps the bodies in tmp/ whatever the state, as px stop does.
func (s *fixStore) add(r row, reqH, respH string, req, resp []byte, part bool) *row {
	s.t.Helper()
	s.next++
	r.id = s.next
	if r.scheme == "" {
		r.scheme, r.host, r.port, r.proto = "https", "app.test", 443, "h1"
	}
	if r.state == "pending" || part {
		for ext, b := range map[string][]byte{".req.part": req, ".part": resp} {
			if len(b) > 0 {
				os.WriteFile(filepath.Join(s.dir, "tmp", strconv.FormatInt(r.id, 10)+ext), b, 0600)
			}
		}
	} else {
		r.reqHash, r.reqLen = s.store(req)
		r.respHash, r.respLen = s.store(resp)
	}
	_, err := s.db.Exec(`INSERT INTO requests(`+rowCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.id, r.id, 0, 0, r.label, r.proto, r.scheme, r.host, r.port, r.method, r.path, r.query, r.reqHash, r.reqLen,
		r.status, r.respHash, r.respLen, r.ctype, r.cenc, r.kind, r.state, r.err, 0, 0)
	if err == nil {
		_, err = s.db.Exec(`INSERT INTO headers(k,raw) VALUES(?,?),(?,?)`, r.id*2, reqH, r.id*2+1, respH)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	nr, err := getRow(s.db, r.id)
	if err != nil {
		s.t.Fatal(err)
	}
	return nr
}

// fixCapture runs fn with stdout and stderr captured.
func fixCapture(fn func()) (string, string) {
	oldOut, oldErr := stdout, os.Stderr
	var buf bytes.Buffer
	stdout = &output{w: bufio.NewWriter(&buf), budget: budget}
	pr, pw, _ := os.Pipe()
	os.Stderr = pw
	done := make(chan string)
	go func() { b, _ := io.ReadAll(pr); done <- string(b) }()
	fn()
	stdout.close()
	pw.Close()
	os.Stderr, stdout = oldErr, oldOut
	return buf.String(), <-done
}

func resp200(cenc, ct, state string) row {
	return row{method: "GET", path: "/x", status: 200, cenc: cenc, ctype: ct, kind: "http", state: state}
}

// #6: a body labelled with an encoding it doesn't have is written as stored,
// whole, by px body and px show.
func TestFixReadDecodeFallback(t *testing.T) {
	s := newFixStore(t)
	json42 := []byte(`{"secret":"plain bytes labelled as gzip"}` + "\n")
	big := []byte(strings.Repeat("A", 6000) + "TAIL-MARKER\n")
	for _, c := range []struct {
		cenc string
		body []byte
	}{{"gzip", json42}, {"gzip", big}, {"zstd", json42}, {"br", json42}, {"deflate", json42}, {"zstd", big}} {
		r := s.add(resp200(c.cenc, "text/plain", "done"), "", "Content-Encoding: "+c.cenc+"\n", nil, c.body, false)
		var buf bytes.Buffer
		var err error
		_, errs := fixCapture(func() { err = writeBody(&buf, s.db, s.dir, r, 1, c.cenc, false) })
		if err != nil || !bytes.Equal(buf.Bytes(), c.body) || !strings.Contains(errs, "failed to decode") {
			t.Errorf("px body, %s-labelled %d bytes: err %v, wrote %d bytes, stderr %q", c.cenc, len(c.body), err, buf.Len(), errs)
		}
		var out string
		fixCapture(func() { out, err = renderBody(s.db, s.dir, r, 1, 10000) })
		if err != nil || out != string(c.body) {
			t.Errorf("px show, %s-labelled %d bytes: err %v, %.80q", c.cenc, len(c.body), err, out)
		}
	}
	// A body that decodes is still decoded.
	r := s.add(resp200("gzip", "text/plain", "done"), "", "", nil, gzBytes(big), false)
	var buf bytes.Buffer
	if err := writeBody(&buf, s.db, s.dir, r, 1, "gzip", false); err != nil || !bytes.Equal(buf.Bytes(), big) {
		t.Errorf("gzip body: %v, %d bytes", err, buf.Len())
	}
	// A failure once decoded bytes are out is an error, and nothing stored is mixed in.
	plain := []byte(strings.Repeat("the quick brown fox ", 20000))
	bad := gzBytes(plain)
	bad[len(bad)-6] ^= 0xff // the CRC
	r = s.add(resp200("gzip", "text/plain", "done"), "", "", nil, bad, false)
	buf.Reset()
	var err error
	fixCapture(func() { err = writeBody(&buf, s.db, s.dir, r, 1, "gzip", false) })
	if err == nil || !strings.Contains(err.Error(), "--raw") || buf.Len() == 0 || !bytes.HasPrefix(plain, buf.Bytes()) {
		t.Errorf("late decode failure: err %v, %d bytes, decoded prefix %v", err, buf.Len(), bytes.HasPrefix(plain, buf.Bytes()))
	}
	// --raw is the stored bytes.
	buf.Reset()
	if err := writeBody(&buf, s.db, s.dir, r, 1, "gzip", true); err != nil || !bytes.Equal(buf.Bytes(), bad) {
		t.Errorf("--raw: %v", err)
	}
}

// An empty body needs no decoding, whatever its Content-Encoding.
func TestFixReadEmptyEncodedBody(t *testing.T) {
	s := newFixStore(t)
	for _, cenc := range []string{"gzip", "br", "zstd", "deflate"} {
		r := s.add(row{method: "HEAD", path: "/x", status: 200, cenc: cenc, ctype: "application/json", kind: "http", state: "done"}, "", "Content-Encoding: "+cenc+"\n", nil, nil, false)
		var out string
		var err error
		_, errs := fixCapture(func() { out, err = renderBody(s.db, s.dir, r, 1, 2000) })
		var buf bytes.Buffer
		_, errs2 := fixCapture(func() {
			if e := writeBody(&buf, s.db, s.dir, r, 1, cenc, false); e != nil {
				err = e
			}
		})
		if err != nil || out != "" || buf.Len() != 0 || errs+errs2 != "" {
			t.Errorf("%s: err %v, show %q, body %d bytes, stderr %q", cenc, err, out, buf.Len(), errs+errs2)
		}
	}
	r := s.add(row{method: "GET", path: "/sse", status: 200, cenc: "gzip", ctype: "text/event-stream", kind: "sse", state: "done"}, "", "", nil, nil, false)
	var err error
	_, errs := fixCapture(func() { err = showSSE(s.db, s.dir, r, false, "", 2000, false) })
	if err != nil || !strings.Contains(errs, "0 events") {
		t.Errorf("empty gzip SSE: %v %q", err, errs)
	}
}

func gzBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

// streaming compresses the events, flushing after each, and leaves the
// stream open, as an SSE response still streaming or cut off looks.
func streaming(t *testing.T, cenc string, events []string) []byte {
	var buf bytes.Buffer
	var w interface {
		io.Writer
		Flush() error
	}
	switch cenc {
	case "gzip":
		w = gzip.NewWriter(&buf)
	case "deflate":
		w, _ = flate.NewWriter(&buf, 5)
	case "br":
		w = brotli.NewWriter(&buf)
	case "zstd":
		w, _ = zstd.NewWriter(&buf)
	}
	for _, e := range events {
		io.WriteString(w, e)
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

// #24: a compressed body still streaming, or cut off, reads as the body so
// far in px show, px show --sse/--sse-text and px body.
func TestFixReadPartialCompressed(t *testing.T) {
	s := newFixStore(t)
	events := []string{`data: {"a":"one"}` + "\n\n", `data: {"a":"two"}` + "\n\n"}
	text := strings.Join(events, "")
	for _, cenc := range []string{"gzip", "deflate", "br", "zstd"} {
		wire := streaming(t, cenc, events)
		for _, state := range []string{"pending", "aborted", "error"} {
			r := s.add(row{method: "GET", path: "/chat", status: 200, cenc: cenc, ctype: "text/event-stream", kind: "sse", state: state}, "", "", nil, wire, false)
			key := cenc + " " + state
			var out string
			var err error
			_, errs := fixCapture(func() { out, err = renderBody(s.db, s.dir, r, 1, 2000) })
			if err != nil || out != text || strings.Contains(errs, "failed to decode") {
				t.Errorf("%s: px show: %v %q %q", key, err, out, errs)
			}
			// A brotli reader ends cleanly at a flush, so it has nothing to report.
			if state != "pending" && cenc != "br" && !strings.Contains(errs, "stops mid-stream") {
				t.Errorf("%s: px show doesn't say the body stops: %q", key, errs)
			}
			var buf bytes.Buffer
			_, errs = fixCapture(func() { err = writeBody(&buf, s.db, s.dir, r, 1, cenc, false) })
			if err != nil || buf.String() != text {
				t.Errorf("%s: px body: %v %q %q", key, err, buf.String(), errs)
			}
			out, errs = fixCapture(func() { err = showSSE(s.db, s.dir, r, false, "", 2000, false) })
			if err != nil || strings.Count(out, "\n") != 2 || !strings.Contains(out, `{"a":"two"}`) {
				t.Errorf("%s: --sse: %v %q %q", key, err, out, errs)
			}
			out, _ = fixCapture(func() { err = showSSE(s.db, s.dir, r, true, "a", 2000, false) })
			if err != nil || out != "onetwo\n" {
				t.Errorf("%s: --sse-text: %v %q", key, err, out)
			}
		}
		// Cut inside the gzip header: nothing decodes yet.
		if cenc == "gzip" {
			r := s.add(row{method: "GET", path: "/chat", status: 200, cenc: cenc, ctype: "text/event-stream", kind: "sse", state: "pending"}, "", "", nil, wire[:4], false)
			out, errs := fixCapture(func() {
				if err := showSSE(s.db, s.dir, r, false, "", 2000, false); err != nil {
					t.Errorf("4 bytes of gzip: %v", err)
				}
			})
			if out != "" || !strings.Contains(errs, "0 events") {
				t.Errorf("4 bytes of gzip: %q %q", out, errs)
			}
		}
	}
}

// #8: rows px stop aborted keep their bodies in tmp/ until the next start;
// px show, px body and px curl read them there.
func TestFixReadAbortedPart(t *testing.T) {
	s := newFixStore(t)
	body := []byte(`{"prompt":"hello from the original"}`)
	r := s.add(row{method: "POST", path: "/hold", status: 200, ctype: "text/plain", kind: "http", state: "aborted"},
		"Host: app.test\nContent-Length: 36\nContent-Type: application/json\n", "", body, []byte("partial answer"), true)
	var out string
	var err error
	_, errs := fixCapture(func() { out, err = renderBody(s.db, s.dir, r, 0, 2000) })
	if err != nil || out != string(body)+"\n" || !strings.Contains(errs, "was aborted") {
		t.Errorf("px show --req: %v %q %q", err, out, errs)
	}
	var buf bytes.Buffer
	fixCapture(func() { err = writeBody(&buf, s.db, s.dir, r, 1, "", false) })
	if err != nil || buf.String() != "partial answer" {
		t.Errorf("px body: %v %q", err, buf.String())
	}
	cmd, notes, err := curlCmd(s.db, s.dir, r, "", "")
	if err != nil || !strings.Contains(cmd, "--data-raw "+sq(string(body))) || len(notes) != 0 {
		t.Errorf("px curl: %v %v\n%s", err, notes, cmd)
	}
	// Once the next start stored them, the row names them.
	if err := recoverStore(s.db, s.dir); err != nil {
		t.Fatal(err)
	}
	r, _ = getRow(s.db, r.id)
	if cmd2, _, err := curlCmd(s.db, s.dir, r, "", ""); err != nil || cmd2 != cmd || r.reqHash == "" {
		t.Errorf("after recovery: %v\n%s", err, cmd2)
	}
}

// #8, #29: the curl command repeats what was recorded.
func TestFixReadCurlCmd(t *testing.T) {
	s := newFixStore(t)
	post := func(r row) row { r.method, r.status, r.kind, r.state = "POST", 200, "http", "done"; return r }
	run := func(r *row, proxy string) string {
		t.Helper()
		cmd, _, err := curlCmd(s.db, s.dir, r, proxy, "")
		if err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	const px = "http://t:curl@127.0.0.1:8090"

	r := s.add(post(row{path: "/at"}), "Host: app.test\nContent-Length: 19\nContent-Type: text/plain\n", "", []byte("@admin please reset"), nil, false)
	if c := run(r, px); !strings.Contains(c, "--data-raw '@admin please reset'") || strings.Contains(c, "--data-binary") || strings.Contains(c, " -X ") {
		t.Errorf("body starting with @: %s", c)
	}

	// Pending: the body so far, from tmp/; a note when it is short of Content-Length.
	r = s.add(row{method: "POST", path: "/hold", state: "pending"}, "Host: app.test\nContent-Length: 13\n", "", []byte(`{"prompt":1}`+"\n"), nil, false)
	if c, notes, _ := curlCmd(s.db, s.dir, r, px, ""); !strings.Contains(c, "--data-raw '{\"prompt\":1}\n'") || len(notes) != 0 {
		t.Errorf("pending: %v %s", notes, c)
	}
	r = s.add(row{method: "POST", path: "/hold", state: "pending"}, "Host: app.test\nContent-Length: 100\n", "", []byte("0123456789"), nil, false)
	if c, notes, _ := curlCmd(s.db, s.dir, r, px, ""); !strings.Contains(c, "--data-raw '0123456789'") || len(notes) != 1 || !strings.Contains(notes[0], "10 bytes") {
		t.Errorf("pending, body short: %v %s", notes, c)
	}
	r = s.add(row{method: "GET", path: "/stream", state: "pending"}, "Host: app.test\n", "", nil, nil, false)
	if c, notes, _ := curlCmd(s.db, s.dir, r, px, ""); strings.Contains(c, "--data") || len(notes) != 0 {
		t.Errorf("pending GET: %v %s", notes, c)
	}

	// A bodyless POST or PUT keeps its Content-Length: 0; curl sends none.
	for _, m := range []string{"POST", "PUT"} {
		r = s.add(row{method: m, path: "/empty", status: 200, kind: "http", state: "done"}, "Host: app.test\nContent-Length: 0\n", "", nil, nil, false)
		if c := run(r, ""); !strings.Contains(c, "-H 'Content-Length: 0'") || !strings.Contains(c, "-X '"+m+"'") || strings.Contains(c, "--data") {
			t.Errorf("bodyless %s: %s", m, c)
		}
	}
	r = s.add(resp200("", "", "done"), "Host: app.test\n", "", nil, nil, false)
	if c := run(r, ""); strings.Contains(c, "Content-Length") {
		t.Errorf("GET: %s", c)
	}

	// A big body is exported, and over HTTP/1.1 curl must not add Expect.
	big := bytes.Repeat([]byte{0, 1, 2, 3}, 500000)
	r = s.add(post(row{path: "/big"}), "Host: app.test\nContent-Type: application/octet-stream\n", "", big, nil, false)
	c := run(r, px)
	exp := filepath.Join(s.dir, "exports", strconv.FormatInt(r.id, 10)+".body")
	if b, _ := os.ReadFile(exp); !bytes.Equal(b, big) || !strings.Contains(c, "--data-binary '@"+exp+"'") || !strings.Contains(c, "-H 'Expect:'") {
		t.Errorf("big h1 body: %d bytes exported\n%.400s", len(b), c)
	}
	if c2 := run(r, px); c2 != c {
		t.Errorf("second run: %s", c2)
	}
	r2 := s.add(post(row{path: "/big", scheme: "https", host: "app.test", port: 443, proto: "h2"}), "Host: app.test\n", "", big, nil, false)
	if c := run(r2, px); strings.Contains(c, "Expect") {
		t.Errorf("big h2 body: %.400s", c)
	}
	r2 = s.add(post(row{path: "/big"}), "Host: app.test\nExpect: 100-continue\n", "", big, nil, false)
	if c := run(r2, px); !strings.Contains(c, "-H 'Expect: 100-continue'") || strings.Contains(c, "'Expect:'") {
		t.Errorf("big body that asked: %.400s", c)
	}

	// Targets curl would change go in --request-target.
	for _, c := range []struct {
		r            row
		proxy, want  string
		wantURL, not string
	}{
		{row{scheme: "http", host: "h", port: 8080, path: "/p#frag"}, px, "--request-target 'http://h:8080/p#frag'", "'http://h:8080/p%23frag'", ""},
		{row{scheme: "http", host: "h", port: 8080, path: "/p#frag"}, "", "--request-target '/p#frag'", "'http://h:8080/p%23frag'", ""},
		{row{scheme: "https", host: "h", port: 443, path: "/café", query: "q=é"}, px, "--request-target '/café?q=é'", "'https://h/caf%C3%A9?q=%C3%A9'", ""},
		{row{scheme: "https", host: "h", port: 443, method: "OPTIONS", path: "*"}, "", "--request-target '*'", "'https://h/'", ""},
		{row{scheme: "https", host: "h", port: 443, path: "/x{a}[b]|^", query: "q=[1]&r={2}"}, px, "'https://h/x{a}[b]|^?q=[1]&r={2}'", "'https://h/x{a}[b]|^?q=[1]&r={2}'", "--request-target"},
	} {
		c.r.status, c.r.kind, c.r.state, c.r.proto = 200, "http", "done", "h1"
		if c.r.method == "" {
			c.r.method = "GET"
		}
		r := s.add(c.r, "Host: "+c.r.authority()+"\n", "", nil, nil, false)
		got := run(r, c.proxy)
		if !strings.Contains(got, c.want) || !strings.HasSuffix(got, " "+c.wantURL) || c.not != "" && strings.Contains(got, c.not) {
			t.Errorf("%s %q: %s", c.r.method, c.r.path, got)
		}
	}

	// The page's Copy as cURL is the --direct form.
	r = s.add(post(row{path: "/at"}), "Host: app.test\nContent-Type: text/plain\n", "", []byte("@admin"), nil, false)
	if c := uiCurl(s.db, &target{name: "t", dir: s.dir}, r); strings.Contains(c, " -x ") || !strings.HasPrefix(c, "curl -k ") || !strings.HasSuffix(c, "--data-raw '@admin' 'https://app.test/at'") {
		t.Errorf("uiCurl: %s", c)
	}
}

// parseSSE dispatches as EventSource does.
func TestFixReadParseSSE(t *testing.T) {
	evs := parseSSE("retry: 3000\n\nevent: ping\n\ndata: {\"a\":\"one\"}\n\nid: 7\n\ndata: {\"a\":\"two\"}\n\n")
	if len(evs) != 2 || evs[0].data != `{"a":"one"}` || evs[0].id != "" || evs[1].data != `{"a":"two"}` || evs[1].id != "7" || evs[1].event != "" {
		t.Errorf("%+v", evs)
	}
	evs = parseSSE("id: 1\nevent: x\ndata: a\n\ndata: b\n\ndata\n\nid: 2\x00\ndata:c")
	if len(evs) != 4 || evs[0].event != "x" || evs[1].event != "" || evs[1].id != "1" || evs[2].data != "" || evs[3].data != "c" || evs[3].id != "1" {
		t.Errorf("%+v", evs)
	}
}

// Without --max, a cut names no flag the command lacks.
func TestFixReadOutputHint(t *testing.T) {
	for _, c := range []struct {
		o    output
		want string
	}{
		{output{budget: 5}, "output cut at 0 chars, 11 more\n"},
		{output{budget: 5, maxHint: true}, "rerun with --max 11\n"},
		{output{budget: 5, hint: "--limit 20"}, "rerun with --limit 20\n"},
	} {
		_, errs := fixCapture(func() {
			o := c.o
			o.w = bufio.NewWriter(io.Discard)
			o.printf("0123456789\n")
			o.close()
		})
		if !strings.HasSuffix(errs, c.want) {
			t.Errorf("%+v: %q", c.o, errs)
		}
	}
}

// #31: px static info cuts the url: line and says how to see it whole, and
// list lines keep their #id; loaded by finds requests whose path needs
// escaping.
func TestFixReadStaticInfo(t *testing.T) {
	s := newFixStore(t)
	tg := &target{name: "t", dir: s.dir}
	ok := func(r row) row {
		r.method, r.status, r.kind, r.state, r.ctype = "GET", 200, "http", "done", "application/javascript"
		return r
	}
	page := s.add(ok(row{path: "/page"}), "Host: app.test\n", "", nil, nil, false)
	odd := "/a|b^{c}/é.js"
	f := s.add(ok(row{path: odd}), "Host: app.test\nReferer: https://app.test/page\nSec-Fetch-Dest: script\n", "", nil, nil, false)
	s.db.Exec(`INSERT INTO static_files(path,url,req_id,hash) VALUES(?,?,?,?)`, "app.test/a|b^{c}/é.js", "https://app.test"+odd, f.id, "h")
	out, errs := fixCapture(func() {
		if err := staticInfo(s.db, tg, "app.test/a|b^{c}/é.js", 20); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, fmt.Sprintf("\n  #%d  -  script  https://app.test/page\n", f.id)) {
		t.Errorf("loaded by misses request %d (page %d):\n%s%s", f.id, page.id, out, errs)
	}

	long := "/long.js"
	q := strings.Repeat("q", 11000)
	ref := "https://app.test/" + strings.Repeat("r", 300)
	l := s.add(ok(row{path: long, query: q}), "Host: app.test\nReferer: "+ref+"\nSec-Fetch-Dest: script\n", "", nil, nil, false)
	s.db.Exec(`INSERT INTO static_files(path,url,req_id,hash) VALUES(?,?,?,?)`, "app.test/long.js", l.url(), l.id, "h")
	out, errs = fixCapture(func() {
		if err := staticInfo(s.db, tg, "app.test/long.js", 20); err != nil {
			t.Error(err)
		}
	})
	var urlLine, byLine string
	for _, ln := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(ln, "url: "):
			urlLine = ln
		case strings.HasPrefix(ln, fmt.Sprintf("  #%d  ", l.id)):
			byLine = ln
		}
	}
	if n := utf8.RuneCountInString(urlLine); n > urlMax+100 || !strings.HasSuffix(urlLine, fmt.Sprintf("…+%s chars: px show %d --req --head --max %d", comma(len(l.url())-urlMax), l.id, len(l.url()))) {
		t.Errorf("url line (%d chars): %.100q…%q", n, urlLine, urlLine[max(0, len(urlLine)-80):])
	}
	if utf8.RuneCountInString(byLine) != 160 || !strings.HasSuffix(byLine, "…") || !strings.Contains(errs, "cut at 160 chars") {
		t.Errorf("loaded by line %q, stderr %q", byLine, errs)
	}
	if utf8.RuneCountInString(out) > budget || strings.Contains(errs, "--max") {
		t.Errorf("%d chars, stderr %q", utf8.RuneCountInString(out), errs)
	}
}

// A host regex seeks from host to host whatever the statistics say. Sampled
// ones said 10 rows per host where there were 1,200, and SELECT DISTINCT host
// then read the whole index of a 9.6 GB store.
func TestHostsSQLSeeks(t *testing.T) {
	db, w := testStore(t, t.TempDir())
	defer db.Close()
	hosts := func(q string) (got []string) {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				t.Fatal(err)
			}
			got = append(got, h)
		}
		return got
	}
	if got := hosts(hostsSQL); len(got) != 0 {
		t.Errorf("an empty store has hosts %q", got)
	}
	for _, h := range []string{"b.test", "", "a.test", "b.test", "B.test", "::1", "a.test"} {
		w.begin(&row{host: h}, "")
	}
	w.close()
	if got, want := hosts(hostsSQL), hosts("SELECT DISTINCT host FROM requests ORDER BY host"); !slices.Equal(got, want) || len(got) != 5 {
		t.Errorf("hosts %q, want %q", got, want)
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN " + hostsSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var step string
		rows.Scan(&id, &parent, &unused, &step)
		if strings.HasPrefix(step, "SCAN requests") {
			t.Errorf("the host list reads every row: %s", step)
		}
	}
}

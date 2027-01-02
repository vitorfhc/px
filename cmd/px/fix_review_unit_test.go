package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Regression tests for the bugs of the 2026-12-26 review of the whole code base.

// A time back from now is never in the future: px prune --before -7d deleted
// the whole history, and 200000d overflowed into 2063.
func TestParseTimeRange(t *testing.T) {
	for _, s := range []string{"-7d", "-1h", "200000d", "106752d", "9999999h"} {
		if tm, err := parseTime(s); err == nil {
			t.Errorf("parseTime(%q) = %v, want an error", s, tm)
		}
	}
	for _, s := range []string{"0d", "7d", "106751d", "10m"} {
		if tm, err := parseTime(s); err != nil || tm.After(time.Now()) {
			t.Errorf("parseTime(%q) = %v, %v", s, tm, err)
		}
	}
}

// A read error in the list of bodies in use isn't its end: the files after it
// are not unused.
func TestPruneReadError(t *testing.T) {
	dir := t.TempDir()
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, h := range []string{"aa", "bb", "cc"} {
		os.MkdirAll(filepath.Dir(bodyFile(dir, h)), 0700)
		os.WriteFile(bodyFile(dir, h), nil, 0600)
	}
	list := func(patterns string) ([]string, error) {
		rows, err := db.Query("SELECT h FROM (SELECT 'aa' h, ? p UNION ALL SELECT 'cc', ?) WHERE px_re(p, h)", "aa", patterns)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		unused, _, err := unusedBodies(filepath.Join(dir, "bodies"), rows)
		return unused, err
	}
	if unused, err := list("cc"); err != nil || len(unused) != 1 || unused[0] != bodyFile(dir, "bb") {
		t.Errorf("unused: %v %v, want bb", unused, err)
	}
	if _, err := list("("); err == nil { // px_re fails on the second row
		t.Error("a query that fails partway gave no error")
	}
}

// An empty value, as an unset shell variable gives, doesn't widen a prune.
func TestPruneEmptyValue(t *testing.T) {
	pruneTarget(t)
	for _, args := range [][]string{{"--host", "", "--before", "1d"}, {"--status", "404", "--before", ""}} {
		fs := flag.NewFlagSet("prune", flag.ContinueOnError)
		run := setupPrune(fs)
		fs.Parse(args)
		if err := run(nil); err == nil || !strings.Contains(err.Error(), "is empty") {
			t.Errorf("px prune %q: %v", args, err)
		}
	}
}

// Prune deletes the bodies px stop left in tmp/ for the rows it deletes, and
// only those: the next start would store them again.
func TestPruneParts(t *testing.T) {
	prune := pruneTarget(t)
	dir := targetDir("t")
	db, w := testStore(t, dir)
	for _, l := range []string{"bob", "eve"} {
		id := w.begin(&row{host: "h", method: "GET", path: "/", label: l}, "")
		w.finish(row{id: id, state: "aborted"}, "", nil)
	}
	w.close()
	db.Close()
	for _, f := range []string{"1.part", "1.req.part", "2.part"} {
		os.WriteFile(filepath.Join(dir, "tmp", f), []byte("body of "+f), 0600)
	}
	left := func() string {
		var names []string
		entries, _ := os.ReadDir(filepath.Join(dir, "tmp"))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ")
	}
	prune("--label", "bob", "--dry-run")
	if l := left(); l != "1.part 1.req.part 2.part" {
		t.Errorf("after a dry run tmp/ has %q", l)
	}
	prune("--label", "bob")
	if l := left(); l != "2.part" {
		t.Errorf("after the prune tmp/ has %q, want 2.part", l)
	}
}

// A response the server cuts off reaches the client cut off, not as complete.
func TestCutOffResponse(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	defer up.Close()
	px, pool := inProxy(t)
	for _, h2 := range []bool{false, true} {
		resp, err := inClient(px, pool, h2).Get(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "hello" || err == nil {
			t.Errorf("h2 %v: read %q, %v, want hello and an error", h2, b, err)
		}
	}
	for _, r := range waitRows(t, 2) {
		if r.state != "error" || r.respLen != 5 {
			t.Errorf("row %d: %s, %d bytes", r.id, r.state, r.respLen)
		}
	}
}

// waitRows returns target t's rows once n of them are final.
func waitRows(t *testing.T, n int) []*row {
	t.Helper()
	db, err := openRead(targetDir("t"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var rows []*row
		if err := scan(context.Background(), db, "", &filters{}, &where{conds: []string{"seq > 0"}}, true, 0, 0, func(r *row) bool { rows = append(rows, r); return true }); err != nil {
			t.Fatal(err)
		}
		if len(rows) >= n {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d rows are final", len(rows), n)
		}
	}
}

// A status Go's server can't write is a 502 and a final row, not a panic.
func TestInvalidStatus(t *testing.T) {
	addr := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		readHead(br)
		io.WriteString(c, "HTTP/1.1 099 X\r\nContent-Length: 0\r\n\r\n")
	})
	px, pool := inProxy(t)
	resp, err := inClient(px, pool, false).Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 || !strings.Contains(string(b), "status 099") {
		t.Errorf("got %d %q", resp.StatusCode, b)
	}
	if r := waitRows(t, 1)[0]; r.state != "error" || r.status != 502 {
		t.Errorf("row: %s %d", r.state, r.status)
	}
}

// Dials are refused by address whatever its form: a zone, as mDNS names give
// on macOS, doesn't hide a link-local one.
func TestDialRefusesZones(t *testing.T) {
	p := newProxy(0, nil, nil)
	for _, h := range []string{"fe80::1%lo0", "::ffff:127.0.0.1", "0.0.0.0"} {
		if c, err := p.dial(context.Background(), net.JoinHostPort(h, "80"), "name.local"); err == nil || !strings.Contains(err.Error(), "px refuses") {
			t.Errorf("%s: %v %v", h, c, err)
		}
	}
}

// An upstream h2 conn whose stream was open when its tunnel closed closes
// once idle, instead of staying for as long as the server lets it.
func TestUpstreamIdleTimeout(t *testing.T) {
	old := idleFor
	idleFor = 200 * time.Millisecond
	t.Cleanup(func() { idleFor = old }) // after inProxy's cleanup stops px
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	up.EnableHTTP2 = true
	up.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		if s == http.StateClosed {
			delete(open, c)
		} else {
			open[c] = true
		}
	}
	up.StartTLS()
	defer up.Close()
	px, pool := inProxy(t)
	for range 10 {
		tc := inTunnel(t, px, pool, up.Listener.Addr().String(), []string{"h2"})
		req, _ := http.NewRequest("GET", up.URL, nil)
		if _, err := h2Over(t, tc).RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		tc.NetConn().Close()
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		mu.Lock()
		n := len(open)
		mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d upstream conns still open", n)
		}
	}
}

// deflateFrames returns msgs as compressed text frames that share a window.
func deflateFrames(msgs ...[]byte) [][]byte {
	var out [][]byte
	var z bytes.Buffer
	fw, _ := flate.NewWriter(&z, 9)
	for _, m := range msgs {
		z.Reset()
		fw.Write(m)
		fw.Flush()
		p := bytes.TrimSuffix(z.Bytes(), []byte{0, 0, 0xff, 0xff})
		f := binary.BigEndian.AppendUint64([]byte{0xc1, 127}, uint64(len(p)))
		out = append(out, append(f, p...))
	}
	return out
}

// A message that inflates past the limit is recorded compressed, writing no
// more than the limit to tmp/, and the messages after it still decode.
func TestWSInflateLimit(t *testing.T) {
	dir := t.TempDir()
	db, w := testStore(t, dir)
	defer db.Close()
	d := &wsDir{rec: &wsRec{tg: &target{dir: dir, w: w}, id: 1, start: time.Now()}, infl: &inflater{}}
	text := []byte("a message that refers to the one before it")
	frames := deflateFrames(text, append(make([]byte, 3*maxDecoded), text...), text)
	for _, f := range frames {
		d.Write(f)
	}
	w.close()
	var got []int
	rows, err := db.Query("SELECT len FROM ws_frames ORDER BY n")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var l int
		rows.Scan(&l)
		got = append(got, l)
	}
	if want := []int{len(text), len(frames[1]) - 10, len(text)}; !slices.Equal(got, want) {
		t.Errorf("payload lengths %v, want %v", got, want)
	}
	var last []byte
	db.QueryRow("SELECT payload FROM ws_frames WHERE n=3").Scan(&last)
	if !bytes.Equal(last, text) {
		t.Errorf("the message after it: %q", last)
	}
	var over bytes.Buffer
	if err := (&inflater{}).inflate(bytes.NewReader(frames[1][10:]), &over); err == nil || over.Len() > maxDecoded+1 {
		t.Errorf("wrote %d bytes, %v", over.Len(), err)
	}
}

// A WebSocket that ends inside a big message leaves no file in tmp/.
func TestWSCutMessage(t *testing.T) {
	addr := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		readHead(br)
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		c.Write(wsFrame(true, 2, make([]byte, 8<<20), false)[:6<<20])
	})
	px, pool := inProxy(t)
	tc := inTunnel(t, px, pool, addr, []string{"http/1.1"})
	io.WriteString(tc, "GET / HTTP/1.1\r\nHost: "+addr+"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	n, _ := io.Copy(io.Discard, tc)
	tc.Close()
	if n < 6<<20 {
		t.Fatalf("the client got %d bytes", n)
	}
	waitRows(t, 1)
	if left, _ := filepath.Glob(filepath.Join(targetDir("t"), "tmp", "ws-*")); len(left) != 0 {
		t.Errorf("tmp/ keeps %v", left)
	}
}

// lsIDs runs px ls --ids on target t.
func lsIDs(t *testing.T, args ...string) string {
	t.Helper()
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	run := setupLs(fs)
	if err := fs.Parse(append([]string{"--ids"}, args...)); err != nil {
		t.Fatal(err)
	}
	out, _ := fixCapture(func() {
		if err := run(nil); err != nil {
			t.Error(err)
		}
	})
	return strings.Join(strings.Fields(out), " ")
}

// --after-id 0 is an id like any other: on a store that was empty, --follow
// prints what finished before it started.
func TestAfterIDZero(t *testing.T) {
	pruneTarget(t)
	db, w := testStore(t, targetDir("t"))
	for range 3 {
		id := w.begin(&row{host: "h", method: "GET", path: "/"}, "")
		w.finish(row{id: id, state: "done"}, "", nil)
	}
	w.close()
	db.Close()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--after-id", "0"}, "1 2 3"},
		{[]string{"--after-id", "0", "--before-id", "3"}, "1 2"},
		{[]string{"--after-id", "0", "--follow", "300ms"}, "1 2 3"},
		{[]string{"--follow", "300ms"}, ""},
		{nil, "3 2 1"},
	} {
		if got := lsIDs(t, c.args...); got != c.want {
			t.Errorf("px ls %v: %q, want %q", c.args, got, c.want)
		}
	}
}

// --req and --resp each match their own side, also when both hold the same bytes.
func TestBodyFilterSides(t *testing.T) {
	s := newFixStore(t)
	s.add(resp200("", "text/plain", "done"), "", "", []byte("foo only"), []byte("foo only"), false)
	s.add(resp200("", "text/plain", "done"), "", "", []byte("foo only"), []byte("bar"), false)
	if n := count(t, s.dir, &filters{req: "foo", resp: "bar"}); n != 1 {
		t.Errorf("--req foo --resp bar: %d rows, want 1", n)
	}
	if n := count(t, s.dir, &filters{req: "foo", resp: "foo"}); n != 1 {
		t.Errorf("--req foo --resp foo: %d rows, want 1", n)
	}
}

// A URL without a query has no ?, for --path and the page's search.
func TestPathWithoutQuery(t *testing.T) {
	_, db := uiStore(t)
	db.Exec(`INSERT INTO requests(id,seq,state,host,method,path,query) VALUES(1,1,'done','h','GET','/a',''),(2,2,'done','h','GET','/b','x=1')`)
	dir := targetDir("t")
	for _, c := range []struct {
		f    filters
		want int
	}{{filters{path: `\?`}, 1}, {filters{notPath: `\?`}, 1}, {filters{path: `/a$`}, 1}, {filters{path: `/b\?x=1$`}, 1}} {
		if n := count(t, dir, &c.f); n != c.want {
			t.Errorf("--path %q --not-path %q: %d rows, want %d", c.f.path, c.f.notPath, n, c.want)
		}
	}
	u := &uiServer{port: 8091, token: "k"}
	if got := ids(uiJSON(t, u, "/api/requests?target=t&q=%3F")["rows"]); !slices.Equal(got, []int64{2}) {
		t.Errorf("the page's search for ?: %v, want 2", got)
	}
}

// A file px saved but had not committed when it was killed is committed by
// the next start.
func TestMirrorCommitsAfterCrash(t *testing.T) {
	tgdir, dir := t.TempDir(), t.TempDir()
	m, w, db := openTestMirror(t, tgdir, dir)
	h := storeTestBody(t, tgdir, "var a = 1\n")
	m.process(mirrorJob{id: 1, url: "https://h/a.js", file: "h/a.js", hash: h, js: true})
	w.commit()
	db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	// The folders as a killed px leaves them, before the commit that stop makes.
	tgdir2, dir2 := filepath.Join(t.TempDir(), "t"), filepath.Join(t.TempDir(), "m")
	for _, c := range [][2]string{{tgdir, tgdir2}, {dir, dir2}} {
		if err := os.CopyFS(c[1], os.DirFS(c[0])); err != nil {
			t.Fatal(err)
		}
	}
	closeTestMirror(m, w, db)
	if f := headFiles(t, dir2); f["h/a.js"] != "" {
		t.Fatal("a.js was committed already")
	}
	for range 2 { // the second start finds nothing to commit
		m, w, db = openTestMirror(t, tgdir2, dir2)
		closeTestMirror(m, w, db)
	}
	if f := headFiles(t, dir2); f["h/a.js"] != "var a = 1\n" {
		t.Errorf("HEAD after a restart: %v", f)
	}
	if n := countCommits(t, dir2); n != 2 { // the README's and a.js's
		t.Errorf("%d commits, want 2", n)
	}
	rdb, err := openRead(tgdir2)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	var id, n int
	rdb.QueryRow("SELECT COUNT(*), COALESCE(MAX(req_id),0) FROM static_versions WHERE path='h/a.js'").Scan(&n, &id)
	if n != 1 || id != 1 {
		t.Errorf("%d versions of a.js, request %d", n, id)
	}
}

// The page shows what a cut-short compressed body decodes to, as px show does.
func TestUIPartialBody(t *testing.T) {
	s := newFixStore(t)
	var z bytes.Buffer
	fw, _ := flate.NewWriter(&z, 9)
	io.WriteString(fw, "data: so far\n\n")
	fw.Flush()
	for _, state := range []string{"pending", "aborted"} {
		r := s.add(resp200("deflate", "text/event-stream", state), "", "", nil, z.Bytes(), false)
		if b := uiReadBody(s.db, s.dir, r, 1, r.cenc); b.Binary || b.Text != "data: so far\n\n" {
			t.Errorf("%s: %+v", state, b)
		}
	}
	// A body that isn't what its header says still shows as stored.
	r := s.add(resp200("gzip", "text/plain", "done"), "", "", nil, []byte("plain"), false)
	if b := uiReadBody(s.db, s.dir, r, 1, r.cenc); b.Text != "plain" {
		t.Errorf("not gzip: %+v", b)
	}
}

// The page is told how many frames there are when it gets only the first 500.
func TestUIFramesTotal(t *testing.T) {
	_, db := uiStore(t)
	db.Exec(`INSERT INTO requests(id,seq,state,status,kind,host,method,path) VALUES(1,1,'done',101,'ws','h','GET','/ws')`)
	db.Exec(`WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 700)
		INSERT INTO ws_frames(id,n,dir,t_ms,opcode,len,payload) SELECT 1,n,0,0,1,2,'hi' FROM c`)
	resp := uiJSON(t, &uiServer{port: 8091, token: "k"}, "/api/requests/1?target=t")["resp"].(map[string]any)
	if n := len(resp["frames"].([]any)); n != 500 || resp["frames_total"] != 700.0 {
		t.Errorf("%d frames of %v, want 500 of 700", n, resp["frames_total"])
	}
}

// Rows that land while the page's list is read wait for the next poll: one
// listed past max_id moved the page's cursor over a pending one.
func TestUIListStopsAtMaxID(t *testing.T) {
	_, db := uiStore(t)
	db.Exec(`INSERT INTO requests(id,seq,state,status,host,method,path) VALUES(1,1,'done',200,'h','GET','/')`)
	t.Cleanup(func() { testHookUIRead = func() {} })
	testHookUIRead = func() {
		db.Exec(`INSERT INTO requests(id,seq,state,status,host,method,path) VALUES(2,0,'pending',0,'h','GET','/slow'),(3,2,'done',200,'h','GET','/')`)
	}
	m := uiJSON(t, &uiServer{port: 8091, token: "k"}, "/api/requests?target=t&status=2..")
	if got := ids(m["rows"]); !slices.Equal(got, []int64{1}) || m["max_id"] != 1.0 {
		t.Errorf("rows %v, max_id %v, want 1 and 1", got, m["max_id"])
	}
}

// px ui takes its lock although another px looks at it that instant.
func TestUILockDuringLook(t *testing.T) {
	t.Setenv("PX_HOME", t.TempDir())
	home()
	f, err := os.OpenFile(uiLockPath(), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	looked := make(chan struct{})
	time.AfterFunc(60*time.Millisecond, func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		close(looked)
	})
	defer func() { <-looked }() // before f closes
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// The port is taken, so serveUI returns once it has the lock.
	if err := serveUI(ln.Addr().(*net.TCPAddr).Port); err == nil || !strings.Contains(err.Error(), "is in use") {
		t.Errorf("serveUI: %v", err)
	}
}

// The jar of px curl --config is for the host curl matches cookies with, and
// px says when a jar can't hold the Cookie header.
func TestCurlJar(t *testing.T) {
	s := newFixStore(t)
	for _, c := range []struct{ scheme, host, cookie, domain, note string }{
		{"https", "app.test", "a=1; b=2", "app.test", ""},
		{"https", "App.Acme.com:8443", "a=1", "app.acme.com", ""},
		{"https", "app.test", "session=root; a=1; session=app", "app.test", "session occurs more than once"},
		{"https", "app.test", "flag; b=2", "app.test", "no ="},
		{"https", "app.test", "__Host-id=1", "app.test", ""},
		{"http", "app.test", "__Host-id=1", "app.test", "over https only"},
		{"https", "app.test", "a=" + strings.Repeat("x", 6000), "app.test", "too long"},
	} {
		r := resp200("", "", "done")
		r.scheme, r.host, r.port, r.proto = c.scheme, "app.test", 443, "h1"
		x := s.add(r, "Host: "+c.host+"\nCookie: "+c.cookie+"\n", "", nil, nil, false)
		cfg := filepath.Join(t.TempDir(), "r.curlrc")
		_, notes, err := curlCmd(s.db, s.dir, x, "", cfg)
		if err != nil {
			t.Fatal(err)
		}
		jar, _ := os.ReadFile(cfg + ".jar")
		if !strings.Contains(string(jar), "\n"+c.domain+"\tFALSE\t/\t") {
			t.Errorf("Host %s: jar %.80q", c.host, jar)
		}
		if n := strings.Join(notes, " "); (c.note == "") != (n == "") || !strings.Contains(n, c.note) {
			t.Errorf("Cookie %.40q: notes %q, want %q", c.cookie, n, c.note)
		}
	}
}

// curl takes --head or a body, not both.
func TestCurlHeadWithBody(t *testing.T) {
	s := newFixStore(t)
	r := resp200("", "", "done")
	r.method = "HEAD"
	cmd, _, err := curlCmd(s.db, s.dir, s.add(r, "", "", []byte("x"), nil, false), "", "")
	if err != nil || strings.Contains(cmd, "--head") || !strings.Contains(cmd, "-X 'HEAD' --data-raw 'x'") {
		t.Errorf("with a body: %s %v", cmd, err)
	}
	cmd, _, err = curlCmd(s.db, s.dir, s.add(r, "", "", nil, nil, false), "", "")
	if err != nil || !strings.Contains(cmd, "--head") {
		t.Errorf("without: %s %v", cmd, err)
	}
}

// One event of the other kind doesn't decide how a stream reads.
func TestSSETextMixed(t *testing.T) {
	s := newFixStore(t)
	ev := func(data ...string) string { return "data: " + strings.Join(data, "\n\ndata: ") + "\n\n" }
	for _, c := range []struct{ name, body, path, want string }{
		{"text first, path", ev("connected", `{"d":"hi"}`, `{"d":" there"}`), "d", "hi there\n"},
		{"text first, no path", ev("connected", `{"d":"hi"}`, `{"d":" there"}`), "", "d  2 events  8 chars  \"hi there\"\n"},
		{"JSON first in text", ev(`{"id":"1"}`, "hi", " there"), "", `{"id":"1"}hi there` + "\n"},
		{"text only", ev("hi", " there", "[DONE]"), "d", "hi there[DONE]\n"},
	} {
		r := resp200("", "text/event-stream", "done")
		r.kind = "sse"
		x := s.add(r, "", "", nil, []byte(c.body), false)
		out, _ := fixCapture(func() {
			if err := showSSE(s.db, s.dir, x, true, c.path, 2000, false); err != nil {
				t.Error(err)
			}
		})
		if out != c.want {
			t.Errorf("%s: %q, want %q", c.name, out, c.want)
		}
	}
}

// px autostart on loads a changed service again although launchd still holds
// the old one at first.
func TestAutostartReloadRetries(t *testing.T) {
	autostartHome(t)
	oldWait := bootWait
	bootWait = 200 * time.Millisecond
	loaded := true
	calls := stubSh(t, &loaded)
	stub, fails := sh, 3
	sh = func(name string, a ...string) error {
		stub(name, a...)
		if a[0] == "bootstrap" && fails > 0 {
			fails--
			return errors.New("Bootstrap failed: 5: Input/output error")
		}
		return nil
	}
	t.Cleanup(func() { bootWait = oldWait })
	if err := autostart("on", "/usr/local/bin/px", true); err != nil {
		t.Fatal(err)
	}
	if n := countCalls(*calls, "launchctl bootstrap"); n != 5 {
		t.Errorf("%d bootstrap calls, want 3 that fail and one per service: %q", n, *calls)
	}
	fails = 1 << 30
	if err := autostart("on", "/opt/px", true); err == nil {
		t.Error("a bootstrap that keeps failing gave no error")
	}
}

// A target whose target.json can't be read is named, and still counts when px
// picks the only target.
func TestBrokenTargetNamed(t *testing.T) {
	pruneTarget(t)
	t.Setenv("PX_TARGET", "")
	os.WriteFile(filepath.Join(targetsDir(), ".DS_Store"), nil, 0600) // no target
	os.WriteFile(filepath.Join(targetDir("t"), "target.json"), nil, 0600)
	ps := func() (string, string) {
		return fixCapture(func() {
			if err := setupPs(flag.NewFlagSet("ps", flag.ContinueOnError))(nil); err != nil {
				t.Error(err)
			}
		})
	}
	if _, errs := ps(); !strings.Contains(errs, filepath.Join("t", "target.json")) || strings.Contains(errs, "no target yet") || strings.Contains(errs, "DS_Store") {
		t.Errorf("px ps: %q", errs)
	}
	if _, err := resolve(); err == nil || !strings.Contains(err.Error(), "target.json") {
		t.Errorf("resolve with one broken target: %v", err)
	}
	if err := setupTarget(flag.NewFlagSet("target", flag.ContinueOnError))([]string{"add", "u"}); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve(); err == nil || !strings.Contains(err.Error(), "several targets (u, t)") {
		t.Errorf("resolve beside a broken target: %v", err)
	}
	if out, _ := ps(); !strings.Contains(out, "\nu  ") {
		t.Errorf("px ps: %q", out)
	}
}

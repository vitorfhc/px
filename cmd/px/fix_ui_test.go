package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// uiStore makes target t in a fresh PX_HOME and returns its write connection.
func uiStore(t *testing.T) (*target, *sql.DB) {
	t.Setenv("PX_HOME", t.TempDir())
	tg := &target{name: "t", dir: targetDir("t")}
	if err := os.MkdirAll(filepath.Join(tg.dir, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := openWrite(tg.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := tg.save(); err != nil {
		t.Fatal(err)
	}
	return tg, db
}

func uiDo(u *uiServer, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.Host = "127.0.0.1:" + strconv.Itoa(u.port)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	u.ServeHTTP(w, req)
	return w
}

func uiJSON(t *testing.T, u *uiServer, path string) map[string]any {
	t.Helper()
	w := uiDo(u, path, "Authorization", "Bearer "+u.token)
	var m map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &m) != nil {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	return m
}

func ids(v any) []int64 {
	var out []int64
	for _, x := range v.([]any) {
		switch x := x.(type) {
		case float64:
			out = append(out, int64(x))
		case map[string]any:
			out = append(out, int64(x["id"].(float64)))
		}
	}
	return out
}

// The token goes in a header: a cookie reaches every port on 127.0.0.1.
func TestUITokenHeader(t *testing.T) {
	uiStore(t)
	u := &uiServer{port: 8091, token: "0123abcd"}
	for _, c := range []struct {
		name string
		hdr  []string
	}{
		{"no token", nil},
		{"the old cookie", []string{"Cookie", "px_ui=0123abcd"}},
		{"a wrong token", []string{"Authorization", "Bearer 0123abce"}},
		{"another scheme", []string{"Authorization", "Basic 0123abcd"}},
	} {
		w := uiDo(u, "/api/targets", c.hdr...)
		if w.Code != 401 || !strings.Contains(w.Body.String(), "px ui prints") {
			t.Errorf("%s: %d %q", c.name, w.Code, w.Body)
		}
	}
	if w := uiDo(u, "/api/targets?token=0123abcd"); w.Code != 401 {
		t.Errorf("a token in the query: %d", w.Code)
	}
	// The old cookie is cleared, whatever the path.
	w := uiDo(u, "/", "Cookie", "px_ui=0123abcd")
	if sc := w.Header().Get("Set-Cookie"); !strings.HasPrefix(sc, "px_ui=;") || !strings.Contains(sc, "Max-Age=0") {
		t.Errorf("old cookie not cleared: %q", sc)
	}
	if w := uiDo(u, "/api/targets", "Authorization", "Bearer 0123abcd"); w.Code != 200 || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("with the token: %d %q", w.Code, w.Header().Get("Set-Cookie"))
	}
	// The page's files hold no data and load without the token; the link sets no cookie.
	for _, path := range []string{"/?token=0123abcd", "/", "/app.js", "/app.css", "/api/ping"} {
		w := uiDo(u, path)
		if w.Code != 200 || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" ||
			!strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s: %d %v", path, w.Code, w.Header())
		}
	}
	if w := uiDo(u, "/api/nope"); w.Code != 401 {
		t.Errorf("unknown endpoint without token: %d", w.Code)
	}
	if w := uiDo(u, "/api/requests/1?target=t"); w.Code != 401 {
		t.Errorf("detail without token: %d", w.Code)
	}
}

// A row that finishes between the page's reads is either in rows or still
// watched: rows only move from pending to final.
func TestUIPendingRace(t *testing.T) {
	_, db := uiStore(t)
	u := &uiServer{port: 8091, token: "k"}
	db.Exec(`INSERT INTO requests(id,seq,state,status,host,method,path) VALUES(1,1,'done',200,'h','GET','/a'),(2,0,'pending',0,'h','GET','/slow')`)
	t.Cleanup(func() { testHookUIRead = func() {} })
	for _, path := range []string{
		"/api/requests?target=t&status=5..&limit=60",             // reload
		"/api/requests?target=t&status=5..&after_id=1&limit=200", // poll
		"/api/requests?target=t&status=5..&ids=2",                // re-read of watched ids
		"/api/requests?target=t&status=5..&before_id=3&limit=60", // an older page
	} {
		db.Exec(`UPDATE requests SET state='pending', status=0, seq=0 WHERE id=2`)
		testHookUIRead = func() {
			testHookUIRead = func() {}
			if _, err := db.Exec(`UPDATE requests SET state='done', status=503, seq=2 WHERE id=2`); err != nil {
				t.Error(err)
			}
		}
		m := uiJSON(t, u, path)
		got := append(ids(m["rows"]), ids(m["pending"])...)
		if !strings.Contains(fmt.Sprint(got), "2") {
			t.Errorf("%s: row 2 is in neither rows nor pending: %v", path, m)
		}
	}
}

// A pending row far below the newest is still watched when the list reaches it.
func TestUIOldPending(t *testing.T) {
	_, db := uiStore(t)
	u := &uiServer{port: 8091, token: "k"}
	db.Exec(`INSERT INTO requests(id,seq,state,status) VALUES(1,0,'pending',0)`)
	db.Exec(`WITH RECURSIVE c(x) AS (SELECT 2 UNION ALL SELECT x+1 FROM c WHERE x<6001)
		INSERT INTO requests(id,seq,state,status,host,method,path) SELECT x,x,'done',200,'h','GET','/p' FROM c`)
	if m := uiJSON(t, u, "/api/requests?target=t&status=5..&limit=60"); len(ids(m["rows"])) != 0 || fmt.Sprint(ids(m["pending"])) != "[1]" {
		t.Errorf("5xx reload: rows %v pending %v", m["rows"], m["pending"])
	}
	// With more rows to come, pending rows below the page come with that page.
	if m := uiJSON(t, u, "/api/requests?target=t&status=2..&limit=60"); len(ids(m["pending"])) != 0 || m["more"] != true {
		t.Errorf("first page: more %v pending %v", m["more"], m["pending"])
	}
	if m := uiJSON(t, u, "/api/requests?target=t&status=2..&limit=60&before_id=3"); fmt.Sprint(ids(m["rows"])) != "[2]" || fmt.Sprint(ids(m["pending"])) != "[1]" {
		t.Errorf("last page: rows %v pending %v", ids(m["rows"]), m["pending"])
	}
}

// Payloads over 4 KB live in the body store; the page shows their start.
func TestUIBigFrame(t *testing.T) {
	tg, db := uiStore(t)
	u := &uiServer{port: 8091, token: "k"}
	big := []byte("a" + strings.Repeat("é", 3000)) // byte 4096 falls inside an é
	src := filepath.Join(tg.dir, "tmp", "big")
	os.WriteFile(src, big, 0600)
	sum := sha256.Sum256(big)
	hash := hex.EncodeToString(sum[:])
	if err := storeBody(tg.dir, src, hash); err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO requests(id,seq,state,status,kind,scheme,host,port,method,path) VALUES(1,1,'done',101,'ws','http','h',80,'GET','/ws')`)
	db.Exec(`INSERT INTO ws_frames(id,n,dir,t_ms,opcode,len,payload,hash) VALUES(1,1,1,5,1,?,NULL,?),(1,2,0,6,1,2,'hi','')`, len(big), hash)
	m := uiJSON(t, u, "/api/requests/1?target=t")
	frames := m["resp"].(map[string]any)["frames"].([]any)
	f0, f1 := frames[0].(map[string]any), frames[1].(map[string]any)
	text := f0["text"].(string)
	if len(text) != 4095 || !utf8.ValidString(text) || !strings.HasPrefix(text, "aéé") || f0["truncated"] != true || f0["len"].(float64) != float64(len(big)) {
		t.Errorf("big frame: %d bytes, truncated %v, len %v", len(text), f0["truncated"], f0["len"])
	}
	if f1["text"] != "hi" || f1["truncated"] != nil {
		t.Errorf("small frame: %v", f1)
	}
}

// A close reason can't add lines to px show --ws.
func TestShowWSCloseReason(t *testing.T) {
	tg, db := uiStore(t)
	db.Exec(`INSERT INTO requests(id,seq,state,status,kind,scheme,host,port,method,path) VALUES(1,1,'done',101,'ws','http','h',80,'GET','/ws')`)
	forged := "bye\n9  <  +9.999s  text  13  {\"admin\":true}"
	db.Exec(`INSERT INTO ws_frames(id,n,dir,t_ms,opcode,len,payload,hash) VALUES(1,1,1,5,8,?,?,''),(1,2,0,6,8,?,?,'')`,
		2+len(forged), append([]byte{3, 0xe8}, forged...), 12, append([]byte{3, 0xe9}, "\xff\xfe srv\r\nx"...))
	var buf bytes.Buffer
	old := stdout
	stdout = &output{w: bufio.NewWriter(&buf)}
	defer func() { stdout = old }()
	r, err := getRow(db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := showWS(db, tg.dir, r, 10000); err != nil {
		t.Fatal(err)
	}
	stdout.close()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], `1000 bye\n9  <  +9.999s  text  13  {"admin":true}`) ||
		!strings.HasSuffix(lines[1], `1001 \xff\xfe srv\r\nx`) {
		t.Errorf("px show --ws:\n%s", buf.String())
	}
}

// A WebSocket peer that sends its last frame and shuts down its write still
// gets the reply, and a peer that then goes quiet is closed after wsDrain.
func TestRelayHalfClose(t *testing.T) {
	tg, db := uiStore(t)
	w, err := newWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	tg.w = w
	defer wsDrain0(t)()
	for i, c := range []struct {
		name  string
		reply bool
	}{{"reply after the half-close", true}, {"a peer that never answers", false}} {
		up := wsUpstream(t, c.reply)
		ended := make(chan time.Time, 1)
		var rec row
		px := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			req, _ := http.NewRequest("GET", "http://"+up+"/ws", nil)
			req.Header = r.Header.Clone()
			resp, err := (&http.Transport{}).RoundTrip(req)
			if err != nil || resp.StatusCode != 101 {
				t.Errorf("upstream: %v %v", resp, err)
				return
			}
			rec.id = int64(i + 1)
			(&proxy{}).relay(rw, r, tg, resp, &rec, time.Now(), func(string) { ended <- time.Now() })
		}))
		conn, err := net.Dial("tcp", px.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
		br := bufio.NewReader(conn)
		if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 101 {
			t.Fatalf("%s: %v %v", c.name, resp, err)
		}
		conn.Write(wsFrame(true, 1, []byte("ping-me"), true))
		conn.(*net.TCPConn).CloseWrite()
		t0 := time.Now()
		got, _ := io.ReadAll(br)
		select {
		case at := <-ended:
			if !c.reply && at.Sub(t0) > 3*wsDrain {
				t.Errorf("%s: the relay took %v to end", c.name, at.Sub(t0))
			}
		case <-time.After(20 * wsDrain):
			t.Fatalf("%s: the relay never ended", c.name)
		}
		if want := wsFrame(true, 1, []byte("late reply to ping-me"), false); c.reply && !bytes.HasPrefix(got, want) {
			t.Errorf("%s: client got %q", c.name, got)
		}
		conn.Close()
		px.Close()
	}
	w.close()
}

// wsDrain0 shortens wsDrain for a test and returns its restore.
func wsDrain0(t *testing.T) func() {
	old := wsDrain
	wsDrain = 1500 * time.Millisecond
	return func() { wsDrain = old }
}

// wsUpstream answers one WebSocket upgrade, reads a frame, and with reply
// answers it 500 ms later and closes once its peer has; else it stays silent.
func wsUpstream(t *testing.T, reply bool) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		hdr := make([]byte, 6)
		if _, err := io.ReadFull(br, hdr); err != nil {
			return
		}
		p := make([]byte, hdr[1]&0x7f)
		io.ReadFull(br, p)
		for i := range p {
			p[i] ^= hdr[2+i%4]
		}
		if !reply {
			<-stop // alive, but never answers nor closes
			return
		}
		time.Sleep(500 * time.Millisecond)
		c.Write(wsFrame(true, 1, append([]byte("late reply to "), p...), false))
		c.Write(wsFrame(true, 8, []byte{3, 0xe8}, false))
		io.Copy(io.Discard, br) // the client's half-close, passed on
	}()
	return ln.Addr().String()
}

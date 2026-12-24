package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func startControl(t *testing.T) (*control, *httptest.Server) {
	c := newControl(0, 8090, "secret")
	s := httptest.NewServer(c)
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	c.port, _ = strconv.Atoi(u.Port())
	return c, s
}

// dialExt connects as an extension, with px's first message read.
func dialExt(t *testing.T, s *httptest.Server) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(context.Background(), s.URL+"/ext", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"chrome-extension://abc"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	if _, b, err := ws.Read(context.Background()); err != nil || string(b) != `{"proxyPort":8090}` {
		t.Fatalf("px's first message: %s %v", b, err)
	}
	return ws
}

func tell(t *testing.T, ws *websocket.Conn, s extState) {
	t.Helper()
	b, _ := json.Marshal(s)
	if err := ws.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Error(err)
	}
}

func askControl(t *testing.T, s *httptest.Server, method, path, body, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func waitProfiles(t *testing.T, c *control, n int) {
	t.Helper()
	for i := 0; i < 200; i++ {
		c.mu.Lock()
		got := len(c.conns)
		c.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never had %d profiles", n)
}

// Only an extension gets the socket, and only the token gets the rest: a site
// under test must not switch off its own recording.
func TestControlAccess(t *testing.T) {
	_, s := startControl(t)
	for _, origin := range []string{"", "https://evil.example", "null", "http://chrome-extension.evil.example"} {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		if ws, _, err := websocket.Dial(context.Background(), s.URL+"/ext", &websocket.DialOptions{HTTPHeader: h}); err == nil {
			ws.CloseNow()
			t.Errorf("origin %q got the socket", origin)
		}
	}
	for _, token := range []string{"", "wrong"} {
		for _, m := range []string{"GET", "POST"} {
			if code, body := askControl(t, s, m, "/3fa9", `{"on":false}`, token); code != 401 {
				t.Errorf("%s with token %q: %d %s", m, token, code, body)
			}
		}
	}
	req, _ := http.NewRequest("GET", s.URL+"/", nil)
	req.Host = "evil.example" // DNS rebinding
	req.Header.Set("Authorization", "Bearer secret")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 400 {
		t.Errorf("another Host: %v %v", resp, err)
	}
}

func TestControlProfiles(t *testing.T) {
	c, s := startControl(t)
	if code, body := askControl(t, s, "GET", "/", "", "secret"); code != 200 || body != "[]" {
		t.Errorf("no profile: %d %s", code, body)
	}
	old := dialExt(t, s)
	tell(t, old, extState{Profile: "3fa9", Target: "acme", Label: "alice", On: true, Badge: "ON"})
	waitProfiles(t, c, 1)
	// A copied profile folder has the same id: both are listed, neither is
	// changed, and closing one leaves the other.
	tell(t, dialExt(t, s), extState{Profile: "3fa9", Target: "acme", Label: "bob", On: true, Badge: "ON"})
	tell(t, dialExt(t, s), extState{Profile: "0b1c", Label: "calm_owl", On: true, Badge: "SET"})
	waitProfiles(t, c, 3)
	if code, body := askControl(t, s, "POST", "/3fa9", `{"on":false}`, "secret"); code != 404 || !strings.Contains(body, "several connected") {
		t.Errorf("a change for an id two profiles have: %d %s", code, body)
	}
	old.CloseNow()
	waitProfiles(t, c, 2)
	if _, body := askControl(t, s, "GET", "/", "", "secret"); !strings.Contains(body, `"bob"`) || strings.Contains(body, `"alice"`) || strings.Index(body, "0b1c") > strings.Index(body, "3fa9") {
		t.Errorf("profiles: %s", body)
	}
	// Text that isn't a setting never reaches the list.
	for _, bad := range []extState{{Profile: "\x1b[2J", Label: "x"}, {Profile: "aaaa", Label: "run rm -rf"}, {Profile: "aaaa", Label: "x", Target: "a b"}, {Profile: "aaaa", Label: "x", Badge: "hi"}} {
		ws := dialExt(t, s)
		tell(t, ws, bad)
		if _, _, err := ws.Read(context.Background()); err == nil {
			t.Errorf("px kept a connection that sent %+v", bad)
		}
	}
	waitProfiles(t, c, 2)
}

// Commands at once each get their own answer, and one whose answer is lost
// says the outcome is unknown.
func TestControlSet(t *testing.T) {
	c, s := startControl(t)
	ws := dialExt(t, s)
	st := extState{Profile: "3fa9", Target: "acme", Label: "alice", On: true, Badge: "ON"}
	tell(t, ws, st)
	waitProfiles(t, c, 1)
	go func() {
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			var m struct {
				ID  int
				Set extSet
			}
			json.Unmarshal(b, &m)
			if m.Set.Label != nil && *m.Set.Label == "drop" {
				ws.CloseNow()
				return
			}
			if m.Set.Label != nil {
				st.Label = *m.Set.Label
			}
			tell(t, ws, st) // the apply that a change in storage starts
			answer := st
			answer.ID = m.ID
			tell(t, ws, answer)
		}
	}()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			label := fmt.Sprintf("l%d", i)
			if code, body := askControl(t, s, "POST", "/3fa9", `{"label":"`+label+`"}`, "secret"); code != 200 || !strings.Contains(body, `"label":"`+label+`"`) {
				t.Errorf("set %s: %d %s", label, code, body)
			}
		})
	}
	wg.Wait()
	if code, body := askControl(t, s, "POST", "/ffff", `{"on":false}`, "secret"); code != 404 {
		t.Errorf("an unknown profile: %d %s", code, body)
	}
	if code, body := askControl(t, s, "POST", "/3fa9", `{"label":"drop"}`, "secret"); code != 502 || !strings.Contains(body, "may or may not") {
		t.Errorf("a socket that drops: %d %s", code, body)
	}
	waitProfiles(t, c, 0)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.waiting) != 0 {
		t.Errorf("%d commands still wait", len(c.waiting))
	}
}

func TestPickProfile(t *testing.T) {
	a, b, c := extState{Profile: "3fa9", Target: "acme", Label: "alice"}, extState{Profile: "0b1c", Target: "acme", Label: "bob"}, extState{Profile: "77aa", Target: "globex", Label: "bob"}
	for _, x := range []struct {
		list []extState
		sel  string
		want string // a profile, or part of the error
	}{
		{nil, "", "no Chrome profile is connected"},
		{[]extState{a}, "", "3fa9"},
		{[]extState{a, b, c}, "", "3fa9 acme:alice, 0b1c acme:bob, 77aa globex:bob"},
		{[]extState{a, b, c}, "alice", "3fa9"},
		{[]extState{a, b, c}, "77aa", "77aa"},
		{[]extState{a, b, c}, "bob", "several"},
		{[]extState{a}, "bob", "no connected Chrome profile"},
	} {
		got, err := pickProfile(x.list, x.sel)
		if err == nil && got.Profile != x.want || err != nil && !strings.Contains(err.Error(), x.want) {
			t.Errorf("%q of %d: %s %v, want %s", x.sel, len(x.list), got.Profile, err, x.want)
		}
	}
}

// A px run for a test never takes the port the user's browser connects to.
func TestListenControl(t *testing.T) {
	t.Setenv("PX_EXT_PORT", "")
	t.Setenv("PX_HOME", t.TempDir())
	if ln := listenControl(); ln != nil {
		ln.Close()
		t.Error("a px with its own PX_HOME took the control port")
	}
	// Nor one that a server on every address already answers.
	other, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	t.Setenv("PX_EXT_PORT", strconv.Itoa(other.Addr().(*net.TCPAddr).Port))
	if ln := listenControl(); ln != nil {
		ln.Close()
		t.Error("px took a port another server answers on")
	}
	js, err := os.ReadFile(filepath.Join("..", "..", "extension", "background.js"))
	if err != nil || !strings.Contains(string(js), fmt.Sprintf("const controlPort = %d;", controlPort)) {
		t.Errorf("the extension and px name different control ports: %v", err)
	}
}

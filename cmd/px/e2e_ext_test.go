//go:build e2e

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeExt connects to p as the extension of one profile and applies what px
// ext set sends, until the test ends.
func fakeExt(p *pxi, s extState) {
	p.t.Helper()
	ctx := context.Background()
	ws, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/ext", p.ext), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"chrome-extension://abc"}}})
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { ws.CloseNow() })
	send := func() {
		b, _ := json.Marshal(s)
		ws.Write(ctx, websocket.MessageText, b)
	}
	send()
	go func() {
		for {
			_, b, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var m struct {
				ID  int
				Set *extSet
			}
			if json.Unmarshal(b, &m); m.Set == nil {
				continue
			}
			if m.Set.Target != nil {
				s.Target = *m.Set.Target
			}
			if m.Set.Label != nil {
				s.Label = *m.Set.Label
			}
			if m.Set.On != nil {
				s.On = *m.Set.On
			}
			if m.Set.Fallback != nil {
				s.Fallback = *m.Set.Fallback
			}
			s.ID = m.ID
			send()
		}
	}()
}

func TestExt(t *testing.T) {
	p := startPx(t)
	const head = "PROFILE  TARGET  LABEL  PROXY  FALLBACK  BADGE\n"
	if out, errs, code := p.px("ext"); out != "" || code != 0 || !strings.Contains(errs, "no Chrome profile is connected") {
		t.Errorf("px ext with none: %d %q %q", code, out, errs)
	}
	fails := func(want string, args ...string) {
		t.Helper()
		if out, errs, code := p.px(append([]string{"ext"}, args...)...); code != 2 || out != "" || !strings.Contains(errs, want) {
			t.Errorf("px ext %v: exit %d %q %q, want %q", args, code, out, errs, want)
		}
	}
	fails("no Chrome profile is connected", "set", "--label", "bob")
	fakeExt(p, extState{Profile: "3fa9", Target: "t", Label: "alice", On: true, Badge: "ON"})
	for i := 0; i < 100 && !strings.Contains(p.pxOK("ext"), "3fa9"); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if out := p.pxOK("ext"); out != head+"3fa9  t  alice  on  off  ON\n" {
		t.Errorf("px ext:\n%s", out)
	}
	fails("no target nope: px target add nope", "set", "--target", "nope")
	fails("bad label", "set", "--label", "a@b")
	fails("--proxy takes on or off", "set", "--proxy", "yes")
	fails("nothing to change", "set")
	fails("--target NAME", "set", "-t", "t")
	fails("px ext set changes settings", "--label", "bob")
	fails("no connected Chrome profile", "set", "carol", "--label", "bob")
	fails("empty PROFILE", "set", "", "--proxy", "off")

	// A stream that is open as alice outlives the change, and px says so.
	hold := make(chan struct{})
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-hold
	}), false)
	defer close(hold)
	resp, err := p.client("alice", false).Get(s.URL + "/chat")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(300 * time.Millisecond) // the writer commits every 100 ms
	out, errs, code := p.px("ext", "set", "--label", "bob", "--fallback", "on")
	if code != 0 || out != head+"3fa9  t  bob  on  on  ON\n" || !strings.Contains(errs, "1 still open as t:alice") {
		t.Errorf("px ext set: exit %d\n%s%s", code, out, errs)
	}
	if ids := strings.TrimSpace(p.pxOK("ls", "-t", "t", "--label", "alice", "--pending", "--ids")); ids != "1" {
		t.Errorf("the command px names lists %q", ids)
	}
	if out, errs, _ := p.px("ext", "set", "bob", "--proxy", "off"); !strings.Contains(out, "  bob  off  on  ") || strings.Contains(errs, "still open") {
		t.Errorf("px ext set --proxy off:\n%s%s", out, errs)
	}
	p.stop()
	fails("px is not running", "set", "--label", "x")

	// px start says when it couldn't open the control port.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	p.ext = busy.Addr().(*net.TCPAddr).Port
	_, errs, code = p.px("start", "--port", strconv.Itoa(freePort(t)))
	defer p.px("stop")
	if code != 0 || !strings.Contains(errs, "doesn't serve the Chrome extension") {
		t.Errorf("px start with the control port taken: exit %d %q", code, errs)
	}
	fails("doesn't serve the Chrome extension", "set", "--label", "x")
}

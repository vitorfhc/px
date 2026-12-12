//go:build e2e

package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestWebSocket(t *testing.T) {
	p := startPx(t, "--no-mirror")
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(64 << 20)
		ctx := r.Context()
		for i := 0; i < 101; i++ {
			typ, msg, err := c.Read(ctx)
			if err != nil {
				return
			}
			if err := c.Write(ctx, typ, append([]byte("re: "), msg...)); err != nil {
				return
			}
		}
		c.Close(websocket.StatusNormalClosure, "bye")
	}), false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "wss"+strings.TrimPrefix(s.URL, "https")+"/ws", &websocket.DialOptions{
		HTTPClient: p.client("wsclient", false), CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(64 << 20)
	if !strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatalf("no permessage-deflate: %v", resp.Header)
	}
	// Repeated text makes context takeover matter: later messages refer back.
	msg := func(i int) []byte {
		return []byte(fmt.Sprintf("message %03d %s", i, strings.Repeat("context takeover keeps the window ", 8)))
	}
	for i := 0; i < 100; i++ {
		typ := websocket.MessageText
		if i%2 == 1 {
			typ = websocket.MessageBinary
		}
		if err := c.Write(ctx, typ, msg(i)); err != nil {
			t.Fatal(err)
		}
		gt, got, err := c.Read(ctx)
		if err != nil || gt != typ || !bytes.Equal(got, append([]byte("re: "), msg(i)...)) {
			t.Fatalf("echo %d: %v %q", i, err, got)
		}
	}
	// 6 MB, compressed with context takeover: past 4 MB a payload streams through a file.
	big := strings.Repeat("big message over the spill size ", 6<<20/32)
	if err := c.Write(ctx, websocket.MessageText, []byte(big)); err != nil {
		t.Fatal(err)
	}
	if _, got, err := c.Read(ctx); err != nil || string(got) != "re: "+big {
		t.Fatalf("big echo: %v, %d bytes", err, len(got))
	}
	c.Read(ctx) // the server's close
	c.CloseNow()
	id := p.lastID()
	out := p.pxOK("show", id, "--ws", "--max", "999999999")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 200 {
		t.Fatalf("%d frames recorded:\n%s", len(lines), out)
	}
	for i := 0; i < 100; i++ {
		op := "text"
		if i%2 == 1 {
			op = "binary"
		}
		o, in := strings.Fields(lines[2*i]), strings.Fields(lines[2*i+1])
		if o[1] != ">" || o[3] != op || !strings.Contains(lines[2*i], string(msg(i))) {
			t.Errorf("frame %d out: %s", 2*i, lines[2*i])
		}
		if in[1] != "<" || in[3] != op || !strings.Contains(lines[2*i+1], "re: "+string(msg(i))) {
			t.Errorf("frame %d in: %s", 2*i+1, lines[2*i+1])
		}
	}
	if !strings.HasSuffix(lines[200], "  text  6291456  "+big) || !strings.HasSuffix(lines[201], "  text  6291460  re: "+big) {
		t.Errorf("big frames: %.100s / %.100s", lines[200], lines[201])
	}
	if !strings.Contains(out, "close  ") || !strings.Contains(out, "1000 bye") {
		t.Errorf("no close frame:\n%s", lines[len(lines)-1])
	}
	def, errs, _ := p.px("show", id, "--ws")
	if len(def) > 2200 || !strings.Contains(def, "chars: --max ") {
		t.Errorf("default --ws output %d chars: %s", len(def), errs)
	}
	if ls := p.pxOK("ls", "--ws"); !strings.Contains(ls, " 101  ws  ") {
		t.Errorf("ls --ws:\n%s", ls)
	}
}

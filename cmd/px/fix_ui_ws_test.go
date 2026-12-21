//go:build e2e

package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// readWSFrame reads one frame, unmasking it.
func readWSFrame(r io.Reader) (byte, []byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(r, h); err != nil {
		return 0, nil, err
	}
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		b := make([]byte, 2)
		io.ReadFull(r, b)
		n = uint64(binary.BigEndian.Uint16(b))
	case 127:
		b := make([]byte, 8)
		io.ReadFull(r, b)
		n = binary.BigEndian.Uint64(b)
	}
	var key []byte
	if h[1]&0x80 != 0 {
		key = make([]byte, 4)
		io.ReadFull(r, key)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	if key != nil {
		for i := range p {
			p[i] ^= key[i%4]
		}
	}
	return h[0] & 0x0f, p, nil
}

// A client that sends a frame and shuts down its write gets the server's
// later reply, over plain HTTP, a plain CONNECT tunnel and TLS: SPEC's
// "relay the bytes both ways untouched" includes the half-close.
func TestWebSocketHalfClose(t *testing.T) {
	p := startPx(t, "--no-mirror")
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		brw.Flush()
		_, msg, err := readWSFrame(brw)
		if err != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
		c.Write(wsFrame(true, 1, append([]byte("late reply to "), msg...), false))
		c.Write(wsFrame(true, 8, []byte{3, 0xe8}, false))
		io.Copy(io.Discard, brw) // until the client's half-close arrives
	})
	plain, secure := httptest.NewServer(h), httptest.NewTLSServer(h)
	defer plain.Close()
	defer secure.Close()
	upgrade := "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"
	auth := "Proxy-Authorization: Basic " + basic(p.name, "halfclose") + "\r\n"
	dial := func() net.Conn {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, mode := range []string{"absolute-form", "CONNECT", "CONNECT with TLS"} {
		var c net.Conn
		var br *bufio.Reader
		var closeWrite func() error
		switch mode {
		case "absolute-form":
			host := strings.TrimPrefix(plain.URL, "http://")
			c = dial()
			fmt.Fprintf(c, "GET http://%s/ws HTTP/1.1\r\nHost: %s\r\n%s%s", host, host, auth, upgrade)
			closeWrite = c.(*net.TCPConn).CloseWrite
		case "CONNECT":
			host := strings.TrimPrefix(plain.URL, "http://")
			c = dial()
			fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", host, host, auth)
			br = bufio.NewReader(c)
			if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 200 {
				t.Fatalf("CONNECT: %v %v", resp, err)
			}
			fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: %s\r\n%s", host, upgrade)
			closeWrite = c.(*net.TCPConn).CloseWrite
		default:
			host := strings.TrimPrefix(secure.URL, "https://")
			tc := p.tunnel(t, "halfclose", host, []string{"http/1.1"})
			c = tc
			fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: %s\r\n%s", host, upgrade)
			closeWrite = tc.CloseWrite // a close_notify
		}
		if br == nil {
			br = bufio.NewReader(c)
		}
		if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 101 {
			t.Fatalf("%s: upgrade: %v %v", mode, resp, err)
		}
		c.Write(wsFrame(true, 1, []byte("ping-me"), true))
		if err := closeWrite(); err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		var got []string
		for {
			op, msg, err := readWSFrame(br)
			if err != nil {
				break
			}
			got = append(got, fmt.Sprintf("%d %q", op, msg))
		}
		c.Close()
		if want := `1 "late reply to ping-me"`; len(got) == 0 || got[0] != want {
			t.Errorf("%s: after the half-close the client got %v, want %s first", mode, got, want)
		}
		id := p.lastID()
		if out := p.pxOK("show", id, "--ws"); !strings.Contains(out, "late reply to ping-me") || !strings.Contains(out, "close") {
			t.Errorf("%s: px recorded:\n%s", mode, out)
		}
	}
}

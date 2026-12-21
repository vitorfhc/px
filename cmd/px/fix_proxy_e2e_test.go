//go:build e2e

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// What fails is still recorded whole: a body to a dead host, through a
// tunnel and the plain proxy (#7), and an h2-only client's request to a dead
// host (#10). OPTIONS * gets a row like any request (#17).
func TestFixRecorded(t *testing.T) {
	p := startPx(t)
	dead := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	body := "user=admin&password=hunter2"
	check := func(what string, resp *http.Response, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 502 {
			t.Errorf("%s: %d", what, resp.StatusCode)
		}
		if b := p.pxOK("body", p.lastID(), "--req"); b != body {
			t.Errorf("%s: recorded request body %q", what, b)
		}
	}
	tc := p.tunnel(t, "a", dead, []string{"http/1.1"})
	fmt.Fprintf(tc, "POST /login HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n%s", dead, len(body), body)
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	check("tunnel", resp, err)

	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "POST http://%s/login HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\nContent-Length: %d\r\n\r\n%s",
		dead, dead, basic(p.name, "a"), len(body), body)
	resp, err = http.ReadResponse(bufio.NewReader(c), nil)
	check("plain proxy", resp, err)

	tc = p.tunnel(t, "a", dead, []string{"h2"})
	var protos http.Protocols
	protos.SetHTTP2(true)
	tr := &http.Transport{Protocols: &protos, DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return tc, nil }}
	cc, err := tr.NewClientConn(context.Background(), "https", dead)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	req, _ := http.NewRequest("GET", "https://"+dead+"/h2", nil)
	if resp, err := cc.RoundTrip(req); err != nil || resp.StatusCode != 502 {
		t.Errorf("h2-only client, dead host: %v %v", resp, err)
	}
	p.lastID()
	if out := p.pxOK("ls", "--limit", "1"); !strings.Contains(out, "GET 502") || !strings.Contains(out, "  error  ") || !strings.Contains(out, "/h2") {
		t.Errorf("h2-only client, dead host:\n%s", out)
	}

	s := httptest.NewUnstartedServer(http.HandlerFunc(echoHandler))
	s.Config.DisableGeneralOptionsHandler = true
	s.StartTLS()
	defer s.Close()
	host := strings.TrimPrefix(s.URL, "https://")
	tc = p.tunnel(t, "a", host, []string{"http/1.1"})
	fmt.Fprintf(tc, "OPTIONS * HTTP/1.1\r\nHost: %s\r\n\r\n", host)
	resp, err = http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	var e echoed
	json.NewDecoder(resp.Body).Decode(&e)
	io.Copy(io.Discard, resp.Body)
	if e.Method != "OPTIONS" || e.URI != "*" {
		t.Errorf("OPTIONS * arrived as %s %q", e.Method, e.URI)
	}
	p.lastID()
	if out := p.pxOK("ls", "--limit", "1"); !strings.Contains(out, "OPTIONS 200") {
		t.Errorf("OPTIONS * row:\n%s", out)
	}
}

//go:build e2e

package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// px env prints false on a flag it can't parse too, so eval "$(px env ...)"
// && curl stops instead of going around px.
func TestEnvFalseOnFlagError(t *testing.T) {
	p := &pxi{t: t, home: newHome(t)}
	for _, args := range [][]string{{"env", "-t", "t", "--lable", "me"}, {"env", "--label"}, {"-t", "t", "env", "--nope"}} {
		if out, errs, code := p.px(args...); code != 2 || out != "false\n" || !strings.Contains(errs, "px env --help") {
			t.Errorf("px %v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
}

// --limit takes 1 or more; --after-id and --before-id together give the
// ids between them.
func TestLimitAndIDBounds(t *testing.T) {
	p := startPx(t, "--no-mirror")
	s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	c := p.client("a", true)
	for _, path := range []string{"/1", "/2", "/3", "/4", "/5"} {
		resp, err := c.Get(s.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	p.lastID()
	for _, args := range [][]string{{"ls", "--limit", "0"}, {"ls", "--limit", "-1"}, {"ls", "--follow", "1s", "--limit", "0"}, {"hosts", "--limit", "0"}} {
		if out, errs, code := p.px(args...); code != 2 || out != "" || !strings.Contains(errs, "use 1 or more") {
			t.Errorf("px %v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
	if out, errs, _ := p.px("ls", "--ids", "--after-id", "1", "--before-id", "5"); out != "2\n3\n4\n" || !strings.Contains(errs, "3 shown") {
		t.Errorf("--after-id 1 --before-id 5: %q %s", out, errs)
	}
	if out, _, _ := p.px("ls", "--ids", "--after-id", "1", "--before-id", "5", "--limit", "2"); out != "2\n3\n" {
		t.Errorf("--after-id 1 --before-id 5 --limit 2: %q", out)
	}
}

// --follow matches --host and --not-host on hosts first seen while it runs,
// as when an agent asks for a click on a new subdomain.
func TestFollowNewHost(t *testing.T) {
	for _, c := range []struct {
		flag, pattern string
		want, not     string
	}{
		{"--host", "localhost", "/new-host", "/old-host"},
		{"--not-host", "localhost", "/old-host", "/new-host"},
	} {
		p := startPx(t, "--no-mirror")
		s := tlsServer(t, http.HandlerFunc(echoHandler), true)
		u, _ := url.Parse(s.URL)
		cl := p.client("a", true)
		get := func(base, path string) {
			resp, err := cl.Get(base + path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		get(s.URL, "/seen") // 127.0.0.1 is in the store; localhost isn't yet
		p.lastID()
		done := make(chan string)
		go func() {
			out, _, _ := p.px("ls", "--follow", "5s", "--limit", "1", c.flag, c.pattern)
			done <- out
		}()
		time.Sleep(700 * time.Millisecond)
		local := "https://localhost:" + u.Port()
		if c.flag == "--host" {
			get(s.URL, c.not)
			get(local, c.want)
		} else {
			get(local, c.not)
			get(s.URL, c.want)
		}
		if out := <-done; !strings.Contains(out, c.want) || strings.Contains(out, c.not) {
			t.Errorf("ls --follow %s %s: %q", c.flag, c.pattern, out)
		}
	}
}

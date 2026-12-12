//go:build e2e

package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrune(t *testing.T) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "body of "+r.URL.Path)
	}), true)
	p := startPx(t)
	c := p.client("me", true)
	for _, path := range []string{"/old", "/keep"} {
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	p.lastID()
	if _, errs, code := p.px("prune", "-i", "t", "--path", "old"); code != 2 || !strings.Contains(errs, "is running: px stop t") {
		t.Fatalf("prune on a running instance: exit %d %s", code, errs)
	}
	p.stop()
	if _, _, code := p.px("prune", "-i", "t"); code != 2 {
		t.Fatalf("prune without --before or a filter: exit %d", code)
	}
	bodies := func() int {
		n := 0
		filepath.Walk(filepath.Join(p.home, "instances", "t", "bodies"), func(_ string, i os.FileInfo, _ error) error {
			if i != nil && !i.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	before := bodies()
	out := p.pxOK("prune", "-i", "t", "--path", "old", "--dry-run")
	if !strings.Contains(out, "would delete 1 requests, 2 header sets") || bodies() != before {
		t.Fatalf("dry run: %s (%d bodies, was %d)", out, bodies(), before)
	}
	out = p.pxOK("prune", "-i", "t", "--path", "old")
	if !strings.Contains(out, "deleted 1 requests, 2 header sets") || !strings.Contains(out, "in 1 body files") || bodies() != before-1 {
		t.Fatalf("prune: %s (%d bodies, was %d)", out, bodies(), before)
	}
	if out := p.pxOK("prune", "-i", "t", "--before", "1h"); !strings.Contains(out, "deleted 0 requests") {
		t.Fatalf("prune --before 1h: %s", out)
	}
	p.serve()
	if ls := p.pxOK("ls"); strings.Contains(ls, "/old") || !strings.Contains(ls, "/keep") {
		t.Fatalf("ls after prune:\n%s", ls)
	}
}

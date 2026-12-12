//go:build e2e

package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	if _, errs, code := p.px("prune", "-t", "t", "--path", "old"); code != 2 || !strings.Contains(errs, "px is running: px stop, prune, then px start") {
		t.Fatalf("prune while px runs: exit %d %s", code, errs)
	}
	p.stop()
	if _, _, code := p.px("prune", "-t", "t"); code != 2 {
		t.Fatalf("prune without --before or a filter: exit %d", code)
	}
	bodies := func() int {
		n := 0
		filepath.Walk(filepath.Join(p.home, "targets", "t", "bodies"), func(_ string, i os.FileInfo, _ error) error {
			if i != nil && !i.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	before := bodies()
	out := p.pxOK("prune", "-t", "t", "--path", "old", "--dry-run")
	if !strings.Contains(out, "would delete 1 requests, 2 header sets") || bodies() != before {
		t.Fatalf("dry run: %s (%d bodies, was %d)", out, bodies(), before)
	}
	out = p.pxOK("prune", "-t", "t", "--path", "old")
	if !strings.Contains(out, "deleted 1 requests, 2 header sets") || !strings.Contains(out, "in 1 body files") || bodies() != before-1 {
		t.Fatalf("prune: %s (%d bodies, was %d)", out, bodies(), before)
	}
	if out := p.pxOK("prune", "-t", "t", "--before", "1h"); !strings.Contains(out, "deleted 0 requests") {
		t.Fatalf("prune --before 1h: %s", out)
	}
	// While prune holds the lock, nothing reads the last daemon's pid as running.
	lock := filepath.Join(p.home, "lock")
	if b, _ := os.ReadFile(lock); len(b) != 0 {
		t.Fatalf("lock after prune: %q", b)
	}
	lf, err := os.OpenFile(lock, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, errs, code := p.px("stop"); code != 0 || !strings.Contains(errs, "px is not running") {
		t.Errorf("stop during prune: exit %d %s", code, errs)
	}
	if _, errs, code := p.px("start", "--port", "0"); code != 2 || !strings.Contains(errs, "px prune is working: start px when it ends") {
		t.Errorf("start during prune: exit %d %s", code, errs)
	}
	lf.Close()
	p.serve()
	if ls := p.pxOK("ls"); strings.Contains(ls, "/old") || !strings.Contains(ls, "/keep") {
		t.Fatalf("ls after prune:\n%s", ls)
	}
}

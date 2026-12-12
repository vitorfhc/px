package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitTarget(t *testing.T) {
	for _, c := range []struct{ in, path, query string }{
		{"/a|b^c?x=%zz;y=1&z=2", "/a|b^c", "x=%zz;y=1&z=2"},
		{"http://h:8/p?q", "/p", "q"},
		{"http://h:8", "/", ""},
		{"http://h?x=1", "/", "x=1"},
		{"//x", "//x", ""},
	} {
		p, q, _ := splitTarget(c.in)
		if p != c.path || q != c.query {
			t.Errorf("%q: %q %q", c.in, p, q)
		}
	}
}

func TestCuts(t *testing.T) {
	if got := cut(strings.Repeat("é", 10), 4); got != "éééé…+6 chars: --max 10" {
		t.Errorf("cut: %q", got)
	}
	if got, c := cutLine("abcdef", 4); got != "abc…" || !c {
		t.Errorf("cutLine: %q", got)
	}
	if comma(1234567) != "1,234,567" || comma(12) != "12" {
		t.Error("comma")
	}
}

func TestOutputBudget(t *testing.T) {
	var buf bytes.Buffer
	o := &output{w: bufio.NewWriter(&buf), budget: 25}
	o.printf("0123456789\n0123456789\n0123456789\n")
	o.w.Flush()
	if buf.String() != "0123456789\n0123456789\n" || o.more != 11 {
		t.Errorf("budget: %q more=%d", buf.String(), o.more)
	}
}

func TestParseSSE(t *testing.T) {
	evs := parseSSE("event: a\ndata: 1\ndata: 2\n\n: comment\nid: 7\ndata: x\r\n\r\ndata: tail")
	if len(evs) != 3 || evs[0].data != "1\n2" || evs[0].event != "a" || evs[1].id != "7" || evs[1].data != "x" || evs[2].data != "tail" {
		t.Errorf("%+v", evs)
	}
	var got []string
	walkJSON(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "hi"}}}}, "", func(p, s string) {
		got = append(got, p+"="+s)
	})
	if len(got) != 1 || got[0] != "choices.delta.content=hi" {
		t.Errorf("walkJSON: %v", got)
	}
}

func TestDecodeStacked(t *testing.T) {
	var g bytes.Buffer
	w := gzip.NewWriter(&g)
	io.WriteString(w, "hello")
	w.Close()
	r, _, err := decode(bytes.NewReader(g.Bytes()), "identity, gzip")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	if string(b) != "hello" {
		t.Errorf("%q", b)
	}
	if _, _, err := decode(bytes.NewReader(nil), "nope"); err == nil {
		t.Error("unknown encoding decoded")
	}
}

// The writer keeps rows in id order, stamps seq on final states, and
// recovery stores leftover parts and marks pending rows aborted.
func TestWriterAndRecovery(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "tmp"), 0700)
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	a := w.begin(&row{host: "a", method: "GET"}, "Host: a\n")
	b := w.begin(&row{host: "b", method: "GET"}, "Host: b\n")
	s := &sink{path: filepath.Join(dir, "tmp", "1.part")}
	s.write([]byte("body"))
	hash, n := s.store(dir)
	w.finish(row{id: a, state: "done", respHash: hash, respLen: n}, "", func() { os.Remove(s.path) })
	part := filepath.Join(dir, "tmp", "2.part")
	os.WriteFile(part, []byte("partial"), 0600)
	w.close()
	var seq int64
	db.QueryRow("SELECT seq FROM requests WHERE id=?", a).Scan(&seq)
	if seq != 1 {
		t.Errorf("seq %d", seq)
	}
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Error("part kept after commit")
	}
	if err := recoverStore(db, dir); err != nil {
		t.Fatal(err)
	}
	r, err := scanRow(db.QueryRow("SELECT "+rowCols+" FROM requests WHERE id=?", b))
	if err != nil || r.state != "aborted" || r.respLen != 7 || r.seq <= 1 {
		t.Fatalf("%+v %v", r, err)
	}
	rc, err := openBody(dir, r.respHash)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "partial" {
		t.Errorf("%q", got)
	}
	db.Close()
}

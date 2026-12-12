package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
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
	// The budget counts characters, not bytes.
	buf.Reset()
	o = &output{w: bufio.NewWriter(&buf), budget: 25}
	o.printf("ééééééééé\nééééééééé\nééééééééé\n")
	o.w.Flush()
	if buf.String() != "ééééééééé\nééééééééé\n" || o.more != 10 {
		t.Errorf("budget in characters: %q more=%d", buf.String(), o.more)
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

func wsFrame(fin bool, op byte, payload []byte, mask bool) []byte {
	b := []byte{op}
	if fin {
		b[0] |= 0x80
	}
	m := byte(0)
	if mask {
		m = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		b = append(b, m|byte(n))
	case n < 1<<16:
		b = append(b, m|126, byte(n>>8), byte(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, m|127), uint64(n))
	}
	p := append([]byte(nil), payload...)
	if mask {
		key := []byte{1, 2, 3, 4}
		b = append(b, key...)
		for i := range p {
			p[i] ^= key[i%4]
		}
	}
	return append(b, p...)
}

// TestWSFrames feeds frames 7 bytes at a time, so headers and masks split
// across writes, and a 5 MB fragmented message goes through a file.
func TestWSFrames(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "tmp"), 0700)
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w, err := newWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), 5<<16) // 5 MB
	var stream []byte
	for _, f := range [][]byte{
		wsFrame(true, 1, []byte("hello"), true),
		wsFrame(false, 2, big[:2<<20], true),
		wsFrame(true, 9, []byte("p"), true),
		wsFrame(false, 0, big[2<<20:4<<20], true),
		wsFrame(true, 0, big[4<<20:], true),
		wsFrame(true, 1, nil, false),
		wsFrame(true, 1, bytes.Repeat([]byte("x"), 300), false),
	} {
		stream = append(stream, f...)
	}
	orig := append([]byte(nil), stream...)
	d := &wsDir{rec: &wsRec{tg: &target{dir: dir, w: w}, id: 1, start: time.Now()}}
	for i := 0; i < len(stream); i += 7 {
		d.Write(stream[i:min(i+7, len(stream))])
	}
	w.close()
	if !bytes.Equal(stream, orig) {
		t.Fatal("the relayed bytes changed")
	}
	rows, err := db.Query("SELECT opcode, len, payload, hash FROM ws_frames ORDER BY n")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var op, l int
		var payload []byte
		var hash string
		rows.Scan(&op, &l, &payload, &hash)
		if hash != "" {
			rc, err := openBody(dir, hash)
			if err != nil {
				t.Fatal(err)
			}
			payload, _ = io.ReadAll(rc)
			rc.Close()
		}
		got = append(got, fmt.Sprintf("%d %d %x", op, l, sha256.Sum256(payload)))
	}
	rows.Close()
	sum := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	want := []string{"1 5 " + sum([]byte("hello")), "9 1 " + sum([]byte("p")), fmt.Sprintf("2 %d %s", len(big), sum(big)),
		"1 0 " + sum(nil), "1 300 " + sum(bytes.Repeat([]byte("x"), 300))}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("frames:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Errorf("tmp/ keeps %d files", len(left))
	}
}

// The extension gives each Chrome profile its first label from the same words.
func TestRandomLabel(t *testing.T) {
	js, err := os.ReadFile("../../extension/names.js")
	if err != nil {
		t.Fatal(err)
	}
	words := func(name string) []string {
		_, rest, _ := strings.Cut(string(js), "const "+name+" = (")
		list, _, _ := strings.Cut(rest, ").split")
		var w []string
		for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllStringSubmatch(list, -1) {
			w = append(w, q[1])
		}
		return strings.Fields(strings.Join(w, ""))
	}
	if js := words("adjectives"); !slices.Equal(js, adjectives) {
		t.Errorf("names.js adjectives differ from names.go:\n%v\n%v", js, adjectives)
	}
	if js := words("nouns"); !slices.Equal(js, nouns) {
		t.Errorf("names.js nouns differ from names.go:\n%v\n%v", js, nouns)
	}
	for range 100 {
		if l := randomLabel(); !labelRE.MatchString(l) || !regexp.MustCompile(`^[a-z]+_[a-z]+$`).MatchString(l) {
			t.Fatalf("randomLabel() = %q", l)
		}
	}
}

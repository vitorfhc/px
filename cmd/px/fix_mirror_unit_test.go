package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/net/html"
)

// openTestMirror opens the mirror of a target in tgdir, kept in dir, with
// px fmt replaced by a program that doesn't exist, so bodies are written
// as they are. m is nil when px leaves dir alone.
func openTestMirror(t *testing.T, tgdir, dir string) (*mirror, *writer, *sql.DB) {
	t.Helper()
	os.MkdirAll(filepath.Join(tgdir, "tmp"), 0700)
	db, err := openWrite(tgdir)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	m, err := startMirror(&target{name: "t", dir: tgdir, cfg: targetCfg{Mirror: dir}}, w, db)
	if err != nil {
		t.Fatal(err)
	}
	if m != nil {
		m.exe = filepath.Join(tgdir, "no-px")
	}
	return m, w, db
}

func closeTestMirror(m *mirror, w *writer, db *sql.DB) {
	if m != nil {
		m.stop()
	}
	w.close()
	db.Close()
}

// storeTestBody puts b in the target's body store and returns its hash.
func storeTestBody(t *testing.T, tgdir, b string) string {
	t.Helper()
	s := &sink{path: filepath.Join(tgdir, "tmp", "body.part")}
	s.write([]byte(b))
	hash, _ := s.store(tgdir)
	return hash
}

func headFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	head, err := repo.Head()
	if err != nil {
		return files
	}
	c, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	iter, err := c.Files()
	if err != nil {
		t.Fatal(err)
	}
	iter.ForEach(func(f *object.File) error {
		files[f.Name], _ = f.Contents()
		return nil
	})
	return files
}

func countCommits(t *testing.T, dir string) int {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	iter, err := repo.Log(&git.LogOptions{})
	if err != nil {
		return 0
	}
	n := 0
	iter.ForEach(func(*object.Commit) error { n++; return nil })
	return n
}

// #5: a folder px didn't make keeps its README, and a git repo px didn't
// make is left alone; px's own mirrors, old ones included, keep working.
func TestFixMirrorFolderOwner(t *testing.T) {
	t.Run("folder with the user's README", func(t *testing.T) {
		dir := t.TempDir()
		mine := "# My notes\nsecret plan\n"
		os.WriteFile(filepath.Join(dir, "README.md"), []byte(mine), 0644)
		for range 2 { // px made the repo the first time, so it opens again
			m, w, db := openTestMirror(t, t.TempDir(), dir)
			if m == nil {
				t.Fatal("px refused a repo it made")
			}
			closeTestMirror(m, w, db)
			if b, _ := os.ReadFile(filepath.Join(dir, "README.md")); string(b) != mine {
				t.Fatalf("README.md overwritten:\n%s", b)
			}
		}
		if _, ok := headFiles(t, dir)["README.md"]; ok {
			t.Error("px committed the user's README.md")
		}
	})

	t.Run("git repo of the user's", func(t *testing.T) {
		dir := t.TempDir()
		repo, err := git.PlainInit(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		wt, _ := repo.Worktree()
		os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Project\n"), 0644)
		wt.Add("README.md")
		sig := &object.Signature{Name: "u", Email: "u@x"}
		if _, err := wt.Commit("init", &git.CommitOptions{Author: sig}); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("WIP not ready\n"), 0644)
		wt.Add("draft.txt")
		cfg0, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))

		m, w, db := openTestMirror(t, t.TempDir(), dir)
		closeTestMirror(m, w, db)
		if m != nil {
			t.Error("px took a git repo it didn't make")
		}
		if n := countCommits(t, dir); n != 1 {
			t.Errorf("%d commits, want the user's 1", n)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "README.md")); string(b) != "# Project\n" {
			t.Errorf("README.md: %q", b)
		}
		if cfg, _ := os.ReadFile(filepath.Join(dir, ".git", "config")); !bytes.Equal(cfg, cfg0) {
			t.Errorf(".git/config changed:\n%s", cfg)
		}
		st, _ := wt.Status()
		if st.File("draft.txt").Staging != git.Added {
			t.Errorf("draft.txt no longer staged: %v", st)
		}
	})

	t.Run("px mirror from before", func(t *testing.T) {
		dir := t.TempDir()
		repo, _ := git.PlainInit(dir, false)
		wt, _ := repo.Worktree()
		os.WriteFile(filepath.Join(dir, "README.md"), []byte("# px mirror of instance t\n\nold text\n"), 0644)
		wt.Add("README.md")
		wt.Commit("px: 1 files", &git.CommitOptions{Author: &object.Signature{Name: "px", Email: "px@localhost"}})

		tgdir := t.TempDir()
		m, w, db := openTestMirror(t, tgdir, dir)
		if m == nil {
			t.Fatal("px refused its own mirror")
		}
		closeTestMirror(m, w, db)
		if got := headFiles(t, dir)["README.md"]; !strings.HasPrefix(got, "# px mirror of target t\n") {
			t.Errorf("README.md not updated:\n%s", got)
		}
		cfg, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))
		if !strings.Contains(string(cfg), "[px]") {
			t.Errorf("not marked as px's:\n%s", cfg)
		}
		if m, w, db = openTestMirror(t, tgdir, dir); m == nil {
			t.Fatal("px refused its own mirror the second time")
		}
		closeTestMirror(m, w, db)
	})
}

// #15: names only Windows reserves are mirrored, what git refuses is
// unsafe, and one path go-git refuses doesn't keep the others out.
func TestFixMirrorPaths(t *testing.T) {
	for _, c := range []struct {
		host, path string
		want       string // "" when unsafe
	}{
		{"h", "/aux", "h/aux.js"},
		{"h", "/nul/con.js", "h/nul/con.js"},
		{"con.example.com", "/app.js", "con.example.com/app.js"},
		{"h", "/git~2/a.js", "h/git~2/a.js"},
		{"h", "/.gitignore/a.js", "h/.gitignore/a.js"},
		{"h", "/.git.js", "h/.git.js"},
		{"h", "/x%09y.js", ""},
		{"h", "/x%7fy.js", ""},
		{"h", "/x%00y.js", ""},
		{"h", "/git~1/z.js", ""},
		{"h", "/GIT~1/z.js", ""},
		{"h", "/.git%20/z.js", ""},
		{"h", "/.GIT./z.js", ""},
		{"h", "/.git%20.%20/z.js", ""},
		{"h", "/.git::$INDEX_ALLOCATION/z.js", ""},
		{"h", "/git~1:x/z.js", ""},
		{"h", "/.g%E2%80%8Cit/z.js", ""},
		{"h", "/%EF%BB%BF.git/z.js", ""},
		{".git", "/z.js", ""},
	} {
		got, ok := mirrorPath(c.host, 443, c.path, true)
		if !ok {
			got = ""
		}
		if got != c.want {
			t.Errorf("%s %s: %q, want %q", c.host, c.path, got, c.want)
		}
	}
}

func TestFixMirrorCommitLeavesOut(t *testing.T) {
	dir := t.TempDir()
	m, w, db := openTestMirror(t, t.TempDir(), dir)
	if m == nil {
		t.Fatal("no mirror")
	}
	defer closeTestMirror(m, w, db)
	files := map[string]change{}
	paths := []string{"h/a.js", "h/x\ty.js", "h/z.js"}
	if runtime.GOOS != "windows" {
		paths = append(paths, "h/aux.js", "con.example.com/app.js")
	}
	for i, p := range paths {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0755)
		os.WriteFile(filepath.Join(dir, p), []byte("// "+p), 0644)
		files[p] = change{path: p, id: int64(i + 1)}
	}
	hash, err := m.commit(files)
	if err != nil || hash == "" {
		t.Fatalf("commit: %q %v", hash, err)
	}
	head := headFiles(t, dir)
	for _, p := range paths {
		if _, ok := head[p]; ok != (p != "h/x\ty.js") {
			t.Errorf("%q in the commit: %v", p, ok)
		}
	}
	repo, _ := git.PlainOpen(dir)
	ref, _ := repo.Head()
	c, _ := repo.CommitObject(ref.Hash())
	if strings.Contains(c.Message, "x\ty") || !strings.HasPrefix(c.Message, fmt.Sprintf("px: %d files\n", len(paths)-1)) {
		t.Errorf("message:\n%s", c.Message)
	}
	idx, _ := repo.Storer.Index()
	if len(idx.Entries) != len(paths) { // README.md too, and not the one left out
		t.Errorf("%d files in the index on disk, want %d", len(idx.Entries), len(paths))
	}
	for _, e := range idx.Entries {
		if strings.Contains(e.Name, "\t") {
			t.Errorf("%q staged", e.Name)
		}
	}
}

// #16: what the file holds decides whether a body is written, so a body
// back at an earlier version, a moved folder and a deleted one are right.
func TestFixMirrorDedup(t *testing.T) {
	tgdir, dir := t.TempDir(), t.TempDir()
	m, w, db := openTestMirror(t, tgdir, dir)
	if m == nil {
		t.Fatal("no mirror")
	}
	file := filepath.Join(dir, "h", "s.js")
	var id int64
	load := func(body string) {
		t.Helper()
		id++
		m.process(mirrorJob{id: id, url: "https://h/s.js", file: "h/s.js", hash: storeTestBody(t, tgdir, body), js: true})
		if b, _ := os.ReadFile(file); string(b) != body {
			t.Errorf("after %q the file holds %q", body, b)
		}
	}
	load("v=1")
	load("v=2")
	load("v=1")
	closeTestMirror(m, w, db)

	moved := t.TempDir()
	tg := &target{name: "t", dir: tgdir, cfg: targetCfg{Mirror: moved}}
	for range 2 { // moved, then deleted
		db, err := openWrite(tgdir)
		if err != nil {
			t.Fatal(err)
		}
		w, _ := newWriter(db)
		m, err := startMirror(tg, w, db)
		if err != nil || m == nil {
			t.Fatal(err)
		}
		m.exe = filepath.Join(tgdir, "no-px")
		m.process(mirrorJob{id: 9, url: "https://h/s.js", file: "h/s.js", hash: storeTestBody(t, tgdir, "v=1"), js: true})
		closeTestMirror(m, w, db)
		if b, err := os.ReadFile(filepath.Join(moved, "h", "s.js")); string(b) != "v=1" {
			t.Errorf("%s: %q %v", moved, b, err)
		}
		os.RemoveAll(moved)
	}
}

// #25: the HTML formatter changes layout, not what the page says.
func TestFixMirrorFormatHTML(t *testing.T) {
	format := func(in string) (string, error) {
		doc, err := html.Parse(strings.NewReader(in))
		if err != nil {
			return "", err
		}
		var b bytes.Buffer
		indentHTML(&b, doc, 0)
		return b.String(), nil
	}
	for in, wants := range map[string][]string{
		`<html><head><noscript><link rel="stylesheet" href="/nojs.css"></noscript></head><body>` +
			`<noscript><iframe src="https://t.example/ns.html?id=GTM-ABC&amp;x=1" height="0"></iframe></noscript>` +
			`<p>It's "quoted" &amp; done &lt;b&gt;</p><p>&nbsp;</p><span> lead and trail </span>` +
			`<xmp><b>raw</b> &amp;</xmp><iframe>fallback <b>bold</b></iframe><noembed><i>x</i></noembed></body></html>`: {
			"\n    <noscript><link rel=\"stylesheet\" href=\"/nojs.css\"></noscript>\n",
			"\n    <noscript><iframe src=\"https://t.example/ns.html?id=GTM-ABC&amp;x=1\" height=\"0\"></iframe></noscript>\n",
			"\n      It's \"quoted\" &amp; done &lt;b&gt;\n",
			"\n      \u00a0\n",
			"\n      lead and trail\n",
			"\n    <xmp><b>raw</b> &amp;</xmp>\n",
			"\n    <iframe>fallback <b>bold</b></iframe>\n",
			"\n    <noembed><i>x</i></noembed>\n",
		},
		"<!-- /api/v1?a=1&b=2 --><title>It's a &amp; b</title><pre>\n\n  keep   it's\n</pre><textarea>\nIt's</textarea>": {
			"<!-- /api/v1?a=1&b=2 -->\n",
			"\n    <title>It's a &amp; b</title>\n",
			"\n    <pre>\n\n  keep   it's\n</pre>\n",
			"\n    <textarea>It's</textarea>\n",
		},
		"<p>a<plaintext><b>after</b> &amp;": {
			"\n    <plaintext><b>after</b> &amp;\n",
		},
		"<svg><style>a &amp; b</style><title>It's</title></svg><math><mi>x&lt;y</mi></math>": {
			"\n      <style>a &amp; b</style>\n",
			"\n      <title>It's</title>\n",
			"\n        x&lt;y\n",
		},
	} {
		out, err := format(in)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Errorf("%q:\nlacks %q in\n%s", in, w, out)
			}
		}
	}
	// Hostile input: deep nesting, stray markup, NULs.
	for _, in := range []string{
		strings.Repeat("<div>", 600), strings.Repeat("<pre><b>", 250), "<!--\x00-->\x00<script>\x00</script><plaintext>\x00",
		strings.Repeat("<table><tr><td><svg><foreignObject><math><mtext>", 60), "<html><frameset><noframes><b>x</b></noframes>",
	} {
		format(in)
	}
}

// A git index cut short, as a crash leaves one, kept a mirror whose README had
// to change from starting, and its target from opening.
func TestFixMirrorDamagedIndex(t *testing.T) {
	db, w := testStore(t, t.TempDir())
	defer db.Close()
	defer w.close()
	dir := t.TempDir()
	tg := &target{name: "t", dir: t.TempDir()}
	tg.cfg.Mirror = dir
	m, err := startMirror(tg, w, db)
	if err != nil {
		t.Fatal(err)
	}
	m.stop()
	if err := os.Truncate(filepath.Join(dir, ".git", "index"), 40); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# px mirror of t\n\nfrom an older px\n"), 0644); err != nil {
		t.Fatal(err)
	}
	m, err = startMirror(tg, w, db)
	if err != nil || m == nil {
		t.Fatalf("the mirror didn't start: %v", err)
	}
	m.stop()
}

// Objects git packs leave their files in the run after, and commits go on
// meanwhile and keep every version.
func TestFixMirrorPack(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("GIT_DIR", t.TempDir()) // px's own environment doesn't pick the repo
	db, w := testStore(t, t.TempDir())
	defer db.Close()
	defer w.close()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	m := &mirror{dir: dir, w: w, repo: repo}
	commit := func(n int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "a.js"), fmt.Appendf(nil, "v%d\n", n), 0600); err != nil {
			t.Fatal(err)
		}
		if h, err := m.commit(map[string]change{"a.js": {path: "a.js", id: int64(n), hash: "x"}}); err != nil || h == "" {
			t.Fatalf("commit %d: %q %v", n, h, err)
		}
	}
	files := func(glob string) int {
		l, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", glob))
		return len(l)
	}
	pack := func(least int) {
		t.Helper()
		if err := m.pack(least); err != nil {
			t.Fatal(err)
		}
	}
	commit(1)
	commit(2)
	// An empty object, as a power cut leaves, doesn't keep the others loose, and
	// what an interrupted run left goes.
	objects := filepath.Join(dir, ".git", "objects")
	empty := filepath.Join(objects, "ff", strings.Repeat("f", 38))
	old, fresh := filepath.Join(objects, "pack", "tmp_pack_old"), filepath.Join(objects, "pack", "tmp_pack_new")
	os.MkdirAll(filepath.Dir(empty), 0700)
	for _, p := range []string{empty, old, fresh} {
		if err := os.WriteFile(p, nil, 0400); err != nil {
			t.Fatal(err)
		}
	}
	os.Chtimes(old, time.Time{}, time.Now().Add(-2*time.Hour))
	pack(7)
	if n := files("pack/tmp_pack_old") + 2*files("pack/tmp_pack_new"); n != 2 {
		t.Errorf("the old temporary pack stayed, or the new one went")
	}
	os.Remove(fresh)
	if n := files("pack/*.pack"); n != 0 {
		t.Errorf("6 loose objects were packed, under the least of 7")
	}
	pack(1)
	if l, p := files("??/*"), files("pack/*.pack"); l != 7 || p != 1 {
		t.Errorf("after one run: %d loose objects, %d packs, want 7 and 1", l, p)
	}
	// git deletes nothing while a commit runs: that could fail the commit, or
	// leave a file out of it.
	m.gitMu.Lock()
	done := make(chan error)
	go func() { done <- m.pack(1) }()
	time.Sleep(300 * time.Millisecond)
	if l := files("??/*"); l != 7 {
		t.Errorf("%d loose objects are left beside a commit, want all 7", l)
	}
	m.gitMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if l, p := files("??/*"), files("pack/*.pack"); l != 1 || p != 1 {
		t.Errorf("after two runs: %d loose objects, %d packs, want the empty one and 1", l, p)
	}
	commit(3)                                       // its parent is only in the pack
	if repo, err = git.PlainOpen(dir); err != nil { // it looks for packs again
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	log, err := repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		t.Fatal(err)
	}
	n := 3
	log.ForEach(func(c *object.Commit) error {
		f, err := c.File("a.js")
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := f.Contents(); s != fmt.Sprintf("v%d\n", n) {
			t.Errorf("version %d holds %q", n, s)
		}
		n--
		return nil
	})
	if n != 0 {
		t.Errorf("%d versions are missing", n)
	}
}

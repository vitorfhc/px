//go:build e2e

package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// TestMirror plays a browser loading a site: the requests carry the
// Sec-Fetch-Dest and Referer headers Chrome sends.
func TestMirror(t *testing.T) {
	cross := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		io.WriteString(w, "window.sdk={load:function(){return 2}};")
	}), true)
	crossURL := strings.Replace(cross.URL, "127.0.0.1", "localhost", 1)
	bang := strings.Repeat("!", 1<<20)
	files := map[string]struct{ ct, body string }{
		"/": {"text/html; charset=utf-8", `<!doctype html><html><head><title>t</title>
<script>window.a=1;function g(){return window.a}</script>
<script type="application/json">{"x":1}</script>
<script type="module">import("/lazy").then(m=>m.go())</script>
<script src="/a/b.js"></script><script type="module" src="/app.mjs"></script>
<script src="` + crossURL + `/sdk/loader"></script></head><body><div><p>hi</p></div></body></html>`},
		"/a":                 {"text/html", `<html><body><script>var page="a";</script></body></html>`},
		"/a/b.js":            {"text/javascript; charset=utf-8", `function f(){return 1}var x=f();`},
		"/app.mjs":           {"text/javascript", `import{c}from"./chunk.js?v=3";export function go(){return c}`},
		"/chunk.js?v=3":      {"application/javascript", `export const c=3;`},
		"/lazy":              {"application/javascript", `export function go(){return"lazy"}`},
		"/fetched":           {"text/html", `<p>not a page</p>`},
		"/..%2f..%2fevil.js": {"application/javascript", `evil()`},
		"/.git/config.js":    {"application/javascript", `evil()`},
		"/x/.GIT/hooks.js":   {"application/javascript", `evil()`},
		"/bang.js":           {"application/javascript", bang},
		"/v.js?n=1":          {"application/javascript", strings.Repeat("x=1;", 1<<20)},
		"/v.js?n=2":          {"application/javascript", "x=2;"},
	}
	var pLoads atomic.Int32
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "/p" { // the second version has one inline script fewer
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html><script>var one=1;</script>")
			if pLoads.Add(1) == 1 {
				io.WriteString(w, "<script>var two=2;</script>")
			}
			return
		}
		f, ok := files[r.RequestURI]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", f.ct)
		if r.RequestURI == "/chunk.js?v=3" {
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(gz([]byte(f.body)))
			return
		}
		io.WriteString(w, f.body)
	}), true)
	site := srv.URL
	p := startPx(t)
	c := p.client("browser", true)
	get := func(u, dest, ref string) {
		t.Helper()
		req, _ := http.NewRequest("GET", u, nil)
		if dest != "" {
			req.Header.Set("Sec-Fetch-Dest", dest)
		}
		if ref != "" {
			req.Header.Set("Referer", ref)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", u, resp.StatusCode)
		}
	}
	get(site+"/", "document", "")
	get(site+"/a/b.js", "script", site+"/")
	get(site+"/a/b.js", "script", site+"/") // the same body again: no new version
	get(site+"/app.mjs", "script", site+"/")
	get(site+"/chunk.js?v=3", "script", site+"/app.mjs")
	get(site+"/lazy", "script", site+"/")
	get(crossURL+"/sdk/loader", "script", site+"/") // Chrome sends only the origin, which is the page here
	get(site+"/a", "document", site+"/")
	get(site+"/fetched", "", site+"/")

	dir := filepath.Join(p.home, "instances", "t", "static")
	host := "127.0.0.1_" + strings.TrimPrefix(site, "https://127.0.0.1:")
	xhost := "localhost_" + strings.TrimPrefix(crossURL, "https://localhost:")
	want := []string{"README.md", host + "/index.html", host + "/index.inline-1.js", host + "/index.inline-2.js",
		host + "/a.html", host + "/a.inline-1.js", host + "/a/b.js", host + "/app.mjs", host + "/chunk.js", host + "/lazy.js",
		xhost + "/sdk/loader.js"}

	// One commit for the burst, once nothing has changed for 5 s.
	deadline := time.Now().Add(20 * time.Second)
	var ls string
	for time.Now().Before(deadline) {
		ls = p.pxOK("static", "ls")
		if strings.Count(ls, " 1 versions ") == len(want)-1 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if strings.Count(ls, " 1 versions ") != len(want)-1 {
		t.Fatalf("static ls:\n%s", ls)
	}
	var got []string
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if info.IsDir() && info.Name() == ".git" {
			return filepath.SkipDir
		}
		if !info.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			got = append(got, rel)
		}
		return nil
	})
	slices.Sort(got)
	slices.Sort(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("mirror files:\n got %v\nwant %v", got, want)
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for rel, s := range map[string]string{
		host + "/a/b.js":            "function f() {\n  return 1;\n}\nvar x = f();\n",
		host + "/chunk.js":          "export const c = 3;\n",
		host + "/index.inline-1.js": "window.a = 1;\nfunction g() {\n  return window.a;\n}\n",
	} {
		if got := read(rel); got != s {
			t.Errorf("%s:\n%q\nwant\n%q", rel, got, s)
		}
	}
	idx := read(host + "/index.html")
	for _, s := range []string{"<!DOCTYPE html>\n<html>\n  <head>\n    <title>t</title>\n", `    <script type="application/json">{"x":1}</script>`, "    <div>\n      <p>\n        hi\n"} {
		if !strings.Contains(idx, s) {
			t.Errorf("index.html lacks %q:\n%s", s, idx)
		}
	}
	readme := read("README.md")
	if n := strings.Count(strings.TrimSpace(readme), "\n") + 1; n > 10 || !strings.Contains(readme, "instance t\n") || !strings.Contains(readme, "px -i t static info") {
		t.Errorf("README.md (%d lines):\n%s", n, readme)
	}

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	iter, _ := repo.Log(&git.LogOptions{})
	var commits []*object.Commit
	iter.ForEach(func(c *object.Commit) error { commits = append(commits, c); return nil })
	if len(commits) != 2 || !strings.Contains(commits[0].Message, host+"/a/b.js #") {
		t.Fatalf("want the README commit and one burst commit, got %d: %q", len(commits), commits[0].Message)
	}

	info := func(arg string, wants ...string) {
		t.Helper()
		out := p.pxOK("static", "info", arg)
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Errorf("static info %s lacks %q:\n%s", arg, w, out)
			}
		}
	}
	info(host+"/a/b.js", "browser  script  "+site+"/  #")
	info(host+"/chunk.js", "browser  script  "+site+"/app.mjs  #", "url: "+site+"/chunk.js?v=3")
	info(xhost+"/sdk/loader.js", "browser  script  origin "+site+"  #")
	info(site+"/chunk.js?v=9", "file: "+host+"/chunk.js")
	info(filepath.Join(dir, host, "app.mjs"), "loads (", "  "+host+"/chunk.js  #")
	out := p.pxOK("static", "info", host+"/index.html")
	for _, s := range []string{host + "/a/b.js", host + "/app.mjs", host + "/lazy.js", host + "/a.html"} {
		if !strings.Contains(out, "  "+s+"  #") {
			t.Errorf("index.html loads lacks %s:\n%s", s, out)
		}
	}
	if strings.Contains(out, xhost) || strings.Contains(out, "fetched") {
		t.Errorf("a cross-origin load or a fetch() counted as loaded by the page:\n%s", out)
	}

	// Hostile input: skipped and counted, nothing outside static/, and
	// 1 MB of ! doesn't stop the daemon.
	get(site+"/..%2f..%2fevil.js", "script", "")
	get(site+"/.git/config.js", "script", "")
	get(site+"/x/.GIT/hooks.js", "script", "")
	get(site+"/bang.js", "script", "")
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(p.pxOK("static", "ls", "--path", "bang"), "1 versions") {
		time.Sleep(200 * time.Millisecond)
	}
	if b := read(host + "/bang.js"); b != bang {
		t.Errorf("bang.js: %d bytes, want the original", len(b))
	}
	get(site+"/a/b.js", "script", site+"/") // still answering
	db, err := openRead(filepath.Join(p.home, "instances", "t"))
	if err != nil {
		t.Fatal(err)
	}
	var skipped int
	db.QueryRow("SELECT v FROM meta WHERE k='mirror_skipped'").Scan(&skipped)
	db.Close()
	if skipped != 3 {
		t.Errorf("mirror_skipped = %d, want 3", skipped)
	}
	filepath.Walk(p.home, func(path string, info os.FileInfo, err error) error {
		if err == nil && (info.Name() == "evil.js" || info.Name() == "config.js" || info.Name() == "hooks.js") {
			t.Errorf("hostile file written: %s", path)
		}
		return nil
	})
	if _, err := os.Stat(filepath.Join(dir, ".git", "config.js")); err == nil {
		t.Error(".git/config.js written")
	}

	// Two versions of one file: the later request wins, though the earlier
	// one takes longer to format.
	get(site+"/v.js?n=1", "script", "")
	get(site+"/v.js?n=2", "script", "")
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(p.pxOK("static", "ls", "--path", `v\.js`), "1 versions") {
		time.Sleep(200 * time.Millisecond)
	}
	if b := read(host + "/v.js"); b != "x = 2;\n" {
		t.Errorf("v.js holds an older version (%d bytes)", len(b))
	}

	// A newer page with fewer inline scripts empties the extra one.
	two := filepath.Join(dir, host, "p.inline-2.js")
	get(site+"/p", "document", "")
	deadline = time.Now().Add(20 * time.Second)
	for b, err := os.ReadFile(two); time.Now().Before(deadline) && (err != nil || len(b) == 0); b, err = os.ReadFile(two) {
		time.Sleep(100 * time.Millisecond)
	}
	get(site+"/p", "document", "")
	for b, _ := os.ReadFile(two); time.Now().Before(deadline) && len(b) != 0; b, _ = os.ReadFile(two) {
		time.Sleep(100 * time.Millisecond)
	}
	if b := read(host + "/p.inline-2.js"); b != "" {
		t.Errorf("p.inline-2.js kept the older page's script: %q", b)
	}
	if b := read(host + "/p.inline-1.js"); b != "var one = 1;\n" {
		t.Errorf("p.inline-1.js: %q", b)
	}
}

package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/net/html"
)

const (
	maxDecoded = 20 << 20 // bodies decoding to more are skipped
	maxFormat  = 5 << 20  // bodies over this are written unformatted
)

type mirrorJob struct {
	id         int64
	url, file  string // file: the mirror path, "" when unsafe
	hash, cenc string
	js         bool
}

type change struct {
	path string
	id   int64
	hash string
}

// mirror writes the JS and HTML px sees into a git repo, from a bounded
// queue, formatting in a child process.
type mirror struct {
	dir     string
	tgdir   string // the target folder, where the body store is
	root    *os.Root
	w       *writer
	exe     string
	jobs    []chan mirrorJob // one queue per worker; a file always goes to the same one
	wg      sync.WaitGroup
	changes chan change
	stopc   chan struct{}
	halting sync.Once
	done    chan struct{}
	repo    *git.Repository

	mu   sync.Mutex
	cur  map[string]string // path -> body hash it holds
	seen map[string]bool   // url + hash already processed
}

const mirrorReadme = `# px mirror of target %s

The JS and HTML px saw, formatted, in a git repo that keeps every version.
- Folder: the host, lowercased, characters outside a-z 0-9 . - as _, plus _PORT unless 80 or 443.
- File: the URL path without its query; .js or .html is added unless it ends in .js/.mjs or .html/.htm; a path ending in / is index.js or index.html.
- NAME.inline-N.js is page NAME's Nth inline script, empty once the page has fewer. HTML is mirrored only when a browser loaded it as a page or iframe.
- Old versions: git log --oneline -5 -- FILE, then git show COMMIT:FILE (a checkout would leave an old file looking current).
- The requests behind a file: px -t %s static info FILE
- Long minified lines: rg -o '.{0,80}X.{0,80}' FILE
`

func startMirror(tg *target, w *writer, db *sql.DB) (*mirror, error) {
	dir := tg.mirrorDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	m := &mirror{dir: dir, tgdir: tg.dir, w: w, exe: exe, changes: make(chan change, 1000),
		stopc: make(chan struct{}), done: make(chan struct{}), cur: map[string]string{}, seen: map[string]bool{}}
	m.repo, err = git.PlainOpen(dir)
	isNew := errors.Is(err, git.ErrRepositoryNotExists)
	if isNew {
		m.repo, err = git.PlainInit(dir, false)
	}
	if err != nil {
		return nil, err
	}
	// Written when the mirror is new, and again when px's own README changed,
	// as for a mirror from before targets. A README px didn't write stays.
	readme := fmt.Sprintf(mirrorReadme, tg.name, tg.name)
	old, _ := os.ReadFile(filepath.Join(dir, "README.md"))
	if isNew || string(old) != readme && bytes.HasPrefix(old, []byte("# px mirror of ")) {
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(readme), 0644); err != nil {
			return nil, err
		}
		if _, err := m.commit(map[string]change{"README.md": {path: "README.md"}}); err != nil {
			return nil, err
		}
	}
	if m.root, err = os.OpenRoot(dir); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT path, hash FROM static_files")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p, h string
		rows.Scan(&p, &h)
		m.cur[p] = h
	}
	rows.Close()
	n := max(1, runtime.NumCPU()/4)
	for range n {
		jobs := make(chan mirrorJob, 10000/n)
		m.jobs = append(m.jobs, jobs)
		m.wg.Add(1)
		go m.worker(jobs)
	}
	go m.committer()
	return m, nil
}

// halt tells the workers to stop after the job in hand; stop waits for them.
// px halts every mirror before waiting on one, so shutdown waits for one
// round of jobs, not one per target.
func (m *mirror) halt() { m.halting.Do(func() { close(m.stopc) }) }

// stop commits what has changed, jobs in progress included; queued jobs are dropped.
func (m *mirror) stop() {
	m.halt()
	m.wg.Wait()
	close(m.changes)
	<-m.done
}

// mirrorJob queues a finished 2xx response that is JS, or HTML a browser
// loaded as a page, so fuzzing a single-page app doesn't mirror every path.
func (tg *target) mirrorJob(r *row, dest string) {
	if tg.m == nil || r.status < 200 || r.status > 299 || r.respHash == "" {
		return
	}
	ct := strings.ToLower(r.ctype)
	js := strings.Contains(ct, "javascript") || strings.Contains(ct, "ecmascript")
	page := strings.Contains(ct, "text/html") && (dest == "document" || dest == "iframe")
	if !js && !page {
		return
	}
	file, _ := mirrorPath(r.host, r.port, r.path, js)
	h := fnv.New32a()
	h.Write([]byte(file))
	select {
	case tg.m.jobs[h.Sum32()%uint32(len(tg.m.jobs))] <- mirrorJob{id: r.id, url: r.url(), file: file, hash: r.respHash, cenc: r.cenc, js: js}:
	default:
		tg.w.count("mirror_dropped")
	}
}

func (m *mirror) worker(jobs chan mirrorJob) {
	defer m.wg.Done()
	for {
		select {
		case <-m.stopc:
			return
		case j := <-jobs:
			m.process(j)
		}
	}
}

func (m *mirror) skip(why string, j mirrorJob) {
	log.Printf("mirror: skipped request %d (%s): %s", j.id, j.url, why)
	m.w.count("mirror_skipped")
}

func (m *mirror) process(j mirrorJob) {
	path, ok := j.file, j.file != ""
	m.mu.Lock()
	key := j.url + "\x00" + j.hash
	dup := m.seen[key] || ok && m.cur[path] == j.hash
	if len(m.seen) >= 100000 { // it only saves work; URLs with cache-busting queries would grow it forever
		m.seen = map[string]bool{}
	}
	m.seen[key] = true
	m.mu.Unlock()
	if dup {
		return
	}
	if !ok {
		m.skip("unsafe path", j)
		return
	}
	body, err := m.load(j)
	if err != nil {
		m.skip(err.Error(), j)
		return
	}
	kind := "html"
	if j.js {
		kind = "js"
	}
	if err := m.write(path, m.format(kind, body)); err != nil {
		m.skip(err.Error(), j)
		return
	}
	files := map[string]string{path: j.hash} // file -> the body hash it now holds
	if !j.js {
		base := strings.TrimSuffix(strings.TrimSuffix(path, ".html"), ".htm")
		scripts := inlineScripts(body)
		for i, s := range scripts {
			p := fmt.Sprintf("%s.inline-%d.js", base, i+1)
			if len(filepath.Base(p)) > 255 || m.write(p, m.format("js", s)) != nil {
				m.skip("inline script "+strconv.Itoa(i+1)+" not written", j)
				continue
			}
			files[p] = j.hash
		}
		// An older version had more: empty those, so no stale script looks current.
		for i := len(scripts) + 1; ; i++ {
			p := fmt.Sprintf("%s.inline-%d.js", base, i)
			m.mu.Lock()
			h, had := m.cur[p]
			m.mu.Unlock()
			if !had {
				break
			}
			if h != "" && m.write(p, nil) == nil {
				files[p] = ""
			}
		}
	}
	m.mu.Lock()
	for f, h := range files {
		m.cur[f] = h
	}
	m.mu.Unlock()
	for f, h := range files {
		m.w.add(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT OR REPLACE INTO static_files(path,url,req_id,hash) VALUES(?,?,?,?)`, f, j.url, j.id, h)
			return err
		}, nil)
		m.changes <- change{path: f, id: j.id, hash: h}
	}
}

// load decodes a stored body, counting while decoding so a decompression
// bomb stops at the limit.
func (m *mirror) load(j mirrorJob) ([]byte, error) {
	rc, err := openBody(m.tgdir, j.hash)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	dec, _, err := decode(rc, j.cenc)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(dec, maxDecoded+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxDecoded {
		return nil, errors.New("decodes to more than 20 MB")
	}
	return b, nil
}

// formatting caps the px fmt children across every target's mirror.
var formatting = make(chan struct{}, max(1, runtime.NumCPU()/4))

// format runs px fmt in a child, killed after 10 s: hostile JS can end
// esbuild with a stack overflow no recover catches. On failure, or when px
// stops before a slot frees, the original is written.
func (m *mirror) format(kind string, b []byte) []byte {
	if len(b) > maxFormat {
		return b
	}
	select {
	case formatting <- struct{}{}:
	case <-m.stopc:
		return b
	}
	defer func() { <-formatting }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.exe, "fmt", kind)
	cmd.Stdin = bytes.NewReader(b)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.Len() == 0 {
		return b
	}
	return out.Bytes()
}

// write confines every write to the mirror folder through os.Root.
func (m *mirror) write(p string, b []byte) error {
	if d := filepath.Dir(p); d != "." {
		if err := m.root.MkdirAll(d, 0755); err != nil {
			return err
		}
	}
	return m.root.WriteFile(p, b, 0644)
}

// mirrorPath maps a URL to its file, or reports it unsafe. Go decodes %2f
// in URL.Path, so the path is split while still escaped.
func mirrorPath(host string, port int, rawPath string, js bool) (string, bool) {
	var folder strings.Builder
	for _, c := range strings.ToLower(host) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' {
			folder.WriteRune(c)
		} else {
			folder.WriteByte('_')
		}
	}
	if port != 80 && port != 443 {
		folder.WriteString("_" + strconv.Itoa(port))
	}
	segs := strings.Split(strings.TrimPrefix(rawPath, "/"), "/")
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" && i < len(segs)-1 {
			return "", false
		}
		segs[i] = d
	}
	last := segs[len(segs)-1]
	switch {
	case last == "" && js:
		last = "index.js"
	case last == "":
		last = "index.html"
	case js && !strings.HasSuffix(last, ".js") && !strings.HasSuffix(last, ".mjs"):
		last += ".js"
	case !js && !strings.HasSuffix(last, ".html") && !strings.HasSuffix(last, ".htm"):
		last += ".html"
	}
	segs[len(segs)-1] = last
	segs = append([]string{folder.String()}, segs...)
	for _, s := range segs {
		if s == "." || s == ".." || strings.EqualFold(s, ".git") || strings.ContainsAny(s, "/\\\x00") || len(s) > 255 {
			return "", false
		}
	}
	return strings.Join(segs, "/"), true
}

// inlineScripts returns each inline <script> whose type is JS, in order.
// Other scripts, such as JSON data, stay in the HTML.
func inlineScripts(b []byte) [][]byte {
	var out [][]byte
	z := html.NewTokenizer(bytes.NewReader(b))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return out
		}
		if tt != html.StartTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		if string(name) != "script" {
			continue
		}
		typ, src := "", false
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			switch string(k) {
			case "src":
				src = true
			case "type":
				typ = strings.ToLower(strings.TrimSpace(string(v)))
			}
		}
		if src || !(typ == "" || typ == "module" || strings.Contains(typ, "javascript") || strings.Contains(typ, "ecmascript")) {
			continue
		}
		if z.Next() == html.TextToken {
			if t := bytes.TrimSpace(z.Text()); len(t) > 0 {
				out = append(out, append([]byte(nil), t...))
			}
		}
	}
}

// committer commits every changed file in one commit once nothing has
// changed for 5 s, or 60 s after the first change.
func (m *mirror) committer() {
	defer close(m.done)
	pending := map[string]change{}
	var first, last time.Time
	timer := time.NewTimer(time.Hour)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if _, err := m.commit(pending); err != nil {
			log.Printf("mirror commit: %v", err)
		}
		pending = map[string]change{}
		first = time.Time{}
	}
	for {
		select {
		case c, ok := <-m.changes:
			if !ok {
				flush()
				return
			}
			now := time.Now()
			if first.IsZero() {
				first = now
			}
			last = now
			pending[c.path] = c
			due := last.Add(5 * time.Second)
			if cap := first.Add(60 * time.Second); cap.Before(due) {
				due = cap
			}
			timer.Reset(time.Until(due))
		case <-timer.C:
			flush()
		}
	}
}

// commit adds each path with SkipStatus (without it go-git re-hashes the
// whole worktree per Add) and records the versions.
func (m *mirror) commit(files map[string]change) (string, error) {
	wt, err := m.repo.Worktree()
	if err != nil {
		return "", err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var msg strings.Builder
	fmt.Fprintf(&msg, "px: %d files\n\n", len(paths))
	for _, p := range paths {
		if err := wt.AddWithOptions(&git.AddOptions{Path: p, SkipStatus: true}); err != nil {
			return "", err
		}
		fmt.Fprintf(&msg, "%s #%d\n", p, files[p].id)
	}
	now := time.Now()
	h, err := wt.Commit(msg.String(), &git.CommitOptions{Author: &object.Signature{Name: "px", Email: "px@localhost", When: now}})
	if errors.Is(err, git.ErrEmptyCommit) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	hash := h.String()
	for _, p := range paths {
		c := files[p]
		if c.id == 0 {
			continue
		}
		m.w.add(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO static_versions(path,req_id,hash,commit_hash,t_ms) VALUES(?,?,?,?,?)`, p, c.id, c.hash, hash, now.UnixMilli())
			return err
		}, nil)
	}
	return hash, nil
}

// px fmt formats stdin for the mirror; it runs in a child so hostile input
// can't take the daemon down.
func setupFmt(fs *flag.FlagSet) func([]string) error {
	return func(args []string) error {
		if len(args) != 1 || args[0] != "js" && args[0] != "html" {
			return usage("px fmt js|html")
		}
		in, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		var out []byte
		if args[0] == "js" {
			r := api.Transform(string(in), api.TransformOptions{Loader: api.LoaderJS, Charset: api.CharsetUTF8})
			if len(r.Errors) > 0 {
				return fmt.Errorf("esbuild: %s", r.Errors[0].Text)
			}
			out = r.Code
		} else {
			doc, err := html.Parse(bytes.NewReader(in))
			if err != nil {
				return err
			}
			var b bytes.Buffer
			indentHTML(&b, doc, 0)
			out = b.Bytes()
		}
		_, err = os.Stdout.Write(out)
		return err
	}
}

var rawElements = map[string]bool{"script": true, "style": true, "pre": true, "textarea": true, "title": true}

// indentHTML re-renders a parsed document one element per line, indented.
func indentHTML(b *bytes.Buffer, n *html.Node, depth int) {
	pad := strings.Repeat("  ", depth)
	switch n.Type {
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			indentHTML(b, c, depth)
		}
	case html.DoctypeNode, html.CommentNode:
		b.WriteString(pad)
		html.Render(b, n)
		b.WriteString("\n")
	case html.TextNode:
		if t := strings.TrimSpace(n.Data); t != "" {
			b.WriteString(pad + html.EscapeString(t) + "\n")
		}
	case html.ElementNode:
		b.WriteString(pad)
		if rawElements[n.Data] || n.FirstChild == nil {
			html.Render(b, n)
			b.WriteString("\n")
			return
		}
		c := *n
		c.FirstChild, c.LastChild = nil, nil
		var open bytes.Buffer
		html.Render(&open, &c)
		b.WriteString(strings.TrimSuffix(open.String(), "</"+n.Data+">") + "\n")
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			indentHTML(b, ch, depth+1)
		}
		b.WriteString(pad + "</" + n.Data + ">\n")
	}
}

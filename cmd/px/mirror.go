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
	"sync/atomic"
	"time"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/filesystem"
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
	pending map[string]change // changed files no commit holds yet; the committer's once it runs

	gitMu  sync.Mutex // held by a commit, and while git deletes loose objects
	pruned bool       // git deleted some since go-git last looked for packs

	mu      sync.Mutex
	cur     map[string]string // path -> body hash it holds
	skipped map[string]bool   // url + hash of jobs skipped, so a repeat isn't decoded or logged again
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
		stopc: make(chan struct{}), done: make(chan struct{}), pending: map[string]change{}, cur: map[string]string{}, skipped: map[string]bool{}}
	if m.root, err = os.OpenRoot(dir); err != nil {
		return nil, err
	}
	if err := m.open(tg.name, db); err != nil || m.repo == nil {
		m.root.Close()
		return nil, err
	}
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

// open opens the mirror's repo, or makes it, writes the README and loads
// what the folder holds. It leaves m.repo nil, and the folder alone, when
// the folder is a git repo px didn't make: a commit there would take
// whatever its owner staged, under px's name.
func (m *mirror) open(name string, db *sql.DB) error {
	old, rerr := m.root.ReadFile("README.md")
	ours := bytes.HasPrefix(old, []byte("# px mirror of "))
	repo, err := git.PlainOpen(m.dir)
	if err == nil && !ours && !pxRepo(repo) {
		log.Printf("mirror: target %s: %s is a git repo px didn't make, so px leaves it alone and mirrors nothing: px target add %s --mirror ANOTHER_DIR", name, m.dir, name)
		return nil
	}
	if errors.Is(err, git.ErrRepositoryNotExists) {
		repo, err = git.PlainInit(m.dir, false)
	}
	if err != nil {
		return err
	}
	m.repo = repo
	if err := m.own(); err != nil {
		return err
	}
	// Written when there is none, and again when px's own README changed,
	// as for a mirror from before targets. A README px didn't write stays.
	readme := fmt.Sprintf(mirrorReadme, name, name)
	if errors.Is(rerr, os.ErrNotExist) || ours && string(old) != readme {
		if err := m.root.WriteFile("README.md", []byte(readme), 0644); err != nil {
			return err
		}
		c := change{path: "README.md"}
		if _, err := m.commit(map[string]change{c.path: c}); err != nil {
			log.Printf("mirror commit: %v", err)
			m.pending[c.path] = c // the committer tries again: the target opens all the same
		}
	}
	rows, err := db.Query(`SELECT path, hash, req_id, EXISTS(SELECT 1 FROM static_versions v
		WHERE v.path=f.path AND v.req_id=f.req_id AND v.hash=f.hash) FROM static_files f`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p, h string
		var id int64
		var committed bool
		if err := rows.Scan(&p, &h, &id, &committed); err != nil {
			return err
		}
		// Only what this folder holds: after --mirror moves it, or once it
		// is deleted, a file whose body comes again is written again.
		if _, err := m.root.Lstat(filepath.FromSlash(p)); err == nil {
			m.cur[p] = h
			if !committed { // px ended before the commit
				m.pending[p] = change{path: p, id: id, hash: h}
			}
		}
	}
	return rows.Err()
}

// pxRepo reports whether own marked the repo as px's.
func pxRepo(r *git.Repository) bool {
	cfg, err := r.Config()
	return err == nil && cfg.Raw.HasSection("px") && cfg.Raw.Section("px").Option("mirror") == "true"
}

// own marks the repo as px's mirror and, except on Windows, lets go-git
// add names only Windows reserves, such as aux.js or a host con.example.com:
// go-git refuses them everywhere by default (core.protectNTFS).
func (m *mirror) own() error {
	cfg, err := m.repo.Config()
	if err != nil {
		return err
	}
	changed := false
	if s := cfg.Raw.Section("px"); s.Option("mirror") != "true" {
		s.SetOption("mirror", "true")
		changed = true
	}
	if runtime.GOOS != "windows" && !cfg.Core.ProtectNTFS.IsSet() {
		cfg.Core.ProtectNTFS = gitconfig.OptBoolFalse
		changed = true
	}
	if !changed {
		return nil
	}
	return m.repo.SetConfig(cfg)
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

// skipJob skips a whole job and remembers it, so a repeat isn't decoded or
// logged again.
func (m *mirror) skipJob(why string, j mirrorJob) {
	m.mu.Lock()
	if len(m.skipped) >= 100000 { // URLs with cache-busting queries would grow it forever
		m.skipped = map[string]bool{}
	}
	m.skipped[j.url+"\x00"+j.hash] = true
	m.mu.Unlock()
	m.skip(why, j)
}

func (m *mirror) process(j mirrorJob) {
	path, ok := j.file, j.file != ""
	m.mu.Lock()
	// What the file holds decides, so a body back at an earlier version is
	// written again.
	dup := m.skipped[j.url+"\x00"+j.hash] || ok && m.cur[path] == j.hash
	m.mu.Unlock()
	if dup {
		return
	}
	if !ok {
		m.skipJob("unsafe path", j)
		return
	}
	body, err := m.load(j)
	if err != nil {
		m.skipJob(err.Error(), j)
		return
	}
	kind := "html"
	if j.js {
		kind = "js"
	}
	if err := m.write(path, m.format(kind, body)); err != nil {
		m.skipJob(err.Error(), j)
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
		if s == "." || s == ".." || dotGit(s) || strings.ContainsAny(s, "/\\") || strings.ContainsFunc(s, isControl) || len(s) > 255 {
			return "", false
		}
	}
	return strings.Join(segs, "/"), true
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// dotGit reports a segment git would take for .git, in any case: git~1
// (its NTFS short name), either with trailing dots or spaces or an NTFS
// stream (:x), or .git with code points HFS+ ignores.
func dotGit(s string) bool {
	s = strings.Map(func(r rune) rune {
		if r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x206a && r <= 0x206f || r == 0xfeff {
			return -1
		}
		return r
	}, s)
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, ". ")
	return strings.EqualFold(s, ".git") || strings.EqualFold(s, "git~1")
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
// changed for 5 s, or 60 s after the first change. Files a failed commit
// held go into the next one, tried after 60 s if nothing changes.
func (m *mirror) committer() {
	defer close(m.done)
	var first, last time.Time
	timer := time.NewTimer(5 * time.Second) // for what the last run left
	flush := func() {
		first = time.Time{}
		if len(m.pending) == 0 {
			return
		}
		if _, err := m.commit(m.pending); err != nil {
			log.Printf("mirror commit: %v", err)
			timer.Reset(60 * time.Second)
			return
		}
		m.pending = map[string]change{}
	}
	var packing atomic.Bool
	var packedAt time.Time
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
			m.pending[c.path] = c
			due := last.Add(5 * time.Second)
			if cap := first.Add(60 * time.Second); cap.Before(due) {
				due = cap
			}
			timer.Reset(time.Until(due))
		case <-timer.C:
			flush()
			if time.Since(packedAt) > time.Hour && packing.CompareAndSwap(false, true) {
				packedAt = time.Now()
				go func() {
					defer packing.Store(false)
					if err := m.pack(10_000); err != nil {
						log.Printf("mirror pack: %v", err)
					}
				}()
			}
		}
	}
}

// pack moves the mirror's loose objects, a file each, into a pack file with
// the user's git: go-git's packer holds them all in memory. 50,000 took 60 s at
// low priority and 73 MB, and shrank from 473 MB to 152 MB. Like git's own
// background task, it deletes an object's file only in the run after the one
// that packed it, so a commit meanwhile finds it either way. A run that is cut
// short changes nothing, and a later one does its work.
func (m *mirror) pack(least int) error {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil // the objects stay loose
	}
	// Without the command line tools, a Mac's git only opens a window to install them.
	if gitBin == "/usr/bin/git" && runtime.GOOS == "darwin" && exec.Command("xcode-select", "-p").Run() != nil {
		return nil
	}
	dir := filepath.Join(m.dir, ".git")
	run := func(in string, args ...string) error {
		cmd := exec.Command("nice", append([]string{"-n", "10", gitBin, "--git-dir=" + dir}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull} // no GIT_* that names another repo
		cmd.Stdin = strings.NewReader(in)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
		}
		return nil
	}
	// What a run left that was killed or filled the disk: git never looks at it.
	packs := filepath.Join(dir, "objects", "pack")
	entries, _ := os.ReadDir(packs)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && strings.HasPrefix(e.Name(), "tmp_") && time.Since(info.ModTime()) > time.Hour {
			os.Remove(filepath.Join(packs, e.Name()))
		}
	}
	// git also deletes folders this empties, one of which a commit may be about
	// to move an object into. go-git must then look for the packs again.
	m.gitMu.Lock()
	err = run("", "prune-packed", "--quiet")
	m.pruned = true
	m.gitMu.Unlock()
	if err != nil {
		return err
	}
	const most = 50_000
	var loose []string
	for i := 0; i < 256 && len(loose) < most; i++ {
		d := fmt.Sprintf("%02x", i)
		entries, _ := os.ReadDir(filepath.Join(dir, "objects", d))
		for _, e := range entries {
			// Not a temporary file, nor an empty one a power cut left: git gives up at it.
			if info, err := e.Info(); err == nil && len(e.Name()) == 38 && info.Size() > 0 {
				loose = append(loose, d+e.Name())
			}
		}
	}
	if len(loose) < least {
		return nil
	}
	return run(strings.Join(loose, "\n")+"\n", "-c", "pack.threads=1", "-c", "pack.windowMemory=32m", "-c", "core.bigFileThreshold=1m",
		"pack-objects", "--quiet", filepath.Join(packs, "pack"))
}

// heldIndex keeps the git index in memory while a commit adds its files.
// go-git reads and rewrites the whole index for each: 45 ms a file in a
// mirror of 25,000.
type heldIndex struct {
	storage.Storer
	idx *index.Index
}

func (s *heldIndex) Index() (*index.Index, error)    { return s.idx, nil }
func (s *heldIndex) SetIndex(idx *index.Index) error { s.idx = idx; return nil }

// commit adds each path with SkipStatus (without it go-git re-hashes the
// whole worktree per Add) and records the versions.
func (m *mirror) commit(files map[string]change) (string, error) {
	m.gitMu.Lock()
	defer m.gitMu.Unlock()
	if s, ok := m.repo.Storer.(*filesystem.Storage); ok && m.pruned {
		s.Reindex() // go-git looks for packs only once
		m.pruned = false
	}
	idx, err := m.repo.Storer.Index()
	if err != nil {
		return "", err
	}
	repo := *m.repo
	repo.Storer = &heldIndex{m.repo.Storer, idx}
	wt, err := repo.Worktree()
	if err != nil {
		return "", err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	added := paths[:0]
	for _, p := range paths {
		// A path go-git refuses is left out, so it can't keep the others out.
		if err := wt.AddWithOptions(&git.AddOptions{Path: p, SkipStatus: true}); err != nil {
			log.Printf("mirror commit: left out %q: %v", p, err)
			// A file that went missing midway has an entry without a hash, which ends Commit in a panic.
			if e, err := idx.Entry(p); err == nil && e.Hash.IsZero() {
				idx.Remove(p)
			}
			m.w.count("mirror_skipped")
			continue
		}
		added = append(added, p)
	}
	paths = added
	if len(paths) == 0 {
		return "", nil
	}
	if err := m.repo.Storer.SetIndex(idx); err != nil {
		return "", err
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "px: %d files\n\n", len(paths))
	for _, p := range paths {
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

// rawElements go on one line with their content as it is: text the parser
// keeps raw, and whitespace that matters (pre, textarea, title).
var rawElements = map[string]bool{"script": true, "style": true, "pre": true, "textarea": true, "title": true,
	"noscript": true, "iframe": true, "xmp": true, "noembed": true, "noframes": true, "plaintext": true}

// rawText are the elements whose text the parser keeps raw, entities and markup included.
var rawText = map[string]bool{"script": true, "style": true, "noscript": true, "iframe": true,
	"xmp": true, "noembed": true, "noframes": true, "plaintext": true}

// escapeText escapes only what text needs, so It's stays It's.
var escapeText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// indentHTML re-renders a parsed document one element per line, indented.
// Text and comments keep what they say.
func indentHTML(b *bytes.Buffer, n *html.Node, depth int) {
	pad := strings.Repeat("  ", depth)
	switch n.Type {
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			indentHTML(b, c, depth)
		}
	case html.DoctypeNode:
		b.WriteString(pad)
		html.Render(b, n)
		b.WriteString("\n")
	case html.CommentNode:
		b.WriteString(pad + "<!--" + n.Data + "-->\n")
	case html.TextNode:
		if t := strings.Trim(n.Data, " \t\n\f\r"); t != "" { // HTML's whitespace: a lone &nbsp; stays
			b.WriteString(pad + escapeText(t) + "\n")
		}
	case html.ElementNode:
		b.WriteString(pad)
		if rawElements[n.Data] || n.FirstChild == nil {
			renderAsIs(b, n)
			b.WriteString("\n")
			return
		}
		b.WriteString(openTag(n) + "\n")
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			indentHTML(b, ch, depth+1)
		}
		b.WriteString(pad + "</" + n.Data + ">\n")
	}
}

// openTag renders n's start tag.
func openTag(n *html.Node) string {
	c := *n
	c.FirstChild, c.LastChild = nil, nil
	var open bytes.Buffer
	html.Render(&open, &c)
	return strings.TrimSuffix(open.String(), "</"+n.Data+">")
}

// renderAsIs writes n with no layout added, its text and comments as
// indentHTML writes them, and raw text verbatim.
func renderAsIs(b *bytes.Buffer, n *html.Node) {
	switch n.Type {
	case html.TextNode:
		if p := n.Parent; p != nil && p.Namespace == "" && rawText[p.Data] {
			b.WriteString(n.Data)
		} else {
			b.WriteString(escapeText(n.Data))
		}
	case html.CommentNode:
		b.WriteString("<!--" + n.Data + "-->")
	case html.ElementNode:
		if n.FirstChild == nil {
			html.Render(b, n)
			return
		}
		b.WriteString(openTag(n))
		// The parser drops the newline right after <pre>, so a second one must stay.
		if c := n.FirstChild; c.Type == html.TextNode && strings.HasPrefix(c.Data, "\n") && (n.Data == "pre" || n.Data == "listing" || n.Data == "textarea") {
			b.WriteByte('\n')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderAsIs(b, c)
		}
		if n.Data != "plaintext" { // nothing ends it
			b.WriteString("</" + n.Data + ">")
		}
	default:
		html.Render(b, n)
	}
}

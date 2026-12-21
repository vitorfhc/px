package main

import (
	"database/sql"
	"flag"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const staticHelp = `px static ls [--host RE] [--path RE] [--limit N]
px static info FILE|URL [--limit N]

The JS/HTML mirror: a folder of formatted files, one git commit per burst of
changes. ls prints each file (relative to the mirror folder, named on stderr),
its current request id, its number of versions and its URL. info prints one
file's URL, versions, the pages that loaded it (from the Referer header in
history) and the mirrored files it loaded.

  -t NAME      target
  --host RE    the URL's host matches RE in whole (case ignored)
  --path RE    the file's path matches RE anywhere
  --limit N    lines per list (default 20)

Examples:
  px static ls --path 'main'
  px static ls --host 'app\.acme\.com' --limit 200
  px static info app.acme.com/assets/main.4f2a.js
  px static info 'https://app.acme.com/assets/main.4f2a.js?v=3'
  px static info app.acme.com/index.inline-1.js --limit 100
`

func setupStatic(fs *flag.FlagSet) func([]string) error {
	host := fs.String("host", "", "")
	path := fs.String("path", "", "")
	limit := fs.Int("limit", 0, "")
	return func(args []string) error {
		if len(args) == 0 || args[0] != "ls" && args[0] != "info" {
			return usage("px static ls|info: px static --help")
		}
		if isSet(fs, "limit") {
			stdout.budget = 0
		}
		n := 20
		if *limit > 0 {
			n = *limit
		}
		stdout.hint = "--limit " + strconv.Itoa(n)
		tg, err := resolve()
		if err != nil {
			return err
		}
		db, err := openRead(tg.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		if args[0] == "ls" {
			if len(args) > 1 {
				return usage("px static ls takes no arguments: px static --help")
			}
			return staticLs(db, tg, *host, *path, n)
		}
		if len(args) != 2 {
			return usage("px static info FILE|URL")
		}
		return staticInfo(db, tg, args[1], n)
	}
}

func staticLs(db *sql.DB, tg *target, host, path string, limit int) error {
	hostRE, err := compile("host", host, `(?i)^(?:%s)$`)
	if err != nil {
		return err
	}
	pathRE, err := compile("path", path, `%s`)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT f.path, f.req_id, f.url, (SELECT COUNT(*) FROM static_versions v WHERE v.path=f.path)
		FROM static_files f ORDER BY f.path`)
	if err != nil {
		return err
	}
	defer rows.Close()
	note("mirror: %s", tg.mirrorDir())
	shown, total, cutAny := 0, 0, false
	for rows.Next() {
		var p, u string
		var id, versions int64
		rows.Scan(&p, &id, &u, &versions)
		if host != "" {
			pu, err := url.Parse(u)
			if err != nil || !hostRE.MatchString(pu.Hostname()) {
				continue
			}
		}
		if path != "" && !pathRE.MatchString(p) {
			continue
		}
		total++
		if shown == limit {
			continue
		}
		shown++
		line, c := cutLine(fmt.Sprintf("%s  #%d  %d versions  %s", p, id, versions, u), 160)
		cutAny = cutAny || c
		stdout.printf("%s\n", line)
	}
	if cutAny {
		note("lines ending in … were cut at 160 chars: px static info FILE prints the full URL")
	}
	switch {
	case total == 0:
		note("0 files. The mirror holds JS, and HTML a browser loaded as a page, from 2xx responses")
	case shown < total:
		note("%d shown. More: --limit %d, or narrow with --host/--path", shown, total)
	}
	return nil
}

// staticFile finds a mirrored file by its path (relative to the mirror
// folder, or any path inside it) or by URL.
func staticFile(db *sql.DB, tg *target, arg string) (path, u string, id int64, hash string, err error) {
	var cands []string
	if strings.Contains(arg, "://") {
		pu, perr := url.Parse(arg)
		if perr != nil {
			return "", "", 0, "", usage("%q: %v", arg, perr)
		}
		port, _ := strconv.Atoi(pu.Port())
		if port == 0 {
			port = 443
			if pu.Scheme == "http" {
				port = 80
			}
		}
		for _, js := range []bool{true, false} {
			if p, ok := mirrorPath(pu.Hostname(), port, pu.EscapedPath(), js); ok {
				cands = append(cands, p)
			}
		}
	} else {
		cands = append(cands, filepath.ToSlash(filepath.Clean(arg)))
		if abs, aerr := filepath.Abs(arg); aerr == nil {
			dir := tg.mirrorDir()
			if d, e := filepath.EvalSymlinks(dir); e == nil {
				dir = d
			}
			if a, e := filepath.EvalSymlinks(abs); e == nil {
				abs = a
			}
			if rel, e := filepath.Rel(dir, abs); e == nil && !strings.HasPrefix(rel, "..") {
				cands = append([]string{filepath.ToSlash(rel)}, cands...)
			}
		}
	}
	for _, p := range cands {
		err = db.QueryRow("SELECT path, url, req_id, hash FROM static_files WHERE path=?", p).Scan(&path, &u, &id, &hash)
		if err == nil {
			return
		}
	}
	return "", "", 0, "", usage("%s is not a mirrored file: px static ls", arg)
}

// rawPath is the request path in a URL that row.url() built, as px stored
// it: url.Parse would escape ^ | { } and non-ASCII bytes again.
func rawPath(u string) string {
	_, rest, _ := strings.Cut(u, "://")
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		return "/"
	}
	p, _, _ := strings.Cut(rest[i:], "?")
	return p
}

// urlMax cuts the url: line of px static info; px show prints the request
// line whole.
const urlMax = 2000

// noQuery drops a URL's query and fragment.
func noQuery(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i]
	}
	return s
}

func origin(s string) string {
	pu, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return pu.Scheme + "://" + pu.Host
}

func staticInfo(db *sql.DB, tg *target, arg string, limit int) error {
	path, u, id, hash, err := staticFile(db, tg, arg)
	if err != nil {
		return err
	}
	note("mirror: %s", tg.mirrorDir())
	shown := u
	if total := utf8.RuneCountInString(u); total > urlMax {
		shown = u[:runeOffset(u, urlMax)] + fmt.Sprintf("…+%s chars: px show %d --req --head --max %d", comma(total-urlMax), id, total)
	}
	stdout.printf("file: %s\nurl: %s\nrequest: %d  sha256 %s\n", path, shown, id, hash)

	rows, err := db.Query("SELECT commit_hash, req_id, t_ms FROM static_versions WHERE path=? ORDER BY rowid DESC", path)
	if err != nil {
		return err
	}
	var versions []string
	for rows.Next() {
		var c string
		var rid, t int64
		rows.Scan(&c, &rid, &t)
		versions = append(versions, fmt.Sprintf("  %.7s  #%d  %s", c, rid, time.UnixMilli(t).Format("2006-01-02 15:04:05")))
	}
	rows.Close()
	list("versions (newest first; git show COMMIT:"+path+")", versions, limit)

	// The requests that fetched the file: the same scheme, host, port and
	// path; the query doesn't matter.
	pu, err := url.Parse(u)
	if err != nil {
		return err
	}
	port, _ := strconv.Atoi(pu.Port())
	if port == 0 {
		port = map[string]int{"http": 80, "https": 443}[pu.Scheme]
	}
	rows, err = db.Query(`SELECT id, label FROM requests WHERE host=? AND port=? AND scheme=? AND path=? AND status BETWEEN 200 AND 299 ORDER BY id DESC`,
		strings.ToLower(pu.Hostname()), port, pu.Scheme, rawPath(u))
	if err != nil {
		return err
	}
	type fetch struct {
		id    int64
		label string
	}
	var fetches []fetch
	for rows.Next() {
		var f fetch
		rows.Scan(&f.id, &f.label)
		fetches = append(fetches, f)
	}
	rows.Close()
	self := origin(u)
	seen := map[string]bool{}
	var by []string
	for _, f := range fetches {
		raw := getHeaders(db, f.id, 0)
		ref := headerValue(raw, "Referer")
		if ref == "" {
			continue
		}
		from := noQuery(ref)
		if o := origin(ref); o != self {
			from = "origin " + o
		}
		dest := headerValue(raw, "Sec-Fetch-Dest")
		key := fmt.Sprintf("%s  %s  %s", or(f.label, "-"), or(dest, "-"), from)
		if !seen[key] {
			seen[key] = true
			by = append(by, fmt.Sprintf("  #%d  %s", f.id, key))
		}
	}
	cutAny := list("loaded by (newest request, label, Sec-Fetch-Dest, Referer)", by, limit)

	// The mirrored files whose requests had this file's URL as Referer.
	files := map[string]bool{}
	rows, err = db.Query("SELECT path FROM static_files")
	if err != nil {
		return err
	}
	for rows.Next() {
		var p string
		rows.Scan(&p)
		files[p] = true
	}
	rows.Close()
	// A cross-origin Referer names only an origin, never a page, so only
	// same-origin requests count.
	rows, err = db.Query(`SELECT id, scheme, host, port, path, ctype FROM requests WHERE status BETWEEN 200 AND 299 AND
		(ctype LIKE '%javascript%' OR ctype LIKE '%ecmascript%' OR ctype LIKE '%text/html%') ORDER BY id DESC`)
	if err != nil {
		return err
	}
	type cand struct {
		id   int64
		path string
	}
	var cands []cand
	for rows.Next() {
		var r row
		var ct string
		rows.Scan(&r.id, &r.scheme, &r.host, &r.port, &r.path, &ct)
		if r.scheme+"://"+r.authority() != self {
			continue
		}
		ct = strings.ToLower(ct)
		js := strings.Contains(ct, "javascript") || strings.Contains(ct, "ecmascript")
		if mp, ok := mirrorPath(r.host, r.port, r.path, js); ok && files[mp] && mp != path {
			cands = append(cands, cand{r.id, mp})
		}
	}
	rows.Close()
	want := noQuery(u)
	loaded := map[string]bool{}
	var loads []string
	for _, c := range cands {
		if loaded[c.path] {
			continue
		}
		if noQuery(headerValue(getHeaders(db, c.id, 0), "Referer")) == want {
			loaded[c.path] = true
			loads = append(loads, fmt.Sprintf("  #%d  %s", c.id, c.path))
		}
	}
	if list("loads (mirrored files whose requests had this URL as Referer)", loads, limit) || cutAny {
		note("lines ending in … were cut at 160 chars: px show ID --req --head shows request #ID")
	}
	return nil
}

// list prints a titled list of at most limit lines, each cut at 160 chars,
// and reports whether it cut one.
func list(title string, lines []string, limit int) bool {
	stdout.printf("%s:\n", title)
	if len(lines) == 0 {
		stdout.printf("  none\n")
	}
	cutAny := false
	for i, l := range lines {
		if i == limit {
			stdout.printf("  … %d more: --limit %d\n", len(lines)-limit, len(lines))
			break
		}
		l, c := cutLine(l, 160)
		cutAny = cutAny || c
		stdout.printf("%s\n", l)
	}
	return cutAny
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

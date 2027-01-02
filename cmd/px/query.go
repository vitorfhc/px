package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

// filters are the history filters every query command shares; all must match.
type filters struct {
	host, notHost, method, status, label string
	path, notPath, ct, req, resp         string
	since, until                         string
	sse, ws, pending                     bool

	reqRE, respRE *regexp.Regexp
}

func addFilters(fs *flag.FlagSet, f *filters) {
	fs.StringVar(&f.host, "host", "", "")
	fs.StringVar(&f.notHost, "not-host", "", "")
	fs.StringVar(&f.method, "method", "", "")
	fs.StringVar(&f.status, "status", "", "")
	fs.StringVar(&f.label, "label", "", "")
	fs.StringVar(&f.path, "path", "", "")
	fs.StringVar(&f.notPath, "not-path", "", "")
	fs.StringVar(&f.ct, "ct", "", "")
	fs.StringVar(&f.req, "req", "", "")
	fs.StringVar(&f.resp, "resp", "", "")
	fs.StringVar(&f.since, "since", "", "")
	fs.StringVar(&f.until, "until", "", "")
	fs.BoolVar(&f.sse, "sse", false, "")
	fs.BoolVar(&f.ws, "ws", false, "")
	fs.BoolVar(&f.pending, "pending", false, "")
}

const filterHelp = `Filters (RE2, single-quoted; all must match):
  --host RE, --not-host RE, --method RE   whole value, case-insensitive
  --status RE, --label RE                 whole value (--status '5..')
  --path RE, --not-path RE                search the path, or path?query
  --ct RE                                 search the response Content-Type
  --since T, --until T                    10m, 2h, 7d, or RFC 3339
  --req RE, --resp RE                     search decoded headers and body
                                          (not WebSocket frames)
  --sse, --ws, --pending                  SSE responses, WebSockets, in flight
`

func (f *filters) any() bool {
	return f.host+f.notHost+f.method+f.status+f.label+f.path+f.notPath+f.ct+f.req+f.resp+f.since+f.until != "" || f.sse || f.ws || f.pending
}

// px_re(pattern, value, ...) is 1 if the RE2 pattern matches any value. It
// registers once, here, before any store opens: the driver reads its function
// list unlocked whenever it opens a connection, so registering one while px ui
// serves requests crashes it.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("px_re", -1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if len(args) == 0 {
			return nil, errors.New("px_re: no pattern")
		}
		p, _ := args[0].(string)
		re, err := cachedRE(p)
		if err != nil {
			return nil, err
		}
		for _, a := range args[1:] {
			var s string
			switch v := a.(type) {
			case string:
				s = v
			case []byte:
				s = string(v)
			case int64:
				s = strconv.FormatInt(v, 10)
			}
			if re.MatchString(s) {
				return int64(1), nil
			}
		}
		return int64(0), nil
	})
}

// reCache holds compiled px_re patterns, read without a lock since px_re
// runs once per row. It empties at about 256, so a long-running px ui that
// sees many patterns stays small.
var (
	reCache  sync.Map // pattern → *regexp.Regexp
	reCached atomic.Int64
)

func cachedRE(p string) (*regexp.Regexp, error) {
	if re, ok := reCache.Load(p); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, err
	}
	if reCached.Add(1) > 256 {
		reCache.Clear()
		reCached.Store(1)
	}
	reCache.Store(p, re)
	return re, nil
}

func compile(flag, pattern, wrap string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(fmt.Sprintf(wrap, pattern))
	if err != nil {
		return nil, usage("--%s %q: %v (single-quote it; ? . + ( [ | need a backslash)", flag, pattern, err)
	}
	return re, nil
}

// where builds the SQL condition. Its regexes go to px_re as bound
// parameters; px_re registers in init, before any store opens, since SQLite
// functions apply to connections opened after they register. hosts is filled
// in later by resolveHosts, or matchHosts.
type where struct {
	conds             []string
	args              []any
	hostRE, notHostRE *regexp.Regexp
	since             int64 // --since in ms, or 0
	ahead             bool  // read ahead of a page that takes long, as px ls does
}

// pathQuery is a row's path with its query, if it has one.
const pathQuery = "path||CASE query WHEN '' THEN '' ELSE '?'||query END"

func (f *filters) build() (*where, error) {
	w := &where{}
	add := func(flag, pattern, wrap, expr string) error {
		if pattern == "" {
			return nil
		}
		re, err := compile(flag, pattern, wrap)
		if err != nil {
			return err
		}
		w.conds = append(w.conds, expr)
		w.args = append(w.args, re.String())
		return nil
	}
	var err error
	if f.host != "" {
		if w.hostRE, err = compile("host", f.host, `(?i)^(?:%s)$`); err != nil {
			return nil, err
		}
	}
	if f.notHost != "" {
		if w.notHostRE, err = compile("not-host", f.notHost, `(?i)^(?:%s)$`); err != nil {
			return nil, err
		}
	}
	for _, e := range []error{
		add("method", f.method, `(?i)^(?:%s)$`, "px_re(?, method)"),
		add("status", f.status, `^(?:%s)$`, "px_re(?, status)"),
		add("label", f.label, `^(?:%s)$`, "px_re(?, label)"),
		add("path", f.path, `%s`, "px_re(?, path, "+pathQuery+")"),
		add("not-path", f.notPath, `%s`, "NOT px_re(?, path, "+pathQuery+")"),
		add("ct", f.ct, `(?i)%s`, "px_re(?, ctype)"),
	} {
		if e != nil {
			return nil, e
		}
	}
	for _, t := range []struct{ v, op string }{{f.since, ">="}, {f.until, "<="}} {
		if t.v == "" {
			continue
		}
		tm, err := parseTime(t.v)
		if err != nil {
			return nil, err
		}
		w.conds = append(w.conds, "start_ms "+t.op+" ?")
		w.args = append(w.args, tm.UnixMilli())
		if t.op == ">=" {
			w.since = tm.UnixMilli()
		}
	}
	if f.sse {
		w.conds = append(w.conds, "kind<>'http' AND kind='sse'") // as requests_kind has it, or SQLite won't use it
	}
	if f.ws {
		w.conds = append(w.conds, "kind<>'http' AND kind='ws'")
	}
	if f.pending {
		w.conds = append(w.conds, "seq=0 AND state='pending'") // seq is 0 until a row is final, and has an index
	}
	if f.req != "" {
		if f.reqRE, err = compile("req", f.req, "%s"); err != nil {
			return nil, err
		}
	}
	if f.resp != "" {
		if f.respRE, err = compile("resp", f.resp, "%s"); err != nil {
			return nil, err
		}
	}
	return w, nil
}

// hostsSQL lists the distinct hosts, seeking from each to the next in the host
// index. For SELECT DISTINCT host SQLite does so only when its statistics say
// 12 rows per host or more, and else reads the whole index.
const hostsSQL = `WITH RECURSIVE h(host) AS (SELECT MIN(host) FROM requests
	UNION ALL SELECT (SELECT MIN(host) FROM requests WHERE host > h.host) FROM h WHERE host IS NOT NULL)
	SELECT host FROM h WHERE host IS NOT NULL`

// resolveHosts runs a host regex over the distinct hosts, then lets the host
// index do the rest.
func (w *where) resolveHosts(db *sql.DB) error {
	for _, h := range []struct {
		re  *regexp.Regexp
		not string
	}{{w.hostRE, ""}, {w.notHostRE, "NOT "}} {
		if h.re == nil {
			continue
		}
		rows, err := db.Query(hostsSQL)
		if err != nil {
			return err
		}
		var match []string
		for rows.Next() {
			var s string
			rows.Scan(&s)
			if h.re.MatchString(s) {
				match = append(match, s)
			}
		}
		rows.Close()
		if len(match) == 0 {
			if h.not == "" {
				w.conds = append(w.conds, "0")
			}
			continue
		}
		// One parameter: SQLite takes at most 32,766, and a store can hold more hosts.
		b, _ := json.Marshal(match)
		w.conds = append(w.conds, "host "+h.not+"IN (SELECT value FROM json_each(?))")
		w.args = append(w.args, string(b))
	}
	w.hostRE, w.notHostRE = nil, nil
	return nil
}

// matchHosts checks the host regexes on each row instead, for --follow,
// which must see hosts that first appear while it runs.
func (w *where) matchHosts() {
	if w.hostRE != nil {
		w.conds = append(w.conds, "px_re(?, host)")
		w.args = append(w.args, w.hostRE.String())
	}
	if w.notHostRE != nil {
		w.conds = append(w.conds, "NOT px_re(?, host)")
		w.args = append(w.args, w.notHostRE.String())
	}
	w.hostRE, w.notHostRE = nil, nil
}

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return "1"
	}
	return strings.Join(w.conds, " AND ")
}

// scan walks matching rows by id, newest first (or oldest first with asc),
// calling fn until it returns false. Body filters are checked in Go, a page
// at a time, so no read transaction stays open while bodies are decoded. It
// ends early with ctx.
func scan(ctx context.Context, db *sql.DB, dir string, f *filters, w *where, asc bool, bound int64, limit int, fn func(*row) bool) error {
	if err := w.resolveHosts(db); err != nil {
		return err
	}
	order, cmp := "DESC", "<"
	if asc {
		order, cmp = "ASC", ">"
	}
	page := 500
	bodies := f.reqRE != nil || f.respRE != nil
	if !bodies && limit > 0 && limit < page {
		page = limit
	}
	match := f.bodyMatcher(db, dir)
	// Newest first, --since ends the scan at the oldest id of the period, where
	// start_ms alone would have SQLite read on to the first row. The first 1,000
	// rows of the period name that id, unless the clock was set back.
	var floor sql.NullInt64
	if w.since > 0 && !asc {
		var top int64
		if err := db.QueryRowContext(ctx, `SELECT MIN(id), (SELECT COALESCE(MAX(id),0) FROM requests) FROM `+periodStart, w.since).Scan(&floor, &top); err != nil || !floor.Valid {
			return err
		}
		if !f.floorPays(floor.Int64, top) {
			floor = sql.NullInt64{}
		}
	}
	for {
		q := "SELECT " + rowCols + " FROM requests WHERE " + w.sql()
		args := append([]any{}, w.args...)
		if floor.Valid {
			q += " AND id >= ?"
			args = append(args, floor.Int64)
		}
		if bound > 0 {
			q += " AND id " + cmp + " ?"
			args = append(args, bound)
		}
		q += " ORDER BY id " + order + " LIMIT " + strconv.Itoa(page)
		stop := func() {}
		if w.ahead {
			lo, hi := floor.Int64, bound
			if asc {
				lo, hi = bound, 0
			}
			stop = startAhead(ctx, db, lo, hi, asc)
		}
		batch, err := readPage(ctx, db, q, args)
		stop()
		if err != nil {
			return err
		}
		// A few at a time, so that a small --limit doesn't decode a whole page.
		for rows := range slices.Chunk(batch, 8*readers) {
			matched := make([]bool, len(rows))
			if bodies {
				each(len(rows), func(i int) { matched[i] = ctx.Err() == nil && match(rows[i]) })
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			for i, r := range rows {
				bound = r.id
				if (!bodies || matched[i]) && !fn(r) {
					return nil
				}
			}
		}
		if len(batch) < page {
			if !floor.Valid {
				return nil
			}
			// Rows from before the clock was set back. +id, or SQLite walks the ids.
			var below sql.NullInt64
			if err := db.QueryRowContext(ctx, "SELECT MIN(+id) FROM requests INDEXED BY requests_start WHERE start_ms >= ? AND id < ?",
				w.since, floor.Int64).Scan(&below); err != nil || !below.Valid {
				return err
			}
			if bound == 0 || floor.Int64 < bound {
				bound = floor.Int64
			}
			floor = below
		}
	}
}

// periodStart is the first 1,000 rows of a period.
const periodStart = "(SELECT id FROM requests INDEXED BY requests_start WHERE start_ms >= ? ORDER BY start_ms LIMIT 1000)"

// floorPays reports whether ending a scan at the id floor saves more than it
// costs: once the rows run out, a pass over the time index of the whole period,
// 1.5 s for 2.5M rows. It saves reading the ids below, which the index of a
// host, a kind or the pending rows mostly saves already.
func (f *filters) floorPays(floor, top int64) bool {
	saved := floor
	if f.host != "" || f.sse || f.ws || f.pending {
		saved = min(saved, 200_000)
	}
	return top-floor <= saved
}

func readPage(ctx context.Context, db *sql.DB, q string, args []any) ([]*row, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []*row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		batch = append(batch, r)
	}
	return batch, rows.Err()
}

// readers is how many goroutines read a store at once. Its rows lie scattered
// between headers, so reading many waits for one small read after another: for
// the disk, so a machine with few CPUs needs as many.
const readers = 8

// each calls fn for 0 to n-1, several at once.
func each(n int, fn func(int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(n, readers) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				fn(i)
			}
		})
	}
	wg.Wait()
}

// eachRange calls fn for the ranges of ids, from < id <= to, that make up lo to
// hi, several at once, the lowest first with asc and else the highest, until
// ctx ends.
func eachRange(ctx context.Context, lo, hi int64, asc bool, fn func(from, to int64)) {
	const size = 20000
	each(int((hi-lo+size-1)/size), func(i int) {
		from := lo + int64(i)*size
		if !asc {
			from = hi - int64(i+1)*size
		}
		if ctx.Err() == nil {
			fn(max(lo, from), min(hi, from+size))
		}
	})
}

// startAhead reads the rows from id lo to hi, or to the newest if hi is 0, into
// the system's file cache ahead of a query that takes over 100 ms, until stop is
// called. A query that matches little then takes 3 s on a store of 2.9M
// requests, not 16 s.
func startAhead(ctx context.Context, db *sql.DB, lo, hi int64, asc bool) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	t := time.AfterFunc(100*time.Millisecond, func() {
		var top int64
		if db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM requests").Scan(&top) != nil {
			return
		}
		if hi == 0 || hi > top {
			hi = top
		}
		eachRange(ctx, lo, hi, asc, func(from, to int64) {
			var n int64
			db.QueryRowContext(ctx, "SELECT COUNT(ttfb_ms) FROM requests NOT INDEXED WHERE id > ? AND id <= ?", from, to).Scan(&n)
		})
	})
	return func() { t.Stop(); cancel() }
}

// bodyMatcher returns the check for --req and --resp. It decodes each body hash
// once per side: each side has its own pattern. Goroutines can share it.
func (f *filters) bodyMatcher(db *sql.DB, dir string) func(*row) bool {
	var cache sync.Map
	return func(r *row) bool {
		return bodyMatch(db, dir, r, 0, f.reqRE, &cache) && bodyMatch(db, dir, r, 1, f.respRE, &cache)
	}
}

// bodyMatch checks a side's headers, then its decoded body.
func bodyMatch(db *sql.DB, dir string, r *row, side int, re *regexp.Regexp, cache *sync.Map) bool {
	if re == nil {
		return true
	}
	if re.MatchString(getHeaders(db, r.id, side)) {
		return true
	}
	hash, cenc := r.respHash, r.cenc
	if side == 0 {
		hash, cenc = r.reqHash, headerValue(getHeaders(db, r.id, 0), "Content-Encoding")
	}
	if hash == "" {
		return false
	}
	key := strconv.Itoa(side) + hash + "\x00" + cenc
	if m, ok := cache.Load(key); ok {
		return m.(bool)
	}
	m := false
	if rc, err := openBody(dir, hash); err == nil {
		dec, _, err := decode(rc, cenc)
		er := &errReader{r: dec}
		if err == nil {
			m = matchBody(re, er)
		}
		rc.Close()
		// A body that doesn't decode is searched as stored, as px show shows it.
		// It is opened again, since decode may have read part of it.
		if err != nil || !m && er.err != nil {
			if rc, err := openBody(dir, hash); err == nil {
				m = matchBody(re, rc)
				rc.Close()
			}
		}
	}
	cache.Store(key, m)
	return m
}

var bodyBufs = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// matchBody reports whether re matches what r holds. A regex searches bytes in
// memory several times faster than a reader, so only a large body is streamed.
func matchBody(re *regexp.Regexp, r io.Reader) bool {
	const inMemory = 4 << 20
	buf := bodyBufs.Get().(*bytes.Buffer)
	defer bodyBufs.Put(buf)
	buf.Reset()
	if n, _ := buf.ReadFrom(io.LimitReader(r, inMemory)); n < inMemory {
		return re.Match(buf.Bytes())
	}
	return re.MatchReader(bufio.NewReader(io.MultiReader(buf, r)))
}

// errReader keeps the first read error, which MatchReader takes for the end.
type errReader struct {
	r   io.Reader
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF && e.err == nil {
		e.err = err
	}
	return n, err
}

// headerValue returns the first value of name in serialized headers.
func headerValue(raw, name string) string {
	for _, l := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(l, ": ")
		if ok && strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

const lsHelp = `px ls [filters] [--limit N] [--before-id N] [--after-id N] [--follow DUR] [--json] [--ids]

History, newest first; with --after-id, oldest first. One line per request:
  id  time  label  method status  kind  size  duration (or state)  url

` + filterHelp + `
Flags:
  --limit N        rows (default 20)
  --before-id N    older than N;  --after-id N  newer than N, oldest first
                   (both: the ids between them)
  --follow DUR     print rows as they finish, for up to DUR (or --limit rows)
  --json           one JSON object per line;  --ids  ids only
  -t NAME          target

Examples:
  px ls --host '.*\.acme\.com' --not-path 'metrics|\.png$'
  px ls --method 'POST' --status '5..' --since 10m
  id=$(px ls --ids --limit 1); (ask for the click); px ls --after-id ${id:-0} --follow 60s
`

func setupLs(fs *flag.FlagSet) func([]string) error {
	f := &filters{}
	addFilters(fs, f)
	limit := fs.Int("limit", 20, "")
	before := fs.Int64("before-id", 0, "")
	after := fs.Int64("after-id", 0, "")
	follow := fs.Duration("follow", 0, "")
	asJSON := fs.Bool("json", false, "")
	ids := fs.Bool("ids", false, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px ls takes no arguments: px ls --help")
		}
		if *limit < 1 {
			return usage("--limit %d: use 1 or more: px ls --limit 20", *limit)
		}
		if isSet(fs, "limit") {
			stdout.budget = 0
		}
		stdout.hint = "--limit " + strconv.Itoa(*limit)
		w, err := f.build()
		if err != nil {
			return err
		}
		hasAfter := isSet(fs, "after-id") // 0 is the id before the first
		if hasAfter && *before > 0 {      // the ids between them, oldest first
			w.conds = append(w.conds, "id < ?")
			w.args = append(w.args, *before)
		}
		tg, err := resolve()
		if err != nil {
			return err
		}
		db, err := openRead(tg.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		p := &lsPrinter{json: *asJSON, ids: *ids, now: time.Now()}
		if *follow > 0 {
			if !hasAfter {
				*after = -1
			}
			return followRows(db, tg.dir, f, w, *after, *limit, *follow, p)
		}
		bound, asc := *before, false
		if hasAfter {
			bound, asc = *after, true
		}
		w.ahead = true
		n, last := 0, int64(0)
		err = scan(context.Background(), db, tg.dir, f, w, asc, bound, *limit, func(r *row) bool {
			p.print(r)
			n++
			last = r.id
			return n < *limit
		})
		if err != nil {
			return err
		}
		p.done()
		switch {
		case n == 0:
			noMatches()
		case n == *limit && asc:
			note("%d shown (oldest first). More: --after-id %d", n, last)
		case n == *limit:
			note("%d shown (newest first). More: --before-id %d", n, last)
		default:
			note("%d shown", n)
		}
		return nil
	}
}

func noMatches() {
	note("0 matches. --host, --method, --status and --label match the whole value (--host '.*\\.acme\\.com'); ? . + ( [ | need a backslash")
}

type lsPrinter struct {
	json, ids bool
	now       time.Time
	cut       bool
}

func (p *lsPrinter) print(r *row) {
	if p.ids {
		stdout.printf("%d\n", r.id)
		return
	}
	u := r.url()
	if r.scheme == "https" {
		u = strings.TrimPrefix(u, "https://")
	}
	if p.json {
		b, _ := json.Marshal(map[string]any{"id": r.id, "time": time.UnixMilli(r.start).Format(time.RFC3339), "label": r.label,
			"method": r.method, "status": r.status, "kind": r.kind, "size": r.respLen, "dur_ms": r.dur, "state": r.state, "url": r.url()})
		stdout.printf("%s\n", b)
		return
	}
	status := "-"
	if r.status != 0 {
		status = strconv.Itoa(r.status)
	}
	dur := r.state
	if r.state == "done" {
		dur = (time.Duration(r.dur) * time.Millisecond).Round(100 * time.Millisecond).String()
		if r.dur < 100 {
			dur = strconv.FormatInt(r.dur, 10) + "ms"
		}
	}
	line, c := cutLine(fmt.Sprintf("%d  %s  %s  %s %s  %s  %s  %s  %s", r.id, clock(r.start, p.now), r.label, r.method, status, r.kind, size(r.respLen), dur, u), 160)
	p.cut = p.cut || c
	stdout.printf("%s\n", line)
}

func (p *lsPrinter) done() {
	if p.cut {
		note("lines ending in … were cut at 160 chars: px show ID --req --head prints the full URL")
	}
}

// clock prints a time as HH:MM:SS today, or with the date before today.
func clock(ms int64, now time.Time) string {
	t := time.UnixMilli(ms)
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04:05")
	}
	return t.Format("01-02 15:04")
}

// followRows prints matching rows as they reach a final state, polling seq:
// first those already final after id after, unless that is -1.
func followRows(db *sql.DB, dir string, f *filters, w *where, after int64, limit int, dur time.Duration, p *lsPrinter) error {
	w.matchHosts()
	deadline := time.Now().Add(dur)
	var seq int64
	if err := db.QueryRow("SELECT COALESCE(MAX(seq),0) FROM requests").Scan(&seq); err != nil {
		return err
	}
	n := 0
	emit := func(from, q string, args ...any) error {
		rows, err := db.Query("SELECT "+rowCols+" FROM "+from+" WHERE "+w.sql()+" AND "+q, append(append([]any{}, w.args...), args...)...)
		if err != nil {
			return err
		}
		var batch []*row
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		rows.Close()
		match := f.bodyMatcher(db, dir)
		for _, r := range batch {
			if r.seq > seq {
				seq = r.seq
			}
			if n >= limit || !match(r) {
				continue
			}
			p.print(r)
			n++
		}
		stdout.flush()
		return nil
	}
	start := seq
	if after >= 0 {
		if err := emit("requests", "id > ? AND seq > 0 AND seq <= ? ORDER BY id", after, start); err != nil {
			return err
		}
		seq = start
	}
	for n < limit && time.Now().Before(deadline) {
		// Without the hint, --sse and --ws read every row of their kind each time.
		if err := emit("requests INDEXED BY requests_seq", "seq > ? AND id > ? ORDER BY seq", seq, after); err != nil {
			return err
		}
		if n < limit {
			time.Sleep(200 * time.Millisecond)
		}
	}
	p.done()
	if n == 0 {
		note("0 matches in %s", dur)
	} else {
		note("%d shown", n)
	}
	return nil
}

const hostsHelp = `px hosts [filters] [--limit N]

Distinct hosts with their request count and the last time seen, highest
count first.

` + filterHelp + `
Flags:
  --limit N   rows (default 20)
  -t NAME     target

Examples:
  px hosts
  px hosts --not-host '.*(google|gstatic|doubleclick).*' --limit 50
  px hosts --since 1h --label 'agentA'
`

func setupHosts(fs *flag.FlagSet) func([]string) error {
	f := &filters{}
	addFilters(fs, f)
	limit := fs.Int("limit", 20, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px hosts takes no arguments: px hosts --help")
		}
		if *limit < 1 {
			return usage("--limit %d: use 1 or more: px hosts --limit 20", *limit)
		}
		if isSet(fs, "limit") {
			stdout.budget = 0
		}
		stdout.hint = "--limit " + strconv.Itoa(*limit)
		w, err := f.build()
		if err != nil {
			return err
		}
		tg, err := resolve()
		if err != nil {
			return err
		}
		db, err := openRead(tg.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		type hostRow struct {
			host string
			n    int
			last int64
		}
		var list []hostRow
		if f.reqRE == nil && f.respRE == nil {
			// With no filter but the host, the host index alone gives the counts.
			// Any other needs the rows: +host keeps SQLite from looking each one
			// up in the host index's order.
			by := "host"
			if len(w.conds) > 0 {
				by = "+host"
				var lo int64
				if w.since > 0 {
					db.QueryRow("SELECT COALESCE(MIN(id),0) FROM "+periodStart, w.since).Scan(&lo)
				}
				defer startAhead(context.Background(), db, lo, 0, true)()
			}
			if err := w.resolveHosts(db); err != nil {
				return err
			}
			rows, err := db.Query("SELECT host, c, (SELECT start_ms FROM requests WHERE id=newest) FROM (SELECT host, COUNT(*) c, MAX(id) newest"+
				" FROM requests WHERE "+w.sql()+" GROUP BY "+by+" ORDER BY c DESC, host LIMIT ?) ORDER BY c DESC, host", append(w.args, *limit)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var h hostRow
				rows.Scan(&h.host, &h.n, &h.last)
				list = append(list, h)
			}
			rows.Close()
		} else {
			idx := map[string]int{}
			w.ahead = true
			err := scan(context.Background(), db, tg.dir, f, w, false, 0, 0, func(r *row) bool {
				i, ok := idx[r.host]
				if !ok {
					i = len(list)
					idx[r.host] = i
					list = append(list, hostRow{host: r.host, last: r.start})
				}
				list[i].n++
				return true
			})
			if err != nil {
				return err
			}
			sort.Slice(list, func(i, j int) bool {
				return list[i].n > list[j].n || list[i].n == list[j].n && list[i].host < list[j].host
			})
			if len(list) > *limit {
				list = list[:*limit]
			}
		}
		now := time.Now()
		cutAny := false
		for _, h := range list {
			line, c := cutLine(fmt.Sprintf("%d  %s  %s", h.n, clock(h.last, now), h.host), 160)
			cutAny = cutAny || c
			stdout.printf("%s\n", line)
		}
		if cutAny {
			note("lines ending in … were cut at 160 chars")
		}
		if len(list) == 0 {
			noMatches()
		} else if len(list) == *limit {
			note("%d shown. More: --limit %d", len(list), *limit*5)
		}
		return nil
	}
}

package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// testStore opens a store in a new folder with its writer.
func testStore(t *testing.T, dir string) (*sql.DB, *writer) {
	t.Helper()
	for _, d := range []string{"tmp", "bodies"} {
		os.MkdirAll(filepath.Join(dir, d), 0700)
	}
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := recoverStore(db, dir); err != nil {
		t.Fatal(err)
	}
	w, err := newWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	return db, w
}

// count runs a query the way px ls does and counts the rows.
func count(t *testing.T, dir string, f *filters) int {
	t.Helper()
	w, err := f.build()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openRead(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := 0
	if err := scan(context.Background(), db, dir, f, w, false, 0, 0, func(*row) bool { n++; return true }); err != nil {
		t.Fatal(err)
	}
	return n
}

// Regex filters register no SQLite function at runtime: px ui builds new
// patterns on every request while other requests open connections, which
// crashed it with a concurrent map iteration and write in the driver.
func TestRegexFiltersConcurrent(t *testing.T) {
	dir := t.TempDir()
	db, w := testStore(t, dir)
	for _, l := range []string{"alice", "bob"} {
		id := w.begin(&row{start: time.Now().UnixMilli(), host: "h", method: "GET", path: "/" + l, query: "q=" + l, label: l}, "")
		w.respond(id, 200, "", 0, "text/plain", "", "http")
		w.finish(row{id: id, state: "done"}, "", nil)
	}
	w.close()
	db.Close()
	for _, c := range []struct {
		f    filters
		want int
	}{
		{filters{label: "alice"}, 1},
		{filters{method: "get", status: "2..", ct: "TEXT"}, 2},
		{filters{path: `q=bob$`}, 1},
		{filters{notPath: "alice"}, 1},
		{filters{label: "al"}, 0},
		{filters{label: "alice", since: "1h"}, 1},
	} {
		if n := count(t, dir, &c.f); n != c.want {
			t.Errorf("%+v: %d rows, want %d", c.f, n, c.want)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 40 {
				f := &filters{label: fmt.Sprintf("alice|g%di%d", g, i)}
				wh, err := f.build()
				if err != nil {
					errs <- err
					return
				}
				rdb, err := openRead(dir)
				if err != nil {
					errs <- err
					return
				}
				n := 0
				err = scan(context.Background(), rdb, dir, f, wh, false, 0, 0, func(*row) bool { n++; return true })
				rdb.Close()
				if err != nil || n != 1 {
					errs <- fmt.Errorf("%s: %d rows, %v", f.label, n, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	n := 0
	reCache.Range(func(_, _ any) bool { n++; return true })
	if n > 256 {
		t.Errorf("%d patterns cached", n)
	}
}

// Body filters search the stored bytes of a body that doesn't decode, as
// px show shows them, instead of panicking.
func TestBodyFilterUndecodable(t *testing.T) {
	dir := t.TempDir()
	db, w := testStore(t, dir)
	for i, c := range []struct{ cenc, body string }{
		{"aws-chunked", "plain needle"},
		{"gzip", "labelled gzip, not gzip: needle"},
		{"br", "labelled br, not br: needle"},
		{"", "identity needle"},
		{"gzip", "no match here"},
	} {
		id := w.begin(&row{host: "h", method: "POST", path: "/x"}, "Content-Encoding: "+c.cenc+"\n")
		w.respond(id, 200, "Content-Type: text/plain\n", 0, "text/plain", c.cenc, "http")
		p := filepath.Join(dir, "tmp", fmt.Sprintf("b%d", i))
		os.WriteFile(p, []byte(c.body), 0600)
		hash, n, err := hashFile(p)
		if err == nil {
			err = storeBody(dir, p, hash)
		}
		if err != nil {
			t.Fatal(err)
		}
		w.finish(row{id: id, state: "done", reqHash: hash, reqLen: n, respHash: hash, respLen: n}, "", nil)
	}
	w.close()
	db.Close()
	for _, c := range []struct {
		f    filters
		want int
	}{
		{filters{resp: "needle"}, 4},
		{filters{req: "needle"}, 4},
		{filters{resp: "nothing-at-all"}, 0},
		{filters{req: "not gzip"}, 1},
	} {
		if n := count(t, dir, &c.f); n != c.want {
			t.Errorf("%+v: %d rows, want %d", c.f, n, c.want)
		}
	}
}

// pruneTarget adds target t in a new PX_HOME and returns a func that runs
// px prune on it.
func pruneTarget(t *testing.T) func(args ...string) {
	t.Setenv("PX_HOME", t.TempDir())
	t.Setenv("PX_TARGET", "t")
	if err := setupTarget(flag.NewFlagSet("target", flag.ContinueOnError))([]string{"add", "t"}); err != nil {
		t.Fatal(err)
	}
	return func(args ...string) {
		t.Helper()
		fs := flag.NewFlagSet("prune", flag.ContinueOnError)
		run := setupPrune(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if err := run(nil); err != nil {
			t.Fatalf("prune %v: %v", args, err)
		}
	}
}

// Prune works on a target px never opened: no bodies/ means no body files.
func TestPruneFreshTarget(t *testing.T) {
	prune := pruneTarget(t)
	prune("--before", "7d", "--dry-run")
	prune("--before", "7d")
}

// Ids and seq go on past the highest ever handed out after px prune removes
// the newest rows, so --after-id, the UI's live list and exports/ID.body
// never name two requests.
func TestIDsAfterPrune(t *testing.T) {
	prune := pruneTarget(t)
	dir := targetDir("t")
	db, w := testStore(t, dir)
	for i := 1; i <= 5; i++ {
		id := w.begin(&row{host: "h", method: "GET", path: fmt.Sprintf("/%d", i)}, "")
		w.finish(row{id: id, state: "done"}, "", nil)
	}
	w.close()
	db.Close()
	prune("--path", "^/[45]$", "--dry-run")
	prune("--path", "^/[45]$")
	db, w = testStore(t, dir)
	id := w.begin(&row{host: "h", method: "GET", path: "/new"}, "")
	w.finish(row{id: id, state: "done"}, "", nil)
	w.close()
	var seq int64
	db.QueryRow("SELECT seq FROM requests WHERE id=?", id).Scan(&seq)
	db.Close()
	if id != 6 || seq != 6 {
		t.Errorf("after pruning ids 4 and 5: id %d seq %d, want 6 and 6", id, seq)
	}
	// A second prune of the newest keeps the higher mark.
	prune("--path", "^/new$")
	db, w = testStore(t, dir)
	if id := w.begin(&row{host: "h"}, ""); id != 7 {
		t.Errorf("after pruning id 6: id %d, want 7", id)
	}
	w.close()
	db.Close()
}

// waitGoroutines waits for the goroutine count to fall to at most n.
func waitGoroutines(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < 100 && runtime.NumGoroutine() > n; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > n {
		t.Errorf("%d goroutines, want at most %d", got, n)
	}
}

// close ends the writer's loop, so a writer per failed open doesn't stay.
func TestWriterCloseEndsLoop(t *testing.T) {
	dir := t.TempDir()
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := runtime.NumGoroutine()
	for range 50 {
		w, err := newWriter(db)
		if err != nil {
			t.Fatal(err)
		}
		w.close()
		w.close() // a second close returns
	}
	waitGoroutines(t, base+2)
}

// A target whose mirror can't be created fails to open without leaking its
// writer, and px tries it again only after openRetry.
func TestBrokenTargetRetry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PX_HOME", home)
	if err := setupTarget(flag.NewFlagSet("target", flag.ContinueOnError))([]string{"add", "bad"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "file")
	os.WriteFile(file, nil, 0600)
	os.WriteFile(filepath.Join(targetDir("bad"), "target.json"), []byte(`{"mirror": "`+file+`/static"}`), 0600)
	rg := newRegistry(false)
	defer rg.closeAll()
	base := runtime.NumGoroutine()
	if _, err := rg.get("bad"); err == nil {
		t.Fatal("a mirror under a file opened")
	}
	o := rg.open["bad"]
	for range 20 {
		if _, err := rg.get("bad"); err == nil {
			t.Fatal("opened")
		}
	}
	if rg.open["bad"] != o {
		t.Error("the target was opened again before openRetry")
	}
	for range 20 {
		rg.open["bad"].retry = time.Time{} // due now
		if _, err := rg.get("bad"); err == nil {
			t.Fatal("opened")
		}
	}
	if rg.open["bad"] == o {
		t.Error("the target wasn't opened again after openRetry")
	}
	waitGoroutines(t, base+2)
	// A name with no folder isn't remembered, so px target add takes effect at once.
	if _, err := rg.get("nope"); err == nil || rg.open["nope"] != nil {
		t.Errorf("no target: %v %v", err, rg.open["nope"])
	}
}

// hostStat returns the host index's statistics, "" without any, and fails if
// px analyzed another index or table: headers is most of a big store.
func hostStat(t *testing.T, db *sql.DB) string {
	t.Helper()
	var stat string
	var others int
	db.QueryRow("SELECT stat FROM sqlite_stat1 WHERE idx='requests_host'").Scan(&stat)
	db.QueryRow("SELECT COUNT(*) FROM sqlite_stat1 WHERE idx IS NOT 'requests_host'").Scan(&others)
	if others != 0 {
		t.Errorf("px analyzed %d other indexes or tables", others)
	}
	return stat
}

// Opening a store keeps its statistics unless it has grown more than tenfold
// since: ANALYZE on every open and every 30 s read a 9.6 GB store whole and
// held up commits meanwhile.
func TestOpenKeepsStatistics(t *testing.T) {
	dir := t.TempDir()
	db, w := testStore(t, dir)
	defer db.Close()
	for i := range 50 {
		w.begin(&row{host: fmt.Sprintf("h%d", i%2)}, "Host: h\n")
	}
	w.close()
	for _, c := range []struct{ have, want string }{
		{"", "50 25"},
		{"4 1", "50 25"},
		{"5 1", "5 1"},
		{"2000000 9", "2000000 9"}, // px prune left a fraction of the rows
	} {
		db.Exec("DELETE FROM sqlite_stat1")
		if c.have != "" {
			if _, err := db.Exec("INSERT INTO sqlite_stat1 VALUES('requests','requests_host',?)", c.have); err != nil {
				t.Fatal(err)
			}
		}
		w, err := newWriter(db)
		if err != nil {
			t.Fatal(err)
		}
		w.close()
		if got := hostStat(t, db); got != c.want {
			t.Errorf("statistics %q became %q on open, want %q", c.have, got, c.want)
		}
	}
}

// A store that starts empty gets statistics as it grows, up to a size where
// taking them again would hold up commits for nothing.
func TestAnalyzeFollowsGrowth(t *testing.T) {
	db, w := testStore(t, t.TempDir())
	defer db.Close()
	defer w.close()
	// tick adds n rows and does what the loop does every 30 s, on its goroutine.
	tick := func(n int, before func()) string {
		for range n {
			w.begin(&row{host: "h"}, "")
		}
		done := make(chan struct{})
		w.add(func(*sql.Tx) error { return nil }, func() { before(); w.analyze(); close(done) })
		<-done
		return hostStat(t, db)
	}
	for _, c := range []struct {
		add  int
		want string
	}{{0, ""}, {5, "5 5"}, {45, "5 5"}, {1, "51 51"}} {
		if got := tick(c.add, func() {}); got != c.want {
			t.Errorf("%d rows more: statistics %q, want %q", c.add, got, c.want)
		}
	}
	if got := tick(1, func() { w.rows, w.analyzed = 5_000_000, 100_000 }); got != "51 51" {
		t.Errorf("a big store was analyzed again: %q", got)
	}
}

// These filters match few rows, and each read all 2.9M of a big store to list
// them: 20 s with a cold cache.
func TestRareFiltersUseIndexes(t *testing.T) {
	db, w := testStore(t, t.TempDir())
	defer db.Close()
	w.close()
	for _, f := range []filters{{pending: true}, {sse: true}, {ws: true}} {
		wh, err := f.build()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query("EXPLAIN QUERY PLAN SELECT " + rowCols + " FROM requests WHERE " + wh.sql() + " ORDER BY id DESC LIMIT 20")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var step string
			rows.Scan(&id, &parent, &unused, &step)
			if !strings.HasPrefix(step, "SEARCH requests USING INDEX") {
				t.Errorf("%s: %s", wh.sql(), step)
			}
		}
		rows.Close()
	}
}

// --since ends the scan at the period's oldest id, and still finds rows with
// older ids, stored before the clock was set back.
func TestSinceClockSetBack(t *testing.T) {
	dir := t.TempDir()
	db, w := testStore(t, dir)
	now := time.Now().UnixMilli()
	add := func(n int, start int64) {
		for range n {
			w.begin(&row{host: "h", start: start}, "")
			start++
		}
	}
	add(600, now+3_600_000) // the clock was an hour ahead
	add(1500, now-7_200_000)
	add(1500, now-60_000)
	w.close()
	db.Close()
	for _, c := range []struct {
		since string
		want  int
	}{{"1h", 2100}, {"3h", 3600}, {"0s", 600}} {
		if n := count(t, dir, &filters{since: c.since}); n != c.want {
			t.Errorf("--since %s: %d rows, want %d", c.since, n, c.want)
		}
	}
	rdb, err := openRead(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	f := &filters{since: "1h"}
	wh, _ := f.build()
	var ids []int64
	wh.ahead = true
	if err := scan(context.Background(), rdb, dir, f, wh, false, 2200, 0, func(r *row) bool { ids = append(ids, r.id); return true }); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 699 || ids[0] != 2199 || ids[98] != 2101 || ids[99] != 600 || ids[698] != 1 {
		t.Errorf("--since 1h --before-id 2200: %d rows, from %v", len(ids), ids[:min(3, len(ids))])
	}
}

// The pass that ends --since took 1.6 s for a host with 1,500 rows, which its
// index finds at once.
func TestFloorPays(t *testing.T) {
	const top = 2_900_000
	for _, c := range []struct {
		f      filters
		period int64
		want   bool
	}{
		{filters{}, 20_000, true},
		{filters{}, 1_000_000, true},
		{filters{}, 2_500_000, false}, // it saves fewer rows than it reads
		{filters{host: "a"}, 20_000, true},
		{filters{host: "a"}, 1_000_000, false},
		{filters{ws: true}, 1_000_000, false},
	} {
		if got := c.f.floorPays(top-c.period, top); got != c.want {
			t.Errorf("host %q, ws %v, %d rows in the period: %v", c.f.host, c.f.ws, c.period, got)
		}
	}
}

// eachRange gives every id from lo+1 to hi exactly once, newest first or oldest
// first, and a cancelled context ends it.
func TestEachRange(t *testing.T) {
	for _, c := range [][2]int64{{0, 0}, {5, 5}, {9, 3}, {0, 1}, {0, 20_000}, {7, 45_123}} {
		for _, asc := range []bool{false, true} {
			var mu sync.Mutex
			got := map[int64]int64{}
			eachRange(t.Context(), c[0], c[1], asc, func(from, to int64) {
				mu.Lock()
				got[from] = to
				mu.Unlock()
			})
			at := c[0]
			for range got {
				if got[at] <= at {
					break
				}
				at = got[at]
			}
			if at != max(c[0], c[1]) || (c[1] <= c[0]) != (len(got) == 0) {
				t.Errorf("%v, asc %v: %v", c, asc, got)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	eachRange(ctx, 0, 100_000, false, func(from, to int64) { t.Error("ran after the end") })
}

// --req and --resp search several bodies at once, and still list the matches in
// order, up to the limit. A search whose reader has gone ends.
func TestBodySearchOrder(t *testing.T) {
	dir := t.TempDir()
	db, w := testStore(t, dir)
	part := filepath.Join(dir, "part")
	for i := range 700 {
		body := fmt.Sprintf("body %d", i)
		if i%3 == 0 {
			body += " needle"
		}
		if i == 0 { // larger than what is searched in memory, the match across its end
			body = strings.Repeat("x", 4<<20-3) + "needle"
		}
		if err := os.WriteFile(part, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		hash, n, _ := hashFile(part)
		if err := storeBody(dir, part, hash); err != nil {
			t.Fatal(err)
		}
		id := w.begin(&row{host: "h", start: 1}, "")
		w.finish(row{id: id, state: "done", respHash: hash, respLen: n}, "", nil)
	}
	w.close()
	db.Close()
	rdb, err := openRead(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	f := &filters{resp: "needle"}
	for _, limit := range []int{5, 1000} {
		wh, err := f.build()
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		if err := scan(t.Context(), rdb, dir, f, wh, false, 0, limit, func(r *row) bool { ids = append(ids, r.id); return len(ids) < limit }); err != nil {
			t.Fatal(err)
		}
		if len(ids) != min(limit, 234) {
			t.Errorf("limit %d: %d rows", limit, len(ids))
		}
		for i, id := range ids {
			if id != int64(700-3*i) {
				t.Fatalf("limit %d: row %d is %d, want %d", limit, i, id, 700-3*i)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	wh, _ := f.build()
	n := 0
	err = scan(ctx, rdb, dir, f, wh, false, 0, 0, func(*row) bool { n++; cancel(); return true })
	if !errors.Is(err, context.Canceled) || n > 8*readers {
		t.Errorf("a cancelled search ended with %v after %d rows", err, n)
	}
}

// px hosts counts from the host index alone: reading each row for its time took
// over 16 s on a big store. The time is that of the host's newest request.
func TestHostsTimes(t *testing.T) {
	pruneTarget(t)
	dir := targetDir("t")
	db, w := testStore(t, dir)
	noon := time.Date(2026, 5, 4, 12, 0, 0, 0, time.Local)
	for i, h := range []string{"a.test", "b.test", "a.test", "b.test", "b.test"} {
		id := w.begin(&row{host: h, method: "GET", start: noon.Add(time.Duration(i) * time.Hour).UnixMilli()}, "")
		w.respond(id, 200+i%2, "", 0, "", "", "http")
	}
	w.close()
	db.Close()
	for _, c := range []struct {
		args []string
		want []string
	}{
		{nil, []string{"3  ", "16:00  b.test", "2  ", "14:00  a.test"}},
		{[]string{"--status", "200"}, []string{"2  ", "14:00  a.test", "1  ", "16:00  b.test"}},
		{[]string{"--host", `a\.test`}, []string{"2  ", "14:00  a.test"}},
		{[]string{"--since", noon.Add(90 * time.Minute).Format(time.RFC3339)}, []string{"2  ", "16:00  b.test", "1  ", "14:00  a.test"}},
	} {
		out, _ := fixCapture(func() {
			fs := flag.NewFlagSet("hosts", flag.ContinueOnError)
			run := setupHosts(fs)
			if err := fs.Parse(c.args); err != nil {
				t.Fatal(err)
			}
			if err := run(nil); err != nil {
				t.Fatal(err)
			}
		})
		at := 0
		for _, s := range c.want {
			i := strings.Index(out[at:], s)
			if i < 0 {
				t.Errorf("px hosts %v lacks %q in order:\n%s", c.args, s, out)
				break
			}
			at += i + len(s)
		}
		if n := strings.Count(out, "\n"); n != len(c.want)/2 {
			t.Errorf("px hosts %v: %d lines", c.args, n)
		}
	}
}

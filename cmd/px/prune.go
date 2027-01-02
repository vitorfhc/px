package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const pruneHelp = `px prune (--before T | filters) [--dry-run]

Deletes old or matching traffic from a target while px is stopped: the
requests, their headers, SSE timings and WebSocket frames, then every body
file no request uses anymore. Prints the counts and the bytes freed. The
mirror keeps its files and history; the database reuses its freed pages.

Flags:
  -t NAME       target; px must be stopped (px stop)
  --before T    requests that started before T: 12h, 7d, or RFC 3339
  --dry-run     print what would go, delete nothing

` + filterHelp + `
Examples:
  px stop && px prune -t acme --before 7d && px start
  px prune -t acme --host '.*\.cdn\.acme\.com' --dry-run
  px prune -t acme --status '404' --before 1d
`

func setupPrune(fset *flag.FlagSet) func([]string) error {
	f := &filters{}
	addFilters(fset, f)
	before := fset.String("before", "", "")
	dry := fset.Bool("dry-run", false, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px prune takes no arguments: px prune --help")
		}
		if *before == "" && !f.any() {
			return usage("px prune needs --before or a filter: px prune --before 7d")
		}
		// An empty value counts as not given, which here deletes more than asked.
		empty := ""
		fset.Visit(func(fl *flag.Flag) {
			if fl.Value.String() == "" {
				empty = fl.Name
			}
		})
		if empty != "" {
			return usage("--%s is empty, perhaps an unset shell variable: give it a value or leave it out", empty)
		}
		w, err := f.build()
		if err != nil {
			return err
		}
		if *before != "" {
			t, err := parseTime(*before)
			if err != nil {
				return err
			}
			w.conds = append(w.conds, "start_ms < ?")
			w.args = append(w.args, t.UnixMilli())
		}
		tg, err := resolve()
		if err != nil {
			return err
		}
		// The daemon's lock: holding it keeps px serve from starting meanwhile.
		lf, err := os.OpenFile(lockPath(), os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		defer lf.Close()
		if lockEx(lf) != nil {
			return usage("px is running: px stop, prune, then px start (px stop stops every target)")
		}
		// The file names the last daemon's pid, which px stop would signal.
		if err := lf.Truncate(0); err != nil {
			return err
		}
		db, err := openWrite(tg.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		var ids []int64
		if err := scan(context.Background(), db, tg.dir, f, w, true, 0, 0, func(r *row) bool { ids = append(ids, r.id); return true }); err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec("CREATE TEMP TABLE del(id INTEGER PRIMARY KEY)"); err != nil {
			return err
		}
		ins, err := tx.Prepare("INSERT INTO del VALUES(?)")
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := ins.Exec(id); err != nil {
				return err
			}
		}
		ins.Close()
		// The highest id and seq stay in meta, so px never hands them out again:
		// --after-id, the UI's live list and exports/ID.body rely on that.
		for _, c := range []string{"id", "seq"} {
			if _, err := tx.Exec("INSERT INTO meta(k,v) SELECT 'max_" + c + "', COALESCE(MAX(" + c + "),0) FROM requests WHERE true" +
				" ON CONFLICT(k) DO UPDATE SET v=max(v, excluded.v)"); err != nil {
				return err
			}
		}
		var n [4]int64
		for i, q := range []string{
			"DELETE FROM requests WHERE id IN (SELECT id FROM del)",
			"DELETE FROM headers WHERE k IN (SELECT id*2 FROM del UNION ALL SELECT id*2+1 FROM del)",
			"DELETE FROM ws_frames WHERE id IN (SELECT id FROM del)",
			"DELETE FROM sse_times WHERE id IN (SELECT id FROM del)",
		} {
			res, err := tx.Exec(q)
			if err != nil {
				return err
			}
			n[i], _ = res.RowsAffected()
		}

		// Walk the body files in hash order beside the hashes still in use,
		// sorted too, so a store of any size needs no set in memory.
		rows, err := tx.Query(`SELECT h FROM (SELECT req_hash h FROM requests UNION SELECT resp_hash FROM requests
			UNION SELECT hash FROM ws_frames) WHERE h <> '' ORDER BY h`)
		if err != nil {
			return err
		}
		unused, freed, err := unusedBodies(filepath.Join(tg.dir, "bodies"), rows)
		rows.Close()
		if err != nil {
			return err
		}
		// Bodies px stop left in tmp/, which the next start would store again.
		parts, _ := os.ReadDir(filepath.Join(tg.dir, "tmp"))
		for _, e := range parts {
			n, _, _ := strings.Cut(e.Name(), ".")
			id, err := strconv.ParseInt(n, 10, 64)
			if err != nil {
				continue
			}
			if _, ok := slices.BinarySearch(ids, id); ok {
				if info, err := e.Info(); err == nil {
					freed += info.Size()
				}
				unused = append(unused, filepath.Join(tg.dir, "tmp", e.Name()))
			}
		}
		verb, freedVerb := "deleted", "freed"
		if *dry {
			verb, freedVerb = "would delete", "would free"
		} else {
			if err := tx.Commit(); err != nil {
				return err
			}
			for _, p := range unused {
				removeQuiet(p)
			}
			db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		}
		stdout.printf("%s %s requests, %s header sets, %s WebSocket frames, %s SSE timings\n",
			verb, comma(int(n[0])), comma(int(n[1])), comma(int(n[2])), comma(int(n[3])))
		stdout.printf("%s %s in %s body files\n", freedVerb, size(freed), comma(len(unused)))
		return nil
	}
}

// unusedBodies walks the body files beside rows, the hashes in use in order,
// and returns the files no row names and their size. A read error ends rows as
// its last row does, so it fails here: the files after it may be in use.
func unusedBodies(bodies string, rows *sql.Rows) ([]string, int64, error) {
	var rerr error
	next := func() string {
		var h string
		if rerr == nil && rows.Next() {
			if rerr = rows.Scan(&h); rerr == nil {
				return h
			}
		}
		return "\xff"
	}
	used := next()
	var unused []string
	var freed int64
	err := filepath.WalkDir(bodies, func(p string, d fs.DirEntry, err error) error {
		if p == bodies && errors.Is(err, fs.ErrNotExist) { // px never opened the target: no body files
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		hash, ok := strings.CutSuffix(d.Name(), ".zst")
		for ok && used < hash {
			used = next()
		}
		if ok && used == hash {
			return nil
		}
		if info, err := d.Info(); err == nil {
			freed += info.Size()
		}
		unused = append(unused, p)
		return nil
	})
	return unused, freed, errors.Join(err, rerr, rows.Err())
}

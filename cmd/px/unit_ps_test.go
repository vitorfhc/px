package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// px ps answers at once on a store of any size: it walks no files unless
// --size asks, and works out the request count from the highest id and meta,
// which stays right whichever px writes to the store.
func TestPsReadsNoStore(t *testing.T) {
	prune := pruneTarget(t)
	dir := targetDir("t")
	ps := func(args ...string) (string, string) {
		t.Helper()
		return fixCapture(func() {
			fs := flag.NewFlagSet("ps", flag.ContinueOnError)
			run := setupPs(fs)
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			if err := run(nil); err != nil {
				t.Fatal(err)
			}
		})
	}
	want := func(line string, args ...string) {
		t.Helper()
		if out, _ := ps(args...); !strings.Contains(out, "\n"+line+"  ") {
			t.Errorf("px ps %v lacks %q:\n%s", args, line, out)
		}
	}
	write := func(hosts ...string) {
		t.Helper()
		db, err := openWrite(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		w, err := newWriter(db)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hosts {
			w.finish(row{id: w.begin(&row{start: 1, host: h}, ""), state: "done"}, "", nil)
		}
		w.close()
	}
	meta := func(q string) {
		t.Helper()
		db, err := openWrite(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	write("a.test", "a.test", "b.test")
	os.MkdirAll(filepath.Join(dir, "bodies", "ab"), 0700)
	if err := os.WriteFile(filepath.Join(dir, "bodies", "ab", "ab.zst"), make([]byte, 5_000_000), 0600); err != nil {
		t.Fatal(err)
	}
	want("t  3  -  0  0")
	if _, errs := ps(); !strings.Contains(errs, "px ps --size") {
		t.Errorf("px ps doesn't say how to get the store sizes: %q", errs)
	}
	want("t  3  "+size(dirSize(dir))+"  0  0", "--size")

	write("b.test")
	want("t  4  -  0  0")
	prune("--host", `b\.test`)
	want("t  2  -  0  0")

	// An older px appends rows, and its px prune deletes some, without a word in meta.
	meta("INSERT INTO requests(id) VALUES(5),(6),(7)")
	want("t  5  -  0  0")
	meta("DELETE FROM requests WHERE id IN (1,6)")
	want("t  3  -  0  0")
	prune("--path", "^$")
	want("t  0  -  0  0")
	write("c.test")
	want("t  1  -  0  0")

	// A store no px since this one has opened has no 'gone' yet: px ps counts,
	// and the next px start saves it.
	meta("DELETE FROM meta WHERE k='gone'")
	want("t  1  -  0  0")
	write()
	// A wrong one shows that px ps reads it, not the index, and that opening the
	// store, which every px start waits for, doesn't count the rows again.
	meta("UPDATE meta SET v=v-1000 WHERE k='gone'")
	want("t  1001  -  0  0")
	write()
	want("t  1001  -  0  0")
}

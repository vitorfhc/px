//go:build load

package main

import (
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	mrand "math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// bench collects the numbers BENCH.md reports.
var bench struct {
	mu    sync.Mutex
	lines []string
}

func report(format string, a ...any) {
	bench.mu.Lock()
	defer bench.mu.Unlock()
	bench.lines = append(bench.lines, fmt.Sprintf(format, a...))
}

func TestLoad(t *testing.T) {
	// macOS scans a freshly built binary on its first exec (about 1 s);
	// that is not px's cost, so it happens here.
	exec.Command(pxBin, "--help").Run()
	t.Run("rate", loadRate)
	t.Run("big", loadBig)
	t.Run("store1M", loadStore)
	b := "# BENCH\n\nWritten by `go test -tags load ./...` on " + time.Now().Format("2006-01-02") + ".\n\n" + strings.Join(bench.lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join("..", "..", "BENCH.md"), []byte(b), 0644); err != nil {
		t.Fatal(err)
	}
	fmt.Print(b)
}

func pct(d []time.Duration, p float64) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[int(float64(len(d)-1)*p)]
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2f ms", float64(d)/float64(time.Millisecond)) }

func verdict(ok bool) string {
	if ok {
		return "met"
	}
	return "**missed**"
}

// loadRate: 500 requests/s for 60 s of mixed sizes, while 20 px ls
// processes query the same store.
func loadRate(t *testing.T) {
	const rate, secs = 500, 60
	p := startPx(t)
	sizes := []struct {
		n, weight int
	}{{2000, 60}, {20000, 25}, {100000, 10}, {300000, 5}}
	var classes []int
	for i, s := range sizes {
		for j := 0; j < s.weight; j++ {
			classes = append(classes, i)
		}
	}
	bodies := make([][][]byte, len(sizes))
	for i, s := range sizes {
		for v := 0; v < 100; v++ {
			b := make([]byte, s.n/2)
			rand.Read(b)
			bodies[i] = append(bodies[i], []byte(hex.EncodeToString(b)))
		}
	}
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := strconv.Atoi(r.URL.Query().Get("c"))
		v, _ := strconv.Atoi(r.URL.Query().Get("v"))
		w.Header().Set("Content-Type", "application/json")
		w.Write(bodies[c][v])
	}), true)
	proxied := p.client("load", true)
	direct := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DisableCompression: true, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 100}}

	stop := make(chan struct{})
	var lsRuns, lsLocked, lsFail atomic.Int64
	var lsMax atomic.Int64
	filters := [][]string{
		{"--host", "127\\.0\\.0\\.1"}, {"--path", "/item"}, {"--not-path", "metrics"}, {"--method", "GET"},
		{"--since", "1m"}, {"--status", "2.."}, {"--label", "load"}, {"--ct", "json"}, {"--resp", "ffff", "--limit", "3"}, {"--ids"},
	}
	var lsWG sync.WaitGroup
	for i := 0; i < 20; i++ {
		lsWG.Add(1)
		go func(i int) {
			defer lsWG.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				_, errs, code := p.px(append([]string{"ls"}, filters[(i+n)%len(filters)]...)...)
				d := time.Since(start).Milliseconds()
				for {
					m := lsMax.Load()
					if d <= m || lsMax.CompareAndSwap(m, d) {
						break
					}
				}
				lsRuns.Add(1)
				if strings.Contains(errs, "locked") || strings.Contains(errs, "busy") {
					lsLocked.Add(1)
				}
				if code != 0 {
					lsFail.Add(1)
					t.Logf("ls failed: %s", errs)
				}
			}
		}(i)
	}

	total := rate * secs
	lat := map[string][]time.Duration{"px": make([]time.Duration, total), "direct": make([]time.Duration, total)}
	var errCount atomic.Int64
	var wg sync.WaitGroup
	begin := time.Now()
	for i := 0; i < total; i++ {
		time.Sleep(time.Until(begin.Add(time.Duration(i) * time.Second / rate)))
		c := classes[mrand.Intn(len(classes))]
		url := fmt.Sprintf("%s/item/%d?c=%d&v=%d", s.URL, i, c, mrand.Intn(100))
		for name, cl := range map[string]*http.Client{"px": proxied, "direct": direct} {
			wg.Add(1)
			go func(name string, cl *http.Client, i int) {
				defer wg.Done()
				start := time.Now()
				resp, err := cl.Get(url)
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				if err != nil {
					errCount.Add(1)
					return
				}
				lat[name][i] = time.Since(start)
			}(name, cl, i)
		}
	}
	wg.Wait()
	elapsed := time.Since(begin)
	close(stop)
	lsWG.Wait()
	time.Sleep(500 * time.Millisecond)

	db, err := openRead(filepath.Join(p.home, "instances", p.name))
	if err != nil {
		t.Fatal(err)
	}
	var stored int
	db.QueryRow("SELECT COUNT(*) FROM requests WHERE label='load' AND state='done'").Scan(&stored)
	db.Close()
	pxP50, dP50 := pct(lat["px"], 0.5), pct(lat["direct"], 0.5)
	pxP99, dP99 := pct(lat["px"], 0.99), pct(lat["direct"], 0.99)
	over := pxP50 - dP50
	report("## 500 requests/s for 60 s, with 20 `px ls` processes\n")
	report("Mixed response sizes (2 KB 60%%, 20 KB 25%%, 100 KB 10%%, 300 KB 5%%) over h2 with keep-alive; the same client and server direct and through px, interleaved.\n")
	report("| Measure | Result | Budget |\n|---|---|---|")
	report("| Requests sent through px | %d in %s (%.0f/s) | 500/s |", total, elapsed.Round(time.Second), float64(total)/elapsed.Seconds())
	report("| Rows stored (state done) | %d | equal to sent: %s |", stored, verdict(stored == total && errCount.Load() == 0))
	report("| Client errors | %d | 0 |", errCount.Load())
	report("| `px ls` runs / \"database is locked\" / failures | %d / %d / %d (slowest %d ms) | no locked error: %s |", lsRuns.Load(), lsLocked.Load(), lsFail.Load(), lsMax.Load(), verdict(lsLocked.Load() == 0 && lsFail.Load() == 0))
	report("| p50 direct / through px | %s / %s | |", ms(dP50), ms(pxP50))
	report("| p50 overhead | %s | under 5 ms: %s |", ms(over), verdict(over < 5*time.Millisecond))
	report("| p99 direct / through px | %s / %s | |\n", ms(dP99), ms(pxP99))
	if stored != total || errCount.Load() != 0 || lsLocked.Load() != 0 || lsFail.Load() != 0 {
		t.Errorf("stored %d of %d, %d errors, %d locked, %d ls failures", stored, total, errCount.Load(), lsLocked.Load(), lsFail.Load())
	}
}

// loadBig: a 500 MB response streams through under 150 MB RSS, and a second
// download adds no body file.
func loadBig(t *testing.T) {
	p := startPx(t)
	block := make([]byte, 1<<20)
	rand.Read(block)
	const n = 500
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(n<<20))
		for i := 0; i < n; i++ {
			if _, err := w.Write(block); err != nil {
				return
			}
		}
	}), true)
	pid := strconv.Itoa(p.cmd.Process.Pid)
	var maxRSS atomic.Int64
	sampling := make(chan struct{})
	go func() {
		for {
			select {
			case <-sampling:
				return
			case <-time.After(50 * time.Millisecond):
			}
			out, err := exec.Command("ps", "-o", "rss=", "-p", pid).Output()
			if err == nil {
				kb, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
				if kb > maxRSS.Load() {
					maxRSS.Store(kb)
				}
			}
		}
	}()
	bodyFiles := func() int {
		m, _ := filepath.Glob(filepath.Join(p.home, "instances", p.name, "bodies", "*", "*.zst"))
		return len(m)
	}
	var times []time.Duration
	var files []int
	for i := 0; i < 2; i++ {
		start := time.Now()
		resp, err := p.client("big", true).Get(s.URL + "/big.bin")
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil || got != n<<20 {
			t.Fatalf("download %d: %d bytes, %v", i, got, err)
		}
		times = append(times, time.Since(start))
		p.lastID()
		files = append(files, bodyFiles())
	}
	close(sampling)
	rssMB := maxRSS.Load() / 1024
	report("## A 500 MB response\n")
	report("| Measure | Result | Budget |\n|---|---|---|")
	report("| Download through px (1st, 2nd) | %s, %s | |", times[0].Round(time.Millisecond), times[1].Round(time.Millisecond))
	report("| px peak RSS | %d MB | under 150 MB: %s |", rssMB, verdict(rssMB < 150))
	report("| Body files after 1st / 2nd download | %d / %d | no new file: %s |\n", files[0], files[1], verdict(files[0] == files[1] && files[0] == 1))
	if files[0] != files[1] {
		t.Errorf("the second download added a body file: %v", files)
	}
}

// loadStore: 1M requests with 3 KB of headers each over ~300 hosts.
func loadStore(t *testing.T) {
	const rows, hosts = 1000000, 300
	home := newHome(t)
	dir := filepath.Join(home, "instances", "big")
	os.MkdirAll(dir, 0700)
	os.WriteFile(filepath.Join(dir, "instance.json"), []byte(`{"port": 1}`), 0600)
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	now := time.Now().UnixMilli()
	span := int64(312 * time.Hour / time.Millisecond)
	pad := strings.Repeat("x", 1400)
	methods := []string{"GET", "GET", "GET", "POST", "PUT", "OPTIONS"}
	var tx *sql.Tx
	var insR, insH *sql.Stmt
	for i := 1; i <= rows; i++ {
		if (i-1)%20000 == 0 {
			if tx != nil {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			tx, _ = db.Begin()
			insR, _ = tx.Prepare(`INSERT INTO requests(id,seq,start_ms,end_ms,label,proto,scheme,host,port,method,path,query,status,resp_hash,resp_len,ctype,kind,state,ttfb_ms,dur_ms) VALUES(?,?,?,?,?,'h2','https',?,443,?,?,?,?,?,?,?,'http','done',20,80)`)
			insH, _ = tx.Prepare(`INSERT INTO headers(k,raw) VALUES(?,?)`)
		}
		h := fmt.Sprintf("app%03d.target%d.com", i%hosts, i%7)
		st := now - span + span*int64(i)/rows
		path := fmt.Sprintf("/api/v%d/items/%d/detail", i%3, i%5000)
		insR.Exec(i, i, st, st+80, []string{"chrome", "agentA", "curl"}[i%3], h, methods[i%len(methods)], path, fmt.Sprintf("page=%d&sort=asc", i%50),
			[]int{200, 200, 200, 304, 404, 500}[i%6], fmt.Sprintf("%064x", i%29000), 28000, "application/json", "")
		insH.Exec(int64(i)*2, fmt.Sprintf("Host: %s\nAccept: application/json\nCookie: session=%d; %s\nUser-Agent: Mozilla/5.0 (Macintosh) Chrome/141.0\n", h, i, pad))
		insH.Exec(int64(i)*2+1, fmt.Sprintf("Content-Type: application/json\nSet-Cookie: t=%d; %s\nServer: nginx\n", i, pad))
	}
	tx.Commit()
	analyze(db)
	db.Close()
	gen := time.Since(start)
	var dbSize int64
	if fi, err := os.Stat(filepath.Join(dir, "px.db")); err == nil {
		dbSize = fi.Size()
	}
	p := &pxi{t: t, home: home, name: "big"}
	// The first run of each command meets a cold page cache: the requests
	// table's pages lie between header pages across the whole file.
	timeIt := func(args ...string) (time.Duration, time.Duration, string) {
		var ds []time.Duration
		var out string
		for i := 0; i < 6; i++ {
			s := time.Now()
			o, errs, code := p.px(append([]string{"-i", "big", "ls"}, args...)...)
			ds = append(ds, time.Since(s))
			if code != 0 {
				t.Fatalf("px ls %v: %s", args, errs)
			}
			out = o
		}
		return ds[0], pct(ds[1:], 0.5), out
	}
	report("## A store of 1M requests\n")
	report("%d requests, 3 KB of headers each, %d hosts, over 312 h; px.db is %.1f GB (generated in %s). Each command ran 6 times as a fresh process, times including process start: the first run after the store was written, then the median of 5 warm runs.\n",
		rows, hosts, float64(dbSize)/1e9, gen.Round(time.Second))
	report("| Command | First (cold) | Warm median | Budget |\n|---|---|---|---|")
	for _, c := range []struct {
		args   []string
		budget time.Duration
		rows   int
	}{
		{[]string{"--host", "app017\\.target3\\.com", "--limit", "20"}, 200 * time.Millisecond, 20},
		{[]string{"--host", "app0[0-4].\\.target.*", "--limit", "20"}, 200 * time.Millisecond, 20},
		{[]string{"--since", "1h", "--limit", "20"}, 200 * time.Millisecond, 20},
		{[]string{"--path", "nomatch", "--limit", "20"}, time.Second, 0},
	} {
		cold, warm, out := timeIt(c.args...)
		if strings.Count(out, "\n") != c.rows {
			t.Errorf("px ls %v printed %d rows", c.args, strings.Count(out, "\n"))
		}
		v := "met"
		switch {
		case warm >= c.budget:
			v = "**missed**"
		case cold >= c.budget:
			v = "met warm; **missed** cold"
		}
		report("| `px ls %s` | %s | %s | under %s: %s |", strings.Join(c.args, " "), ms(cold), ms(warm), c.budget, v)
	}
	report("")
}

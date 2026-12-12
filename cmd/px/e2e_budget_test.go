//go:build e2e

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// The output budget: every command with default flags, against a store of
// worst cases, prints at most 10,000 characters to stdout, and every cut says
// how to get the rest. px body and px curl are exempt.
func TestWorstCaseOutput(t *testing.T) {
	line := strings.Repeat("the quick brown fox jumps over the lazy dog ", 2000) + "\n"
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big": // 50 MB of text
			w.Header().Set("Content-Type", "text/plain")
			for n := 0; n < 50<<20; n += len(line) {
				io.WriteString(w, line)
			}
		case "/headers": // 300 headers of 8 KB
			for i := 0; i < 300; i++ {
				w.Header().Set(fmt.Sprintf("X-H-%03d", i), strings.Repeat(string(rune('a'+i%26)), 8192))
			}
			io.WriteString(w, "ok")
		case "/sse": // 1.45 MB, with 28 JSON paths
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {")
			for i := 0; i < 25; i++ {
				fmt.Fprintf(w, "\"meta%02d\":\"v\",", i)
			}
			io.WriteString(w, "\"x\":\"y\"}\n\n")
			for i := 0; i < 5000; i++ {
				fmt.Fprintf(w, "id: %d\ndata: {\"choices\":[{\"delta\":{\"content\":\"word%04d \"}}],\"pad\":\"%s\"}\n\n", i, i, strings.Repeat("p", 220))
			}
		case "/ws": // 100k frames
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			for i := 0; i < 100000; i++ {
				if c.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf("frame %06d %s", i, strings.Repeat("f", 40)))) != nil {
					return
				}
			}
			c.Close(websocket.StatusNormalClosure, "done")
		}
	}), false)

	p := startPx(t, "--no-mirror")
	c := p.client("agent", false)
	ids := map[string]string{}
	for _, path := range []string{"/big", "/headers", "/sse"} {
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		ids[path] = p.lastID()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "wss"+strings.TrimPrefix(srv.URL, "https")+"/ws", &websocket.DialOptions{HTTPClient: c})
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	frames := 0
	for ; ; frames++ {
		if _, _, err := ws.Read(ctx); err != nil {
			break
		}
	}
	if frames != 100000 {
		t.Fatalf("read %d frames", frames)
	}
	ids["/ws"] = p.lastID()
	p.stop()
	fillStore(t, filepath.Join(p.home, "targets", "t"))
	p.serve()

	run := func(args ...string) (string, string) {
		t.Helper()
		out, errs, code := p.px(append([]string{"-t", "t"}, args...)...)
		if code != 0 {
			t.Fatalf("px %v: exit %d: %s", args, code, errs)
		}
		return out, errs
	}
	cmds := [][]string{{"--help"}, {"ps"}, {"env", "--label", "t"}, {"ca"}, {"ls"}, {"ls", "--json"}, {"ls", "--ids"},
		{"ls", "--sse"}, {"ls", "--ws"}, {"hosts"}, {"static", "ls"}, {"static", "info", "app.budget.test/index.html"},
		{"static", "info", "app.budget.test/assets/main.js"}}
	for _, c := range commands {
		cmds = append(cmds, []string{c.name, "--help"})
	}
	for _, id := range ids {
		for _, v := range [][]string{{}, {"--req"}, {"--resp"}, {"--head"}, {"--body"}, {"--resp", "--head"}, {"--header", ".*"}} {
			cmds = append(cmds, append([]string{"show", id}, v...))
		}
	}
	sse, wsID := ids["/sse"], ids["/ws"]
	cmds = append(cmds, []string{"show", sse, "--sse"}, []string{"show", sse, "--sse-text"},
		[]string{"show", sse, "--sse-text", "--sse-path", "choices.delta.content"}, []string{"show", wsID, "--ws"})
	// These have more than fits, so they must cut, and say how to get the rest.
	mustCut := map[string]bool{}
	for _, k := range [][]string{{"ls"}, {"ls", "--json"}, {"ls", "--ids"}, {"hosts"}, {"static", "ls"},
		{"static", "info", "app.budget.test/index.html"}, {"static", "info", "app.budget.test/assets/main.js"},
		{"show", ids["/big"]}, {"show", ids["/big"], "--body"}, {"show", ids["/headers"]}, {"show", ids["/headers"], "--head"},
		{"show", ids["/headers"], "--header", ".*"}, {"show", sse}, {"show", sse, "--sse"}, {"show", sse, "--sse-text"},
		{"show", sse, "--sse-text", "--sse-path", "choices.delta.content"}, {"show", wsID, "--ws"}} {
		mustCut[strings.Join(k, " ")] = true
	}

	lists := map[string]bool{"ls": true, "ls --json": true, "ls --ids": true, "hosts": true, "static ls": true}
	marker := regexp.MustCompile(`…\+[\d,]+ chars: --max (\d+)`)
	more := regexp.MustCompile(`(?m)^\s*… [\d,]+ more: --limit (\d+)$`)
	hintRE := regexp.MustCompile(`--(max|limit) (\d+)`)
	check := func(args []string) {
		key := strings.Join(args, " ")
		out, errs := run(args...)
		if utf8.RuneCountInString(out) > budget {
			t.Errorf("px %s: %d chars on stdout", key, len(out))
		}
		if lists[key] && strings.Count(out, "\n") != 20 {
			t.Errorf("px %s: %d rows, want the default 20", key, strings.Count(out, "\n"))
		}
		rest := more.ReplaceAllString(marker.ReplaceAllString(out, ""), "")
		if strings.Contains(errs, "pick one: px show") { // SSE path previews; --sse-path gives the whole text
			rest = strings.ReplaceAll(rest, "…\"", "\"")
		}
		cutLines := false
		for _, l := range strings.Split(rest, "\n") {
			if strings.HasSuffix(l, "…") && len([]rune(l)) == 160 {
				cutLines = true
				l = strings.TrimSuffix(l, "…")
			}
			if strings.Contains(l, "…") {
				t.Errorf("px %s: a cut without a way to the rest: %.200q", key, l)
			}
		}
		if cutLines && !strings.Contains(errs, "cut at 160 chars") {
			t.Errorf("px %s: lines cut at 160 without a note: %s", key, errs)
		}
		writerCut := strings.Contains(errs, "output cut at")
		cut := cutLines || writerCut || marker.MatchString(out) || more.MatchString(out) || strings.Contains(errs, "More: ") || hintRE.MatchString(errs)
		if mustCut[key] && !cut {
			t.Errorf("px %s: nothing says how to get the rest\nstdout %.300q\nstderr %q", key, out, errs)
		}
		// The hints must get the rest: rerun with the largest of each.
		hints := map[string]int{}
		for _, m := range hintRE.FindAllStringSubmatch(out+errs, -1) {
			n, _ := strconv.Atoi(m[2])
			hints[m[1]] = max(hints[m[1]], n)
		}
		if len(hints) == 0 || strings.HasSuffix(key, "--help") {
			return
		}
		again := append([]string{}, args...)
		for f, n := range hints {
			again = append(again, "--"+f, strconv.Itoa(n))
		}
		out2, errs2 := run(again...)
		if marker.MatchString(out2) || more.MatchString(out2) || strings.Contains(errs2, "output cut at") || len(out2) < len(out) {
			t.Errorf("px %s: the hinted rerun (%v) still cuts: %s", key, again[len(args):], errs2)
		}
		t.Logf("px %-60.60s %6d chars; rerun %v: %d chars", key, len(out), again[len(args):], len(out2))
	}
	for _, args := range cmds {
		check(args)
	}
	p.stop() // prune works only while px is stopped
	check([]string{"prune", "--before", "1s", "--dry-run"})
}

// fillStore adds 10k hosts and 10k mirrored files to a target's store while px is stopped.
func fillStore(t *testing.T, dir string) {
	db, err := openWrite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id int64
	db.QueryRow("SELECT MAX(id) FROM requests").Scan(&id)
	tx, _ := db.Begin()
	now := time.Now().UnixMilli()
	add := func(host, path, ctype, reqHeaders string) {
		id++
		_, err := tx.Exec(`INSERT INTO requests(id,seq,start_ms,end_ms,label,proto,scheme,host,port,method,path,status,ctype,kind,state)
			VALUES(?,?,?,?,'agent','h2','https',?,443,'GET',?,200,?,'http','done')`, id, id, now, now, host, path, ctype)
		if err == nil {
			_, err = tx.Exec(`INSERT INTO headers(k,raw) VALUES(?,?)`, id*2, "Host: "+host+"\n"+reqHeaders)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	file := func(path, url string, versions int) {
		tx.Exec(`INSERT INTO static_files(path,url,req_id,hash) VALUES(?,?,?,?)`, path, url, id, fmt.Sprintf("%064x", id))
		for v := 0; v < versions; v++ {
			tx.Exec(`INSERT INTO static_versions(path,req_id,hash,commit_hash,t_ms) VALUES(?,?,?,?,?)`, path, id, fmt.Sprintf("%064x", id), fmt.Sprintf("%040x", v), now)
		}
	}
	for i := 0; i < 10000; i++ {
		add(fmt.Sprintf("h%05d-%s.budget.test", i, strings.Repeat("x", 40)), "/"+strings.Repeat("p", 200), "text/plain", "")
	}
	add("app.budget.test", "/", "text/html", "Sec-Fetch-Dest: document\n")
	file("app.budget.test/index.html", "https://app.budget.test/", 1)
	for i := 0; i < 10000; i++ { // each loaded by the page
		add("app.budget.test", fmt.Sprintf("/assets/chunk-%05d.js", i), "application/javascript", "Referer: https://app.budget.test/\nSec-Fetch-Dest: script\n")
		file(fmt.Sprintf("app.budget.test/assets/chunk-%05d.js", i), fmt.Sprintf("https://app.budget.test/assets/chunk-%05d.js", i), 1)
	}
	for i := 0; i < 10000; i++ { // one file loaded by 10k pages, with 10k versions
		add("app.budget.test", "/assets/main.js", "application/javascript", fmt.Sprintf("Referer: https://app.budget.test/page/%05d\nSec-Fetch-Dest: script\n", i))
	}
	file("app.budget.test/assets/main.js", "https://app.budget.test/assets/main.js", 10000)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

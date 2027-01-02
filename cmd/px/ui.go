package main

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

//go:embed web
var webFS embed.FS

const defaultUIPort = 8091

const uiHelp = `px ui [serve|stop] [--port N] [--open]

A read-only web page to browse requests and responses: list, filters, headers,
highlighted bodies, and a live tail. px ui runs detached (log: ~/.px/ui.log)
like px start, and prints its address. It reads the stores directly, so it
works with px stopped, and it never writes or sends anything.

The address it prints carries a token (kept in ~/.px/ui.json, mode 0600). The
page keeps it in the browser's local storage for that address only and sends
it with each request, so open that link once per browser profile.

  px ui          start it, or print the address if it runs
  px ui serve    run in the foreground (launchd, systemd, tmux)
  px ui stop     stop it

Flags:
  --port N   port for this run (default 8091); listens on 127.0.0.1 only
  --open     open the page in the default browser

Examples:
  px ui --open
  px ui stop
  px autostart on      start px and the UI at login, restarted if they die
`

func uiLockPath() string { return filepath.Join(home(), "ui.lock") }
func uiCfgPath() string  { return filepath.Join(home(), "ui.json") }

type uiCfg struct {
	Port  int    `json:"port"`
	Token string `json:"token,omitempty"` // the page needs it: ui.json is 0600, the API holds every cookie px saw
	// "header" once the token goes only in a header. Earlier tokens sat in a
	// cookie, which the browser sent to every port on 127.0.0.1.
	Auth string `json:"auth,omitempty"`
}

func loadUI() uiCfg {
	c := uiCfg{}
	if b, err := os.ReadFile(uiCfgPath()); err == nil {
		json.Unmarshal(b, &c)
	}
	if c.Port == 0 {
		c.Port = defaultUIPort
	}
	return c
}

func uiPid() (int, bool) { return lockPid(uiLockPath()) }

func setupUI(fs *flag.FlagSet) func([]string) error {
	port := fs.Int("port", defaultUIPort, "")
	open := fs.Bool("open", false, "")
	return func(args []string) error {
		sub := ""
		if len(args) > 1 {
			return usage("px ui takes serve or stop: px ui --help")
		}
		if len(args) == 1 {
			sub = args[0]
		}
		switch sub {
		case "serve":
			return serveUI(*port)
		case "stop":
			return stopUI()
		case "":
			return startUI(fs, *port, *open)
		}
		return usage("px ui: unknown %q: px ui --help", sub)
	}
}

func stopUI() error {
	pid, ok := uiPid()
	if !ok {
		note("px ui is not running")
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop px ui (pid %d): %v", pid, err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, ok := uiPid(); !ok {
			stdout.printf("stopped px ui (pid %d)\n", pid)
			return nil
		}
	}
	return fmt.Errorf("px ui (pid %d) is still running after 10s", pid)
}

func uiAnswers(port, pid int) bool {
	c := http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var v struct{ Pid int }
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.Pid == pid
}

func startUI(fs *flag.FlagSet, port int, open bool) error {
	logPath := filepath.Join(home(), "ui.log")
	if _, ok := uiPid(); !ok {
		logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer logf.Close()
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, "ui", "serve", "--port", strconv.Itoa(port))
		cmd.Stdout, cmd.Stderr = logf, logf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		exited := make(chan struct{})
		go func() { cmd.Wait(); close(exited) }()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			select {
			case <-exited:
				if _, ok := uiPid(); !ok {
					return usage("%s", lastLine(logPath))
				}
			default:
			}
			if pid, ok := uiPid(); ok && uiAnswers(loadUI().Port, pid) {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("px ui did not start in 15s: see %s", logPath)
			}
		}
	} else if isSet(fs, "port") {
		note("px ui is already running: --port applies when it next starts")
	}
	c := loadUI()
	url := fmt.Sprintf("http://127.0.0.1:%d/?token=%s", c.Port, c.Token)
	stdout.printf("px ui on %s\n", url)
	if open {
		opener := "xdg-open"
		if runtime.GOOS == "darwin" {
			opener = "open"
		}
		if err := exec.Command(opener, url).Start(); err != nil {
			note("could not open a browser: %v", err)
		}
	}
	return nil
}

func serveUI(port int) error {
	lf, err := os.OpenFile(uiLockPath(), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lockEx(lf); err != nil {
		if pid, ok := uiPid(); ok {
			return usage("px ui is already running (pid %d)", pid)
		}
		return usage("px ui lock is busy")
	}
	lf.Truncate(0)
	lf.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return usage("port %d is in use: px ui --port N", port)
		}
		return usage("can't listen on 127.0.0.1:%d: %v", port, err)
	}
	port = ln.Addr().(*net.TCPAddr).Port
	cfg := loadUI()
	// Kept across restarts so the page's stored token stays valid, and replaced
	// once if it may have gone out in a cookie.
	if cfg.Token == "" || cfg.Auth != "header" {
		t := make([]byte, 16)
		rand.Read(t)
		cfg.Token, cfg.Auth = hex.EncodeToString(t), "header"
	}
	cfg.Port = port
	b, _ := json.Marshal(cfg)
	if err := writeFile(uiCfgPath(), append(b, '\n'), 0600); err != nil {
		return err
	}
	ui := &uiServer{port: port, token: cfg.Token}
	srv := &http.Server{Handler: ui, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	fmt.Fprintf(os.Stderr, "px ui on 127.0.0.1:%d, pid %d\n", port, os.Getpid())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	srv.Close()
	return nil
}

// uiServer answers the page and its read-only JSON API. Every request opens
// stores through openRead, so nothing here can write.
type uiServer struct {
	port  int
	token string
}

// store opens the target's db read-only for one request. A fresh connection
// is needed because regex filters register SQLite functions per query.
func (u *uiServer) store(name string) (*target, *sql.DB, error) {
	tg, err := loadTarget(name)
	if err != nil {
		return nil, nil, err
	}
	db, err := openRead(tg.dir)
	return tg, db, err
}

func (u *uiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := r.Host
	if h != "127.0.0.1:"+strconv.Itoa(u.port) && h != "localhost:"+strconv.Itoa(u.port) {
		http.Error(w, "px ui: use http://127.0.0.1:"+strconv.Itoa(u.port), http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "px ui is read-only", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
	if _, err := r.Cookie("px_ui"); err == nil { // the old token cookie: drop it
		http.SetCookie(w, &http.Cookie{Name: "px_ui", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	// The page's files hold no data, so only the API needs the token.
	if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/ping" && !u.authed(r) {
		http.Error(w, "px ui: no valid token: open the link that px ui prints (px ui --open)", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/api/ping":
		u.json(w, map[string]any{"px": version, "pid": os.Getpid()})
	case r.URL.Path == "/api/targets":
		u.targets(w)
	case r.URL.Path == "/api/requests":
		u.list(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/requests/"):
		u.detail(w, r)
	case r.URL.Path == "/api/hosts":
		u.hosts(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		u.fail(w, 404, "no such endpoint")
	default:
		sub, _ := fs.Sub(webFS, "web")
		http.FileServer(http.FS(sub)).ServeHTTP(w, r)
	}
}

// authed checks the token in "Authorization: Bearer TOKEN". The page takes it
// from the ?token= link into localStorage, which only this port's origin
// reads. Not a cookie: cookies ignore the port, so every server on 127.0.0.1
// the browser visits would get it.
func (u *uiServer) authed(r *http.Request) bool {
	t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(t), []byte(u.token)) == 1
}

func (u *uiServer) json(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (u *uiServer) fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (u *uiServer) failErr(w http.ResponseWriter, err error) {
	var e *exitError
	if errors.As(err, &e) {
		u.fail(w, 400, strings.TrimPrefix(e.msg, "px: "))
		return
	}
	u.fail(w, 500, err.Error())
}

func (u *uiServer) targets(w http.ResponseWriter) {
	type t struct {
		Name     string `json:"name"`
		Requests int64  `json:"requests"`
	}
	out := []t{}
	for _, tg := range listTargets() {
		item := t{Name: tg.name}
		if _, db, err := u.store(tg.name); err == nil {
			db.QueryRow(countRows).Scan(&item.Requests)
			db.Close()
		}
		out = append(out, item)
	}
	u.json(w, map[string]any{"targets": out})
}

// pick finds the target of a request: ?target=, else the only one.
func (u *uiServer) pick(w http.ResponseWriter, r *http.Request) (*target, *sql.DB, bool) {
	name := r.URL.Query().Get("target")
	if name == "" {
		list := listTargets()
		if len(list) != 1 {
			u.fail(w, 400, "pass ?target=NAME")
			return nil, nil, false
		}
		name = list[0].name
	}
	tg, db, err := u.store(name)
	if err != nil {
		u.failErr(w, err)
		return nil, nil, false
	}
	return tg, db, true
}

type uiRow struct {
	ID     int64  `json:"id"`
	Time   int64  `json:"t"`
	Label  string `json:"label"`
	Method string `json:"method"`
	Scheme string `json:"scheme"`
	Host   string `json:"host"`
	Path   string `json:"path"`
	Status int    `json:"status"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	Ctype  string `json:"ctype"`
	Size   int64  `json:"size"`
	ReqLen int64  `json:"req_size"`
	Dur    int64  `json:"dur_ms"`
	Error  string `json:"error,omitempty"`
}

func toUIRow(r *row) uiRow {
	p := r.path
	if r.query != "" {
		p += "?" + r.query
	}
	return uiRow{r.id, r.start, r.label, r.method, r.scheme, r.authority(), p, r.status, r.kind, r.state, r.ctype, r.respLen, r.reqLen, r.dur, r.err}
}

func (u *uiServer) list(w http.ResponseWriter, r *http.Request) {
	tg, db, ok := u.pick(w, r)
	if !ok {
		return
	}
	defer db.Close()
	q := r.URL.Query()
	f := &filters{host: q.Get("host"), method: q.Get("method"), status: q.Get("status"), label: q.Get("label"), path: q.Get("path"), ct: q.Get("ct")}
	w2, err := f.build()
	if err != nil {
		u.failErr(w, err)
		return
	}
	if s := strings.ToLower(strings.TrimSpace(q.Get("q"))); s != "" {
		w2.conds = append(w2.conds, "instr(lower(host||"+pathQuery+"||' '||method||' '||label), ?) > 0")
		w2.args = append(w2.args, s)
	}
	if ids := q.Get("ids"); ids != "" { // re-read rows that were still pending, with the filters applied
		u.byIDs(w, db, w2, ids)
		return
	}
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	before, _ := strconv.ParseInt(q.Get("before_id"), 10, 64)
	after, _ := strconv.ParseInt(q.Get("after_id"), 10, 64)
	bound, asc := before, false
	if q.Has("after_id") {
		bound, asc = after, true
	}
	// Read the newest id first: rows landing after it are left to the next poll,
	// which starts from the newest row this one lists.
	var maxID int64
	db.QueryRow("SELECT COALESCE(MAX(id),0) FROM requests").Scan(&maxID)
	w2.conds = append(w2.conds, "id <= ?")
	w2.args = append(w2.args, maxID)
	// In-flight requests have no status yet, so a status filter skips them; the page
	// watches these ids and asks for them again until they finish. They are read
	// before the scan: a row only goes from pending to final, so each one is then
	// either watched or already final when the scan reads it.
	lo, hi := int64(0), maxID
	if asc {
		lo = after
	} else if before > 0 {
		hi = min(hi, before-1)
	}
	pend := pendingIDs(db, lo, hi)
	testHookUIRead()
	out := []uiRow{}
	w2.ahead = true
	err = scan(r.Context(), db, tg.dir, f, w2, asc, bound, limit, func(x *row) bool { // the page drops a search for the next one
		out = append(out, toUIRow(x))
		return len(out) < limit
	})
	if err != nil {
		u.failErr(w, err)
		return
	}
	if asc { // always newest first
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	more := len(out) == limit
	seen := map[int64]bool{}
	for _, x := range out {
		seen[x.ID] = true
	}
	pending := []int64{}
	for _, id := range pend {
		// Newest first with more to come: rows below the page come with the next page.
		if !seen[id] && (asc || !more || id > out[len(out)-1].ID) {
			pending = append(pending, id)
		}
	}
	u.json(w, map[string]any{"rows": out, "more": more, "max_id": maxID, "pending": pending})
}

// testHookUIRead runs between the pending query and the rows it guards.
var testHookUIRead = func() {}

// pendingIDs lists the in-flight rows with lo < id <= hi, newest first. seq
// stays 0 until a row is final, so its index finds them without a scan.
func pendingIDs(db *sql.DB, lo, hi int64) []int64 {
	ids := []int64{}
	rows, err := db.Query("SELECT id FROM requests WHERE seq=0 AND state='pending' AND id > ? AND id <= ? ORDER BY id DESC LIMIT 1000", lo, hi)
	if err != nil {
		return ids
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// byIDs returns the listed rows that match the filters, and which of them are still pending.
func (u *uiServer) byIDs(w http.ResponseWriter, db *sql.DB, w2 *where, ids string) {
	if err := w2.resolveHosts(db); err != nil {
		u.failErr(w, err)
		return
	}
	args := append([]any{}, w2.args...)
	var ph []string
	n := 0
	for _, s := range strings.Split(ids, ",") {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil && n < 200 {
			args = append(args, id)
			ph = append(ph, "?")
			n++
		}
	}
	out, pending := []uiRow{}, []int64{}
	if n > 0 {
		// Pending rows first, matching or not, as in list: a row that finishes
		// between the two reads is then final for the second.
		var pend []int64
		rows, err := db.Query("SELECT id FROM requests WHERE state='pending' AND id IN ("+strings.Join(ph, ",")+")", args[len(w2.args):]...)
		if err != nil {
			u.failErr(w, err)
			return
		}
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				pend = append(pend, id)
			}
		}
		rows.Close()
		testHookUIRead()
		rows, err = db.Query("SELECT "+rowCols+" FROM requests WHERE ("+w2.sql()+") AND id IN ("+strings.Join(ph, ",")+")", args...)
		if err != nil {
			u.failErr(w, err)
			return
		}
		done := map[int64]bool{}
		for rows.Next() {
			if x, err := scanRow(rows); err == nil {
				out = append(out, toUIRow(x))
				done[x.id] = x.state != "pending"
			}
		}
		rows.Close()
		for _, id := range pend {
			if !done[id] {
				pending = append(pending, id)
			}
		}
	}
	u.json(w, map[string]any{"rows": out, "pending": pending})
}

const uiBodyMax = 1 << 20

type uiBody struct {
	Text      string `json:"text"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Size      int64  `json:"size"` // bytes on the wire
	Error     string `json:"error,omitempty"`
}

// uiReadBody reads at most 1 MB of the decoded body, so a huge or hostile
// download costs the same as a small one.
func uiReadBody(db *sql.DB, dir string, r *row, side int, cenc string) uiBody {
	size := r.respLen
	if side == 0 {
		size = r.reqLen
	}
	read := func(raw bool) ([]byte, error) {
		rc, _, err := openSide(db, dir, r, side)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		src := io.Reader(rc)
		if !raw {
			// As px show does: a body still streaming, or cut short, decodes up to its end.
			if src, err = openDecoded(rc, cenc, r); err != nil {
				return nil, err
			}
		}
		return io.ReadAll(io.LimitReader(src, uiBodyMax+1))
	}
	b, err := read(false)
	if err != nil {
		b, err = read(true) // the stored bytes, when they don't decode
	}
	if err != nil {
		return uiBody{Error: err.Error()}
	}
	cut := len(b) > uiBodyMax
	if cut {
		b = b[:uiBodyMax]
	}
	if !isText(b[:min(len(b), 8192)]) {
		return uiBody{Binary: true, Size: size}
	}
	return uiBody{Text: strings.ToValidUTF8(string(b), ""), Truncated: cut, Size: size}
}

func (u *uiServer) detail(w http.ResponseWriter, r *http.Request) {
	tg, db, ok := u.pick(w, r)
	if !ok {
		return
	}
	defer db.Close()
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/requests/"), 10, 64)
	if err != nil {
		u.fail(w, 400, "bad request id")
		return
	}
	x, err := getRow(db, id)
	if err != nil {
		u.fail(w, 404, fmt.Sprintf("no request %d", id))
		return
	}
	reqH, respH := getHeaders(db, id, 0), getHeaders(db, id, 1)
	type frame struct {
		N         int64  `json:"n"`
		Dir       string `json:"dir"`
		T         int64  `json:"t_ms"`
		Op        string `json:"op"`
		Len       int64  `json:"len"`
		Text      string `json:"text"`
		Truncated bool   `json:"truncated,omitempty"`
	}
	out := map[string]any{
		"row":        toUIRow(x),
		"url":        x.url(),
		"proto":      x.proto,
		"req":        map[string]any{"headers": reqH, "body": uiReadBody(db, tg.dir, x, 0, headerValue(reqH, "Content-Encoding"))},
		"resp":       map[string]any{"headers": respH},
		"ttfb_ms":    x.ttfb,
		"resp_bytes": x.respLen,
	}
	out["curl"] = uiCurl(db, tg, x)
	switch x.kind {
	case "ws":
		frames := []frame{}
		rows, err := db.Query("SELECT n, dir, t_ms, opcode, len, payload, hash FROM ws_frames WHERE id=? ORDER BY n LIMIT 500", id)
		if err == nil {
			for rows.Next() {
				var f frame
				var d, op int
				var p []byte
				var hash string
				if rows.Scan(&f.N, &d, &f.T, &op, &f.Len, &p, &hash) == nil {
					f.Dir = map[int]string{0: "sent", 1: "received"}[d]
					f.Op = opNames[op]
					if hash != "" { // over 4 KB: in the body store
						p = uiFramePayload(tg.dir, hash)
					}
					cut := len(p) > uiFrameMax
					if cut {
						k := uiFrameMax
						for k > uiFrameMax-utf8.UTFMax && !utf8.RuneStart(p[k]) {
							k-- // cut before a rune, not inside it
						}
						p = p[:k]
					}
					if isText(p) {
						f.Text, f.Truncated = string(p), cut
					}
					frames = append(frames, f)
				}
			}
			rows.Close()
		}
		var total int64 // n counts from 1
		db.QueryRow("SELECT COALESCE(MAX(n),0) FROM ws_frames WHERE id=?", id).Scan(&total)
		out["resp"] = map[string]any{"headers": respH, "frames": frames, "frames_total": total}
	default:
		out["resp"] = map[string]any{"headers": respH, "body": uiReadBody(db, tg.dir, x, 1, x.cenc)}
	}
	u.json(w, out)
}

// uiFrameMax is how much of a frame's payload the page shows.
const uiFrameMax = 4096

// uiFramePayload reads the start of a payload from the body store: enough to
// show uiFrameMax bytes and tell that there is more.
func uiFramePayload(dir, hash string) []byte {
	rc, err := openBody(dir, hash)
	if err != nil {
		return nil
	}
	defer rc.Close()
	b, _ := io.ReadAll(io.LimitReader(rc, uiFrameMax+utf8.UTFMax))
	return b
}

func (u *uiServer) hosts(w http.ResponseWriter, r *http.Request) {
	_, db, ok := u.pick(w, r)
	if !ok {
		return
	}
	defer db.Close()
	type h struct {
		Host string `json:"host"`
		N    int    `json:"n"`
	}
	out := []h{}
	rows, err := db.QueryContext(r.Context(), "SELECT host, COUNT(*) c FROM requests GROUP BY host ORDER BY c DESC, host LIMIT 100")
	if err != nil {
		u.failErr(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var x h
		if rows.Scan(&x.Host, &x.N) == nil {
			out = append(out, x)
		}
	}
	u.json(w, map[string]any{"hosts": out})
}

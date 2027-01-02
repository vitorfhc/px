package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The control port: the Chrome extension holds a WebSocket to it, px says on
// it where the proxy listens, and px ext reads and changes the extension's
// settings through it. extension/background.js names the same port, so it
// never changes.
const controlPort = 8089

// extState is one Chrome profile as its extension reports it. The extension's
// storage is the only copy: px writes none of it down.
type extState struct {
	ID       int    `json:"id,omitempty"` // the command this answers
	Profile  string `json:"profile"`
	Target   string `json:"target"`
	Label    string `json:"label"`
	On       bool   `json:"on"`
	Fallback bool   `json:"fallback"`
	Badge    string `json:"badge"`
}

var profileRE = regexp.MustCompile(`^[0-9a-f]{4}$`)

// valid keeps text that another local program may send, posing as an
// extension, out of an agent's terminal.
func (s extState) valid() bool {
	return profileRE.MatchString(s.Profile) && (s.Target == "" || checkName(s.Target) == nil) && labelRE.MatchString(s.Label) &&
		(s.Badge == "" || s.Badge == "ON" || s.Badge == "SET" || s.Badge == "DOWN")
}

// extSet is what px ext set changes; a nil field stays as it is.
type extSet struct {
	Target   *string `json:"target,omitempty"`
	Label    *string `json:"label,omitempty"`
	On       *bool   `json:"on,omitempty"`
	Fallback *bool   `json:"fallback,omitempty"`
}

type control struct {
	port, proxyPort int
	token           string

	mu      sync.Mutex
	conns   map[*extConn]bool // those that have reported their settings
	waiting map[int]chan extState
	lastID  int
}

type extConn struct {
	ws    *websocket.Conn
	state extState
	gone  chan struct{}
}

// extPort is the control port this px should open, or "" for none: only the px
// of ~/.px takes it, so a px run for a test (PX_HOME) can't take over the
// user's browser. PX_EXT_PORT is for px's tests.
func extPort() string {
	if port := os.Getenv("PX_EXT_PORT"); port != "" {
		return port
	}
	if u, err := os.UserHomeDir(); err != nil || home() != filepath.Join(u, ".px") {
		return ""
	}
	return strconv.Itoa(controlPort)
}

// listenControl opens the control port, or returns nil and logs why not: px
// proxies without it.
func listenControl() net.Listener {
	port := extPort()
	if port == "" {
		log.Printf("px ext is off: only the px of ~/.px serves the Chrome extension")
		return nil
	}
	addr := net.JoinHostPort("127.0.0.1", port)
	// macOS lets px bind 127.0.0.1 beside a server on every address, and then
	// px would get that server's local visitors.
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		log.Printf("px ext is off: another program answers on %s", addr)
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("px ext is off: can't listen on %s: %v", addr, err)
		return nil
	}
	return ln
}

func newControl(port, proxyPort int, token string) *control {
	return &control{port: port, proxyPort: proxyPort, token: token, conns: map[*extConn]bool{}, waiting: map[int]chan extState{}}
}

func newToken() string {
	t := make([]byte, 16)
	rand.Read(t)
	return hex.EncodeToString(t)
}

func (c *control) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if port := strconv.Itoa(c.port); r.Host != "127.0.0.1:"+port && r.Host != "localhost:"+port {
		http.Error(w, "px: use 127.0.0.1:"+port, http.StatusBadRequest)
		return
	}
	if r.URL.Path == "/ext" {
		c.extension(w, r)
		return
	}
	// The token is in px.json (0600): no web page or other user can use px ext.
	t, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(t), []byte(c.token)) != 1 {
		http.Error(w, "px: only px ext is answered here", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		c.list(w)
		return
	}
	c.set(w, r)
}

// extension serves one profile's WebSocket. A page can't forge the Origin
// header, so no site under test gets in.
func (c *control) extension(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Origin"), "chrome-extension://") {
		http.Error(w, "px: only the px extension connects here", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"chrome-extension://*"}})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	conn := &extConn{ws: ws, gone: make(chan struct{})}
	defer func() {
		c.mu.Lock()
		delete(c.conns, conn)
		c.mu.Unlock()
		close(conn.gone)
	}()
	ctx := context.Background() // the request's ends with the handler, not the socket
	if ws.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"proxyPort":%d}`, c.proxyPort))) != nil {
		return
	}
	go func() {
		// Chrome stops an extension's worker after 30 s without an event.
		for t := time.NewTicker(20 * time.Second); ; {
			select {
			case <-t.C:
				ws.Write(ctx, websocket.MessageText, []byte("{}"))
			case <-conn.gone:
				t.Stop()
				return
			}
		}
	}()
	for {
		_, b, err := ws.Read(ctx)
		var s extState
		if err != nil || json.Unmarshal(b, &s) != nil || !s.valid() {
			return
		}
		c.mu.Lock()
		conn.state = s
		c.conns[conn] = true
		if ch := c.waiting[s.ID]; ch != nil {
			ch <- s
			delete(c.waiting, s.ID)
		}
		c.mu.Unlock()
	}
}

func (c *control) list(w http.ResponseWriter) {
	list := []extState{}
	c.mu.Lock()
	for conn := range c.conns {
		list = append(list, conn.state)
	}
	c.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Profile < list[j].Profile })
	json.NewEncoder(w).Encode(list)
}

// set sends one change (POST /PROFILE) and answers with the state after it,
// 404 when nothing was sent, or 502 when the outcome is unknown.
func (c *control) set(w http.ResponseWriter, r *http.Request) {
	var set extSet
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&set); err != nil {
		http.Error(w, "bad change: "+err.Error(), http.StatusNotFound)
		return
	}
	ch := make(chan extState, 1)
	c.mu.Lock()
	var found []*extConn
	for conn := range c.conns {
		if "/"+conn.state.Profile == r.URL.Path {
			found = append(found, conn)
		}
	}
	c.lastID++
	id := c.lastID
	c.waiting[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
	}()
	if len(found) == 0 {
		http.Error(w, "that Chrome profile just disconnected, nothing changed: px ext", http.StatusNotFound)
		return
	}
	if len(found) > 1 {
		http.Error(w, "several connected Chrome profiles have that id, nothing changed: one is a copy of the other's folder. Close it, or remove and load the extension again in it for a new id", http.StatusNotFound)
		return
	}
	conn := found[0]
	b, _ := json.Marshal(struct {
		ID  int    `json:"id"`
		Set extSet `json:"set"`
	}{id, set})
	if conn.ws.Write(r.Context(), websocket.MessageText, b) == nil {
		select {
		case s := <-ch:
			json.NewEncoder(w).Encode(s)
			return
		case <-conn.gone:
		case <-time.After(10 * time.Second):
		}
	}
	http.Error(w, "the extension didn't confirm the change, so it may or may not have applied: px ext shows the settings, and the same px ext set is safe to repeat", http.StatusBadGateway)
}

func extOff() string {
	return "this px doesn't serve the Chrome extension: " + filepath.Join(home(), "px.log") + " says why (none there: this px started before an update, px stop && px start)"
}

// callControl is px ext's side: a request to the running px's control port.
func callControl(method, path string, body, out any) error {
	if _, ok := daemonPid(); !ok {
		return usage("px is not running: px start")
	}
	cfg := loadDaemon()
	if cfg.ExtPort == 0 {
		return usage("%s", extOff())
	}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", cfg.ExtPort, path), bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+cfg.ExtToken)
	c := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		if resp.StatusCode == http.StatusNotFound {
			return usage("%s", strings.TrimSpace(string(msg)))
		}
		return errors.New(strings.TrimSpace(string(msg)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

const extHelp = `px ext
px ext set [PROFILE] [--target T] [--label L] [--proxy on|off] [--fallback on|off]

Reads and changes the settings of the px Chrome extension, as its popup does.
px ext lists the connected Chrome profiles: a fixed id, its target and label,
whether its traffic goes through px, whether it browses directly while px is
stopped (the fallback), and its badge: ON, SET (no target yet, pages fail),
DOWN (px is stopped) or - (off). One connects within 30 s of px starting.

px ext set changes what its flags name and prints the profile once that has
applied, from the next request on. PROFILE is an id or a label, needed when
several are connected. Open streams keep the old target and label, and stay
on px after --proxy off, until their page reloads. This is the user's own
browser: change it when they ask. Exit 2: nothing changed; 1: not confirmed.

Flags of px ext set:
  --target T          a target px has (px ps); -t isn't taken here
  --label L           1-64 of [A-Za-z0-9._+-]
  --proxy on|off      go through px, or browse directly with nothing recorded
  --fallback on|off   while px is stopped, browse directly or let pages fail

Examples:
  px ext
  px ext set --label bob
  px ext set 3fa9 --target acme --label alice --proxy on
`

func setupExt(fs *flag.FlagSet) func([]string) error {
	target := fs.String("target", "", "")
	label := fs.String("label", "", "")
	proxy := fs.String("proxy", "", "")
	fallback := fs.String("fallback", "", "")
	return func(args []string) error {
		if targetFlag != "" {
			return usage("px ext takes no -t: px ext set --target NAME changes a profile's target")
		}
		if len(args) == 0 {
			if fs.NFlag() > 0 {
				return usage("px ext only lists: px ext set changes settings")
			}
			return listExt()
		}
		if args[0] != "set" || len(args) > 2 {
			return usage("px ext takes set, then at most one profile: px ext --help")
		}
		if len(args) == 2 && args[1] == "" { // an unset shell variable
			return usage("empty PROFILE: name an id or a label from px ext, or leave it out")
		}
		var set extSet
		if isSet(fs, "target") {
			if _, err := loadTarget(*target); err != nil {
				return err
			}
			set.Target = target
		}
		if isSet(fs, "label") {
			if !labelRE.MatchString(*label) {
				return usage("bad label %q: use 1-64 of [A-Za-z0-9._+-]", *label)
			}
			set.Label = label
		}
		var err error
		if set.On, err = onOff(fs, "proxy", *proxy); err != nil {
			return err
		}
		if set.Fallback, err = onOff(fs, "fallback", *fallback); err != nil {
			return err
		}
		if set == (extSet{}) {
			return usage("nothing to change: --target, --label, --proxy or --fallback")
		}
		return setExt(strings.Join(args[1:], ""), set)
	}
}

func onOff(fs *flag.FlagSet, name, v string) (*bool, error) {
	if !isSet(fs, name) {
		return nil, nil
	}
	if v != "on" && v != "off" {
		return nil, usage("--%s takes on or off", name)
	}
	on := v == "on"
	return &on, nil
}

const noProfile = "no Chrome profile is connected: one connects within 30 s of px or Chrome starting (after a px update, reload the extension in chrome://extensions)"

func listExt() error {
	var list []extState
	if err := callControl("GET", "/", nil, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		note(noProfile)
		return nil
	}
	printExt(list...)
	return nil
}

func printExt(list ...extState) {
	stdout.printf("PROFILE  TARGET  LABEL  PROXY  FALLBACK  BADGE\n")
	word := map[bool]string{true: "on", false: "off"}
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	for _, s := range list {
		stdout.printf("%s  %s  %s  %s  %s  %s\n", s.Profile, dash(s.Target), s.Label, word[s.On], word[s.Fallback], dash(s.Badge))
	}
}

// pickProfile finds the profile sel names, by id and then by label; with no
// sel, the only one.
func pickProfile(list []extState, sel string) (extState, error) {
	if len(list) == 0 {
		return extState{}, usage(noProfile)
	}
	var names []string
	var found []extState
	for _, s := range list {
		if s.Profile == sel {
			return s, nil
		}
		if sel == "" || s.Label == sel {
			found = append(found, s)
		}
		names = append(names, fmt.Sprintf("%s %s:%s", s.Profile, s.Target, s.Label))
	}
	if len(found) == 1 {
		return found[0], nil
	}
	if len(found) == 0 {
		return extState{}, usage("no connected Chrome profile has the id or label %q: %s", sel, strings.Join(names, ", "))
	}
	return extState{}, usage("several Chrome profiles match, name one by its id: %s", strings.Join(names, ", "))
}

func setExt(sel string, set extSet) error {
	var list []extState
	if err := callControl("GET", "/", nil, &list); err != nil {
		return err
	}
	old, err := pickProfile(list, sel)
	if err != nil {
		return err
	}
	var now extState
	if err := callControl("POST", "/"+old.Profile, set, &now); err != nil {
		return err
	}
	printExt(now)
	if now.On && now.Target == "" {
		note("it has no target, so its pages fail: px ext set %s --target NAME", now.Profile)
	}
	if old.On && old.Target != "" && (!now.On || now.Target != old.Target || now.Label != old.Label) {
		if n := openStreams(old.Target, old.Label); n > 0 {
			note("%d still open as %s:%s until their pages reload: px ls -t %s --label %s --pending", n, old.Target, old.Label, old.Target, shq(regexp.QuoteMeta(old.Label)))
		}
	}
	return nil
}

// openStreams counts what a change can't move: requests still open under the
// target and label. One under a second old is a stream only once px knows it.
func openStreams(target, label string) (n int) {
	db, err := openRead(targetDir(target))
	if err != nil {
		return 0
	}
	defer db.Close()
	db.QueryRow("SELECT COUNT(*) FROM requests WHERE seq=0 AND state='pending' AND label=? AND (kind IN ('sse','ws') OR start_ms<?)",
		label, time.Now().Add(-time.Second).UnixMilli()).Scan(&n)
	return n
}

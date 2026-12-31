package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// px's folder is absolute whatever PX_HOME or HOME say, and with neither
// there is no folder to fall back to.
func TestHomeAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PX_HOME", "work/px")
	if h := home(); h != filepath.Join(dir, "work", "px") {
		t.Errorf("relative PX_HOME: home() = %q", h)
	}
	if fi, err := os.Stat(filepath.Join(dir, "work", "px")); err != nil || !fi.IsDir() {
		t.Errorf("home() made no folder: %v", err)
	}
	t.Setenv("PX_HOME", "~/x") // quoted, so no shell expanded it
	if h := home(); h != filepath.Join(dir, "~", "x") {
		t.Errorf("PX_HOME ~/x: home() = %q", h)
	}
	t.Setenv("PX_HOME", "")
	t.Setenv("HOME", "rel")
	if h := home(); h != filepath.Join(dir, "rel", ".px") {
		t.Errorf("relative HOME: home() = %q", h)
	}
	t.Setenv("HOME", "")
	_, err := homeDir()
	var e *exitError
	if !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "set HOME, or PX_HOME") {
		t.Errorf("no HOME: homeDir() = %v", err)
	}
}

// lockEx waits out the shared lock px ps, env, stop and start take for an
// instant, but fails at once on a holder: a serve that lost a race to start
// must not take over when the winner stops.
func TestLockExWaitsOutAProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	probe, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		time.Sleep(60 * time.Millisecond)
		syscall.Flock(int(probe.Fd()), syscall.LOCK_UN)
		close(done)
	}()
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := lockEx(f); err != nil {
		t.Errorf("lockEx during a 60 ms probe: %v", err)
	}
	<-done
	g, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	start := time.Now()
	if err := lockEx(g); err == nil || time.Since(start) > 15*time.Millisecond {
		t.Errorf("lockEx on a held lock: %v after %v", err, time.Since(start))
	}
}

func TestFreeName(t *testing.T) {
	t.Setenv("PX_HOME", t.TempDir())
	os.MkdirAll(targetDir("acme-old"), 0700)
	if n := freeName("acme", nil); n != "acme-old2" {
		t.Errorf("freeName beside target acme-old: %q", n)
	}
	inst := filepath.Join(t.TempDir(), "instances")
	os.MkdirAll(filepath.Join(inst, "Zed-OLD"), 0700)
	entries, _ := os.ReadDir(inst)
	if n := freeName("zed", entries); n != "zed-old2" {
		t.Errorf("freeName beside instance Zed-OLD: %q", n)
	}
	long := strings.Repeat("a", 64)
	if n := freeName(long, nil); len(n) != 64 || !strings.HasSuffix(n, "-old") || checkName(n) != nil {
		t.Errorf("freeName of a 64-char name: %q", n)
	}
}

// stubSh records the commands autostart runs instead of running them;
// launchctl print says the services are loaded while *loaded is true.
func stubSh(t *testing.T, loaded *bool) *[]string {
	var calls []string
	orig := sh
	sh = func(name string, a ...string) error {
		c := strings.Join(append([]string{name}, a...), " ")
		calls = append(calls, c)
		if name == "launchctl" && len(a) > 0 && a[0] == "print" && !*loaded {
			return errors.New("not loaded")
		}
		return nil
	}
	t.Cleanup(func() { sh = orig })
	return &calls
}

func autostartHome(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PX_HOME", filepath.Join(dir, ".px"))
	return dir
}

func countCalls(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// On macOS, px autostart on loads services that aren't loaded, leaves loaded
// ones alone, and reloads (restarts) only one whose file changed.
func TestAutostartOnLeavesLoadedServices(t *testing.T) {
	dir := autostartHome(t)
	loaded := false
	calls := stubSh(t, &loaded)
	if err := autostart("on", "/usr/local/bin/px", true); err != nil {
		t.Fatal(err)
	}
	if countCalls(*calls, "launchctl bootstrap") != 2 || countCalls(*calls, "launchctl bootout") != 0 {
		t.Errorf("first on: %q", *calls)
	}
	loaded, *calls = true, nil
	if err := autostart("on", "/usr/local/bin/px", true); err != nil {
		t.Fatal(err)
	}
	if countCalls(*calls, "launchctl bootstrap") != 0 || countCalls(*calls, "launchctl bootout") != 0 {
		t.Errorf("on again, nothing changed: stopped or reloaded a loaded service: %q", *calls)
	}
	*calls = nil
	if err := autostart("on", "/opt/px/px", true); err != nil {
		t.Fatal(err)
	}
	if countCalls(*calls, "launchctl bootout") != 2 || countCalls(*calls, "launchctl bootstrap") != 2 {
		t.Errorf("on with another binary: %q", *calls)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "Library", "LaunchAgents", "dev.px.plist"))
	if !strings.Contains(string(b), "<string>/opt/px/px</string>") {
		t.Errorf("plist not rewritten:\n%s", b)
	}
}

// On Linux, linger is asked for the caller, never for an empty $USER, and the
// unit names px's folder absolutely.
func TestAutostartOnLinux(t *testing.T) {
	dir := autostartHome(t)
	t.Setenv("USER", "")
	t.Chdir(dir)
	t.Setenv("PX_HOME", "rel")
	loaded := true
	calls := stubSh(t, &loaded)
	if err := autostart("on", "/usr/local/bin/px", false); err != nil {
		t.Fatal(err)
	}
	if countCalls(*calls, "loginctl") != 1 || countCalls(*calls, "loginctl enable-linger") != 1 {
		t.Errorf("linger: %q", *calls)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "loginctl") && c != "loginctl enable-linger" {
			t.Errorf("linger with an argument: %q", c)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".config", "systemd", "user", "px.service"))
	if !strings.Contains(string(b), `Environment="PX_HOME=`+filepath.Join(dir, "rel")+`"`) {
		t.Errorf("unit with a relative PX_HOME:\n%s", b)
	}
	t.Setenv("HOME", "")
	if err := autostart("on", "/usr/local/bin/px", false); err == nil || !strings.Contains(err.Error(), "set HOME") {
		t.Errorf("on with no HOME: %v", err)
	}
}

// holdLock makes this process the running px of a new home.
func holdLock(t *testing.T) {
	t.Helper()
	t.Setenv("PX_HOME", t.TempDir())
	lf, err := os.OpenFile(lockPath(), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lf.Close() })
	if err := lockEx(lf); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(lf, os.Getpid())
}

// px start waits for a px that is still opening its targets: on a store that
// took over 15 s it reported a failure while px went on starting. A px that
// listens but never answers still fails.
func TestStartWaitsForSlowOpen(t *testing.T) {
	defer func(d time.Duration) { startWait = d }(startWait)
	startWait = 200 * time.Millisecond
	for _, c := range []struct {
		name, reply string
		ok          bool
	}{
		{"opens slowly", fmt.Sprintf(`{"px":"test","pid":%d}`, os.Getpid()), true},
		{"never answers", "busy", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			holdLock(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().(*net.TCPAddr)
			ln.Close() // refused until px has opened its targets
			if err := (daemonCfg{Port: addr.Port}).save(); err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Addr: addr.String(), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, c.reply) })}
			defer srv.Close()
			time.AfterFunc(4*startWait, func() { srv.ListenAndServe() })
			start := time.Now()
			err = waitUp(nil, "px.log")
			if (err == nil) != c.ok {
				t.Errorf("waitUp: %v", err)
			}
			if d := time.Since(start); d < 4*startWait {
				t.Errorf("gave up after %v, before px listened", d)
			}
		})
	}
}

// px saves its control port just before it answers. px start read px.json
// before asking, so it could say px doesn't serve the extension when it does.
func TestStartReadsControlPortLast(t *testing.T) {
	holdLock(t)
	t.Setenv("PX_EXT_PORT", "1")
	port := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := (daemonCfg{Port: port, ExtPort: 1}).save(); err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, `{"px":"test","pid":%d}`, os.Getpid())
	}))
	defer srv.Close()
	port = srv.Listener.Addr().(*net.TCPAddr).Port
	if err := (daemonCfg{Port: port}).save(); err != nil {
		t.Fatal(err)
	}
	var err error
	out, errs := fixCapture(func() { err = waitUp(nil, "px.log") })
	if err != nil || !strings.Contains(out, "px on 127.0.0.1:") || strings.Contains(errs, "extension") {
		t.Errorf("waitUp: %v\n%s%s", err, out, errs)
	}
}

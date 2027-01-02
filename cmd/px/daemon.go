package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// homeDir is PX_HOME, else ~/.px, made absolute: SQLite reads a relative
// path's first folder as a URI authority, and launchd and systemd run px from
// another folder. With no home folder it fails, never falling back to ".".
func homeDir() (string, error) {
	h := os.Getenv("PX_HOME")
	if h == "" {
		u, err := os.UserHomeDir()
		if err != nil {
			return "", usage("can't find your home folder (%v): set HOME, or PX_HOME to px's folder", err)
		}
		h = filepath.Join(u, ".px")
	}
	abs, err := filepath.Abs(h)
	if err != nil {
		return "", usage("can't make px's folder %s absolute: %v", h, err)
	}
	return abs, nil
}

// home is homeDir, created 0700 since it holds every cookie px sees. Without
// one px exits 2.
func home() string {
	h, err := homeDir()
	if err != nil {
		note("%v", err)
		os.Exit(2)
	}
	os.MkdirAll(h, 0700)
	return h
}

// defaultPort is px's one port; --port is for tests and clashes.
const defaultPort = 8090

// daemonCfg is px.json: what the last px serve ran with.
type daemonCfg struct {
	Port     int  `json:"port"`
	NoMirror bool `json:"no_mirror,omitempty"`
	// The control port px ext uses, 0 while this px doesn't serve the Chrome
	// extension, and the token it asks for.
	ExtPort  int    `json:"ext_port,omitempty"`
	ExtToken string `json:"ext_token,omitempty"`
}

func loadDaemon() daemonCfg {
	c := daemonCfg{}
	if b, err := os.ReadFile(filepath.Join(home(), "px.json")); err == nil {
		json.Unmarshal(b, &c)
	}
	if c.Port == 0 {
		c.Port = defaultPort
	}
	return c
}

func (c daemonCfg) save() error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeFile(filepath.Join(home(), "px.json"), append(b, '\n'), 0600)
}

func lockPath() string { return filepath.Join(home(), "lock") }

// lockPid returns the pid in a lock file while a process holds it. px prune
// holds the daemon's lock with the file emptied, which reads as not running.
func lockPid(path string) (int, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return 0, false
	}
	b := make([]byte, 32)
	n, _ := f.Read(b)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	return pid, pid > 0
}

// daemonPid is the running daemon's pid.
func daemonPid() (int, bool) { return lockPid(lockPath()) }

// lockEx takes the lock on f, or fails if another process holds it. lockPid
// and locked hold a shared lock for an instant to look (px ps and env once,
// px start and stop every 50 ms while they wait): while only such a look is in
// the way it tries again, for up to 200 ms. It fails at once on a holder, so
// a serve that lost a race to start can't take over when the winner stops.
func lockEx(f *os.File) error {
	fd := int(f.Fd())
	for i := 0; ; i++ {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		// A shared lock is to be had only while nobody holds it exclusively.
		if i == 9 || syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB) != nil {
			return err
		}
		syscall.Flock(fd, syscall.LOCK_UN)
		time.Sleep(20 * time.Millisecond)
	}
}

// locked reports whether a process holds the lock file at path.
func locked(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// resolve picks the target: -t, else PX_TARGET, else the only one. It says
// which on stderr.
func resolve() (*target, error) {
	name := targetFlag
	if name == "" {
		name = os.Getenv("PX_TARGET")
	}
	if name == "" {
		list, bad := allTargets()
		names := targetNames(list)
		for _, b := range bad { // counted, so a broken one can't make another the only one
			names = append(names, b.name)
		}
		switch len(names) {
		case 0:
			return nil, usage("no target yet: px target add NAME")
		case 1:
			name = names[0]
		default:
			return nil, usage("several targets (%s): add -t NAME", strings.Join(names, ", "))
		}
	}
	tg, err := loadTarget(name)
	if err != nil {
		return nil, err
	}
	note("target %s", tg.name)
	return tg, nil
}

// migrate moves the folders of the px that ran one daemon per instance
// (~/.px/instances/NAME) to targets of the same name, traffic and mirror kept.
// One it can't move stays, with the fix in px.log, and the others still move.
// Files there, such as macOS's .DS_Store, are no instance.
func migrate() error {
	old := filepath.Join(home(), "instances")
	entries, err := os.ReadDir(old)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if lock := filepath.Join(old, e.Name(), "lock"); e.IsDir() && locked(lock) {
			// An old px prune holds the lock with the file emptied.
			if pid, _ := lockPid(lock); pid > 0 {
				return usage("an old px instance %s is running (pid %d): kill %d, then px start", e.Name(), pid, pid)
			}
			return usage("an old px prune is working on instance %s: px start when it ends", e.Name())
		}
	}
	left := false
	for _, e := range entries {
		src, name := filepath.Join(old, e.Name()), e.Name()
		if !e.IsDir() {
			continue
		}
		if checkName(name) != nil {
			log.Printf("migrate: left %s: rename it to 1-64 of [A-Za-z0-9._-], then px stop and px start", src)
			left = true
			continue
		}
		dst := targetDir(name)
		if d := diskName(name); d != "" {
			exists := "target " + d + " exists"
			if d != name {
				exists += ", and names that differ only in case are one name"
			}
			free := filepath.Join(old, freeName(name, entries))
			log.Printf("migrate: left %s: %s: to keep it as target %s, mv %s %s, then px stop and px start; or delete it",
				src, exists, filepath.Base(free), shq(src), shq(free))
			left = true
			continue
		}
		var ic struct {
			Mirror string `json:"mirror"`
		}
		if b, err := os.ReadFile(filepath.Join(src, "instance.json")); err == nil {
			json.Unmarshal(b, &ic)
		}
		if err := os.MkdirAll(targetsDir(), 0700); err != nil {
			return err
		}
		// target.json first: a folder moves whole, so a crash leaves it in
		// instances/ for the next start to move.
		tg := &target{name: name, dir: src, cfg: targetCfg{Mirror: ic.Mirror}}
		if err := tg.save(); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
		os.Remove(filepath.Join(dst, "instance.json"))
		os.Remove(filepath.Join(dst, "lock"))
		log.Printf("migrate: instance %s is now target %s (%s)", name, name, dst)
	}
	if !left {
		for _, e := range entries {
			if !e.IsDir() {
				os.Remove(filepath.Join(old, e.Name()))
			}
		}
		os.Remove(old) // only once empty
	}
	return nil
}

// freeName is a target name for an instance whose name a target has: name-old,
// name-old2 and so on, which no target or other instance has.
func freeName(name string, instances []os.DirEntry) string {
	for i := 1; ; i++ {
		suffix := "-old"
		if i > 1 {
			suffix += strconv.Itoa(i)
		}
		n := name[:min(len(name), 64-len(suffix))] + suffix
		taken := diskName(n) != ""
		for _, e := range instances {
			taken = taken || strings.EqualFold(e.Name(), n)
		}
		if !taken {
			return n
		}
	}
}

const serveHelp = `px serve [--port N] [--no-mirror]

Runs px in the foreground (for launchd, tmux or tests): takes its lock
(exit 2 if another process holds it), moves folders of the old
one-daemon-per-instance px to targets, opens every target and stores
leftover streams from a crash, then listens on 127.0.0.1:8090. Logs go
to stderr.

Flags:
  --port N       port for this run (default 8090); the extension follows it
  --no-mirror    don't mirror JS and HTML this run

Examples:
  px serve
  px serve --no-mirror
  PX_HOME=/tmp/pxh px serve --port 8091
`

func setupServe(fs *flag.FlagSet) func([]string) error {
	port := fs.Int("port", defaultPort, "")
	noMirror := fs.Bool("no-mirror", false, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px serve takes no arguments: targets are added with px target add NAME")
		}
		return serve(*port, *noMirror)
	}
}

func serve(port int, noMirror bool) error {
	lf, err := os.OpenFile(lockPath(), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer lf.Close() // also keeps the lock's file from being collected
	if err := lockEx(lf); err != nil {
		if pid, ok := daemonPid(); ok {
			return usage("px is already running (pid %d)", pid)
		}
		return usage("px prune is working: start px when it ends")
	}
	lf.Truncate(0)
	lf.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	// A stop during setup waits for it: no half-moved folder or store.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	// px.json names this run's port from now on, so px env and px start
	// don't hand out the last run's port while targets open.
	cfg := daemonCfg{Port: port, NoMirror: noMirror}
	if err := cfg.save(); err != nil {
		return err
	}
	if err := migrate(); err != nil {
		return err
	}
	ca, err := loadCA()
	if err != nil {
		return err
	}
	rg := newRegistry(noMirror)
	list, bad := allTargets()
	for _, b := range bad {
		log.Printf("left out until it is fixed: %v", b.err)
	}
	for _, tg := range list {
		// One broken target doesn't stop the others: its requests get 502
		// with the error, and it opens once fixed.
		if _, err := rg.get(tg.name); err != nil {
			log.Printf("target %s: %v", tg.name, err)
		}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		rg.closeAll()
		if errors.Is(err, syscall.EADDRINUSE) {
			return usage("port %d is in use: px ps, or px start --port N", port)
		}
		return usage("can't listen on 127.0.0.1:%d: %v", port, err)
	}
	cfg.Port = ln.Addr().(*net.TCPAddr).Port // --port 0: the system picked it
	cln := listenControl()
	if cln != nil {
		cfg.ExtPort, cfg.ExtToken = cln.Addr().(*net.TCPAddr).Port, newToken()
	}
	if err := cfg.save(); err != nil {
		rg.closeAll()
		return err
	}
	if cln != nil {
		go http.Serve(cln, newControl(cfg.ExtPort, cfg.Port, cfg.ExtToken))
	}
	p := newProxy(cfg.Port, ca, rg)
	p.serve(ln)
	log.Printf("px %s on 127.0.0.1:%d, pid %d, targets: %s", version, cfg.Port, os.Getpid(), strings.Join(targetNames(listTargets()), ", "))
	go watchLatest()
	s := <-sig
	log.Printf("%v: stopping", s)
	p.stop()
	rg.closeAll()
	log.Printf("stopped")
	return nil
}

const startHelp = `px start [--port N] [--no-mirror]

Runs px serve detached (logging to ~/.px/px.log), waits until it listens,
and prints its address, pid, targets and the px env line to run. If px
already runs, prints the same. One px serves every target on 127.0.0.1:8090;
px target add NAME adds one, even while px runs.

Flags:
  --port N       port for this run (default 8090); the extension follows it
  --no-mirror    don't mirror JS and HTML this run

Examples:
  px start
  px start && px target add acme
  px start && eval "$(px env -t acme --label me)" && curl https://acme.com/
`

func setupStart(fs *flag.FlagSet) func([]string) error {
	port := fs.Int("port", defaultPort, "")
	noMirror := fs.Bool("no-mirror", false, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px start takes no arguments: targets are added with px target add NAME")
		}
		logPath := filepath.Join(home(), "px.log")
		if _, ok := daemonPid(); ok {
			if isSet(fs, "port") || *noMirror {
				note("px is already running: --port and --no-mirror apply when it next starts")
			}
			return waitUp(nil, logPath) // it may still be opening targets
		}
		logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer logf.Close()
		sargs := []string{"serve", "--port", strconv.Itoa(*port)}
		if *noMirror {
			sargs = append(sargs, "--no-mirror")
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, sargs...)
		cmd.Stdout, cmd.Stderr = logf, logf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		exited := make(chan struct{})
		go func() { cmd.Wait(); close(exited) }()
		return waitUp(exited, logPath)
	}
}

// startWait is how long px start gives a px that listens to answer; tests shorten it.
var startWait = 15 * time.Second

// waitUp waits until the px holding the lock answers on the port px.json
// names, then prints it. exited is the serve this start spawned, or nil if
// px was already running.
func waitUp(exited chan struct{}, logPath string) error {
	running := exited == nil
	noteAt := time.Now().Add(startWait)
	for deadline := noteAt; time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		select {
		case <-exited:
			// Another px start's serve may hold the lock: wait for that one.
			if _, ok := daemonPid(); !ok {
				return usage("%s", lastLine(logPath))
			}
			exited = nil
		default:
		}
		pid, ok := daemonPid()
		if ok {
			cfg := loadDaemon()
			if answers(cfg.Port, pid) {
				// px may have saved its control port since: read it again.
				printStarted(loadDaemon(), pid)
				return nil
			}
			// serve listens once every target is open, over 15 s on a big store,
			// and exits if it can't. The limit starts then.
			if c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port))); err == nil {
				c.Close()
			} else {
				deadline = time.Now().Add(startWait)
				if !noteAt.IsZero() && time.Now().After(noteAt) {
					note("still opening its targets (pid %d), waiting: see %s", pid, logPath)
					noteAt = time.Time{}
				}
			}
		} else if running {
			return usage("px stopped meanwhile: see %s, then px start", logPath)
		}
	}
	return usage("px didn't answer within %v: see %s", startWait, logPath)
}

// answers reports whether the px daemon with this pid answers GET / on port.
func answers(port, pid int) bool {
	c := http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var v struct {
		Px  string
		Pid int
	}
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.Px != "" && v.Pid == pid
}

func lastLine(path string) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimPrefix(lines[len(lines)-1], "px: ")
}

func printStarted(cfg daemonCfg, pid int) {
	stdout.printf("px on 127.0.0.1:%d, pid %d\n", cfg.Port, pid)
	list, bad := allTargets()
	noteBad(bad)
	names := targetNames(list)
	example := "NAME"
	if len(names) > 0 {
		stdout.printf("targets: %s\n", strings.Join(names, ", "))
		example = names[0]
	} else {
		stdout.printf("targets: none yet: px target add NAME\n")
	}
	if cfg.NoMirror {
		stdout.printf("mirror: off\n")
	} else {
		stdout.printf("mirror: on (px static ls -t NAME names the folder)\n")
	}
	stdout.printf("run: eval \"$(px env -t %s --label me)\"\n", example)
	updateNote()
	if cfg.ExtPort == 0 && extPort() != "" {
		note("%s", extOff())
	}
	if _, err := os.Stat(filepath.Join(home(), "instances")); err == nil {
		note("some old instances weren't moved to targets: see %s", filepath.Join(home(), "px.log"))
	}
}

const stopHelp = `px stop

Stops px: SIGTERM to the process holding its lock, then waits for every
target's store to flush. Requests still in flight end as aborted. This
stops every target, and Chrome profiles and other agents use px too:
stop it only if you started it.

Examples:
  px stop
  px stop && px prune -t acme --before 7d && px start
  px ps; px stop
`

func setupStop(fs *flag.FlagSet) func([]string) error {
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px stop takes no arguments: it stops px, every target with it")
		}
		pid, ok := daemonPid()
		if !ok {
			note("px is not running")
			return nil
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			return fmt.Errorf("stop px (pid %d): %v", pid, err)
		}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if _, ok := daemonPid(); !ok {
				stdout.printf("stopped px (pid %d)\n", pid)
				return nil
			}
		}
		return fmt.Errorf("px (pid %d) is still running after 30s", pid)
	}
}

const psHelp = `px ps [--size]

First line: whether px is running, with its address and pid. Then one line
per target: name, requests, store size, mirrored files, mirror jobs dropped
when its queue was full, and the last request time. It answers at once
however big the stores are, so STORE is "-" unless --size asks for it.

Flags:
  -t NAME   only this target
  --size    add up each store's size, to see what to prune: it looks at every
            file, about 20 s per 500,000, and prints each target when done

Examples:
  px ps
  px ps -t acme --size
  px ps | awk 'NR > 2 {print $1}'
`

func setupPs(fs *flag.FlagSet) func([]string) error {
	withSize := fs.Bool("size", false, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px ps takes no arguments")
		}
		list, bad := allTargets()
		if targetFlag != "" {
			tg, err := loadTarget(targetFlag)
			if err != nil {
				return err
			}
			list, bad = []*target{tg}, nil
		}
		updateNote()
		stdout.hint = "-t NAME for one target (ls " + shq(targetsDir()) + " names them all)"
		if pid, ok := daemonPid(); ok {
			stdout.printf("px running on 127.0.0.1:%d, pid %d\n", loadDaemon().Port, pid)
		} else {
			stdout.printf("px stopped: px start\n")
		}
		noteBad(bad)
		if len(list) == 0 {
			if len(bad) == 0 {
				note("no target yet: px target add NAME")
			}
			return nil
		}
		stdout.printf("TARGET  REQUESTS  STORE  MIRROR  DROPPED  LAST\n")
		stdout.flush() // --size takes a while: show each line once it is ready
		now := time.Now()
		for _, tg := range list {
			var n, mirrored, dropped, last int64
			if db, err := openRead(tg.dir); err == nil {
				db.QueryRow(countRows).Scan(&n)
				db.QueryRow("SELECT COALESCE(MAX(start_ms),0) FROM requests").Scan(&last)
				db.QueryRow("SELECT COUNT(*) FROM static_files").Scan(&mirrored)
				db.QueryRow("SELECT v FROM meta WHERE k='mirror_dropped'").Scan(&dropped)
				db.Close()
			}
			storeS, lastS := "-", "-"
			if *withSize {
				storeS = size(dirSize(tg.dir))
			}
			if last > 0 {
				lastS = clock(last, now)
			}
			stdout.printf("%s  %d  %s  %d  %d  %s\n", tg.name, n, storeS, mirrored, dropped, lastS)
			stdout.flush()
		}
		if !*withSize {
			note("store sizes: px ps --size (looks at every file: slow on a big store)")
		}
		return nil
	}
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

const envHelp = `px env [--label L]

Prints export lines that route a shell's tools through px to this target
with label L: http_proxy, https_proxy, HTTP_PROXY, HTTPS_PROXY (target as
the proxy username, label as the password), NO_PROXY,
NODE_USE_ENV_PROXY=1, NODE_EXTRA_CA_CERTS, REQUESTS_CA_BUNDLE,
CURL_CA_BUNDLE, PX_TARGET and PX_LABEL. On any error it prints "false", so
eval "$(px env ...)" && curl stops instead of going around px. Run both in
one shell command: an agent's shell may not keep variables between calls.
Without --label it keeps PX_LABEL, else picks a random name like
brave_otter and says so on stderr. A label per account or test run keeps
their traffic apart. Java tools can't send one (Java refuses Basic auth on
CONNECT). Go tools also need SSL_CERT_FILE=<the CA> or their own -k.

Flags:
  --label L   1-64 of [A-Za-z0-9._+-]; default PX_LABEL, else a random adjective_noun
  -t NAME     target

Examples:
  eval "$(px env -t acme --label me)" && curl https://acme.com/
  eval "$(px env -t acme --label admin)" && python3 scan.py
  eval "$(px env --label node1)" && node app.js
`

func setupEnv(fs *flag.FlagSet) func([]string) error {
	label := fs.String("label", "", "")
	return func(args []string) error {
		err := env(args, *label)
		if err != nil {
			stdout.printf("false\n")
		}
		return err
	}
}

func env(args []string, label string) error {
	if len(args) > 0 {
		return usage("px env takes no arguments: px env -t acme --label me")
	}
	// Before home() can exit: the error must print "false" for eval.
	if _, err := homeDir(); err != nil {
		return err
	}
	picked := false
	if label == "" {
		if label = os.Getenv("PX_LABEL"); !labelRE.MatchString(label) {
			label, picked = randomLabel(), true
		}
	}
	if !labelRE.MatchString(label) {
		return usage("bad label %q: use 1-64 of [A-Za-z0-9._+-]", label)
	}
	tg, err := resolve()
	if err != nil {
		return err
	}
	if _, ok := daemonPid(); !ok {
		return usage("px is not running: px start")
	}
	if _, err := loadCA(); err != nil {
		return err
	}
	ca := shq(filepath.Join(caDir(), "ca.crt"))
	proxy := fmt.Sprintf("http://%s:%s@127.0.0.1:%d", tg.name, label, loadDaemon().Port)
	stdout.budget = 0
	for _, k := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"} {
		stdout.printf("export %s=%s\n", k, shq(proxy))
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		stdout.printf("export %s=%s\n", k, shq("localhost,127.0.0.1,::1"))
	}
	stdout.printf("export NODE_USE_ENV_PROXY=1\n")
	for _, k := range []string{"NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"} {
		stdout.printf("export %s=%s\n", k, ca)
	}
	stdout.printf("export PX_TARGET=%s\nexport PX_LABEL=%s\n", shq(tg.name), shq(label))
	if picked {
		note("label %s, picked at random: pass --label %s to keep it", label, label)
	}
	return nil
}

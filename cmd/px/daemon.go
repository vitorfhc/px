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
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// home is PX_HOME, else ~/.px, created 0700 since it holds every cookie px sees.
func home() string {
	h := os.Getenv("PX_HOME")
	if h == "" {
		u, err := os.UserHomeDir()
		if err != nil {
			u = "."
		}
		h = filepath.Join(u, ".px")
	}
	os.MkdirAll(h, 0700)
	return h
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type instCfg struct {
	Port     int    `json:"port"`
	Mirror   string `json:"mirror,omitempty"`
	NoMirror bool   `json:"no_mirror,omitempty"` // the last run's --no-mirror
}

type instance struct {
	name, dir string
	cfg       instCfg
}

func instDir(name string) string { return filepath.Join(home(), "instances", name) }

func checkName(name string) error {
	if !nameRE.MatchString(name) || name == "." || name == ".." {
		return usage("bad instance name %q: use [A-Za-z0-9._-]+", name)
	}
	return nil
}

func loadInstance(name string) (*instance, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	in := &instance{name: name, dir: instDir(name)}
	b, err := os.ReadFile(filepath.Join(in.dir, "instance.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, usage("no instance %s: px start %s", name, name)
	}
	if err != nil {
		return nil, err
	}
	return in, json.Unmarshal(b, &in.cfg)
}

func (in *instance) save() error {
	b, _ := json.MarshalIndent(in.cfg, "", "  ")
	return writeFile(filepath.Join(in.dir, "instance.json"), append(b, '\n'), 0600)
}

func (in *instance) mirrorDir() string {
	if in.cfg.Mirror != "" {
		return in.cfg.Mirror
	}
	return filepath.Join(in.dir, "static")
}

// pid returns the daemon's pid when one holds the instance's lock. px prune
// holds it with the file emptied, which reads as not running.
func (in *instance) pid() (int, bool) {
	f, err := os.Open(filepath.Join(in.dir, "lock"))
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

func listInstances() []*instance {
	entries, _ := os.ReadDir(filepath.Join(home(), "instances"))
	var list []*instance
	for _, e := range entries {
		if in, err := loadInstance(e.Name()); err == nil {
			list = append(list, in)
		}
	}
	return list
}

// resolve picks the instance: -i, else PX_INSTANCE, else the only one running.
// It says which on stderr.
func resolve() (*instance, error) {
	name := instFlag
	if name == "" {
		name = os.Getenv("PX_INSTANCE")
	}
	if name == "" {
		var up, all []string
		for _, in := range listInstances() {
			all = append(all, in.name)
			if _, ok := in.pid(); ok {
				up = append(up, in.name)
			}
		}
		switch {
		case len(up) == 1:
			name = up[0]
		case len(up) > 1:
			return nil, usage("several instances are running (%s): add -i NAME", strings.Join(up, ", "))
		case len(all) > 0:
			return nil, usage("no instance is running (stopped: %s): add -i NAME, or px start NAME", strings.Join(all, ", "))
		default:
			return nil, usage("no instance yet: px start NAME")
		}
	}
	in, err := loadInstance(name)
	if err != nil {
		return nil, err
	}
	note("instance %s", in.name)
	return in, nil
}

const serveHelp = `px serve NAME [--port N] [--no-mirror] [--mirror DIR]

Runs instance NAME in the foreground (for launchd, tmux or tests): creates it
if new, takes its lock (exit 2 if another process holds it), stores leftover
streams from a crash, then listens on 127.0.0.1. Logs go to stderr.

Flags:
  --port N       port (default: the saved one, else the first free from 8090)
  --no-mirror    don't mirror JS and HTML this run
  --mirror DIR   keep the mirror in DIR (saved) instead of the instance folder
  -i NAME        the same as NAME

Examples:
  px serve acme
  px serve acme --port 8091 --no-mirror
  PX_HOME=/tmp/pxh px serve test --port 0
`

func setupServe(fs *flag.FlagSet) func([]string) error {
	port := fs.Int("port", 0, "")
	noMirror := fs.Bool("no-mirror", false, "")
	mirror := fs.String("mirror", "", "")
	return func(args []string) error {
		name, err := nameArg(args, "serve")
		if err != nil {
			return err
		}
		portSet := isSet(fs, "port")
		return serve(name, *port, portSet, *noMirror, *mirror)
	}
}

// nameArg reads NAME from the arguments or -i.
func nameArg(args []string, cmd string) (string, error) {
	if len(args) == 1 {
		return args[0], checkName(args[0])
	}
	if len(args) == 0 && instFlag != "" {
		return instFlag, checkName(instFlag)
	}
	return "", usage("px %s takes one instance name: px %s acme", cmd, cmd)
}

// takenPorts lists ports saved by other instances.
func takenPorts(self string) map[int]bool {
	m := map[int]bool{}
	for _, in := range listInstances() {
		if in.name != self {
			m[in.cfg.Port] = true
		}
	}
	return m
}

// listen binds the port: --port, else the saved one, else the first from 8090
// that binds and isn't saved by another instance. A saved port that won't
// bind is an error: another port could send one target's traffic to another.
func listen(in *instance, port int, portSet bool) (net.Listener, error) {
	taken := takenPorts(in.name)
	if !portSet && in.cfg.Port == 0 {
		for p := 8090; p < 65536; p++ {
			if taken[p] {
				continue
			}
			if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p))); err == nil {
				return ln, nil
			}
		}
		return nil, usage("no free port from 8090: px start %s --port N", in.name)
	}
	if !portSet {
		port = in.cfg.Port
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		free := port + 1
		for ; free < 65536; free++ {
			if l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(free))); err == nil && !taken[free] {
				l.Close()
				break
			}
		}
		return nil, usage("port %d is in use: px start %s --port %d", port, in.name, free)
	}
	return ln, nil
}

func serve(name string, port int, portSet, noMirror bool, mirrorDir string) error {
	in := &instance{name: name, dir: instDir(name)}
	if old, err := loadInstance(name); err == nil {
		in = old
	}
	for _, d := range []string{"tmp", "bodies", "exports"} {
		if err := os.MkdirAll(filepath.Join(in.dir, d), 0700); err != nil {
			return err
		}
	}
	lf, err := os.OpenFile(filepath.Join(in.dir, "lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer lf.Close() // also keeps the lock's file from being collected
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if pid, ok := in.pid(); ok {
			return usage("instance %s is already running (pid %d)", name, pid)
		}
		return usage("px prune is working on instance %s: start it when that ends", name)
	}
	lf.Truncate(0)
	lf.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	if mirrorDir != "" {
		if in.cfg.Mirror, err = filepath.Abs(mirrorDir); err != nil {
			return err
		}
	}
	ca, err := loadCA()
	if err != nil {
		return err
	}
	db, err := openWrite(in.dir)
	if err != nil {
		return err
	}
	if err := recoverStore(db, in.dir); err != nil {
		return err
	}
	ln, err := listen(in, port, portSet)
	if err != nil {
		return err
	}
	in.cfg.Port, in.cfg.NoMirror = ln.Addr().(*net.TCPAddr).Port, noMirror
	if err := in.save(); err != nil {
		return err
	}
	w, err := newWriter(db)
	if err != nil {
		return err
	}
	var m *mirror
	if !noMirror {
		if m, err = startMirror(in, w, db); err != nil {
			return err
		}
	}
	p := newProxy(name, in.cfg.Port, in.dir, ca, w, m)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	p.serve(ln)
	log.Printf("px %s: instance %s on 127.0.0.1:%d, pid %d", version, name, in.cfg.Port, os.Getpid())
	s := <-sig
	log.Printf("%v: stopping", s)
	p.stop()
	if m != nil {
		m.stop()
	}
	w.close()
	db.Close()
	log.Printf("stopped")
	return nil
}

const startHelp = `px start NAME [--port N] [--no-mirror] [--mirror DIR]

Creates instance NAME if it is new, runs px serve detached (logging to
px.log), waits until it listens, and prints its name, address, pid, mirror
folder and the px env line to run. If it already runs, prints the same.
A saved port that is in use is an error (exit 2), never a silent change.

Flags:
  --port N       port (default: the saved one, else the first free from 8090)
  --no-mirror    don't mirror JS and HTML this run
  --mirror DIR   keep the mirror in DIR (saved) instead of the instance folder
  -i NAME        the same as NAME

Examples:
  px start acme
  px start acme --port 8091
  px start acme && eval "$(px env -i acme --label me)" && curl https://acme.com/
`

func setupStart(fs *flag.FlagSet) func([]string) error {
	port := fs.Int("port", 0, "")
	noMirror := fs.Bool("no-mirror", false, "")
	mirror := fs.String("mirror", "", "")
	return func(args []string) error {
		name, err := nameArg(args, "start")
		if err != nil {
			return err
		}
		in := &instance{name: name, dir: instDir(name)}
		if old, err := loadInstance(name); err == nil {
			in = old
		}
		if pid, ok := in.pid(); ok {
			if isSet(fs, "port") || *noMirror || *mirror != "" {
				note("instance %s is already running: --port, --no-mirror and --mirror apply when it next starts", name)
			}
			printStarted(in, pid)
			return nil
		}
		if err := os.MkdirAll(in.dir, 0700); err != nil {
			return err
		}
		logPath := filepath.Join(in.dir, "px.log")
		logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer logf.Close()
		sargs := []string{"serve", name}
		if isSet(fs, "port") {
			sargs = append(sargs, "--port", strconv.Itoa(*port))
		}
		if *noMirror {
			sargs = append(sargs, "--no-mirror")
		}
		if *mirror != "" {
			abs, err := filepath.Abs(*mirror)
			if err != nil {
				return err
			}
			sargs = append(sargs, "--mirror", abs)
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
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			select {
			case <-exited:
				// Another px start's serve may hold the lock: wait for that one.
				if _, ok := in.pid(); !ok {
					return usage("%s", lastLine(logPath))
				}
				exited = nil
			default:
			}
			now, err := loadInstance(name)
			if err != nil {
				continue
			}
			if pid, ok := now.pid(); ok && answers(name, now.cfg.Port) {
				printStarted(now, pid)
				return nil
			}
		}
		return usage("instance %s didn't listen within 15s: see %s", name, logPath)
	}
}

// answers reports whether px instance name answers GET / on port.
func answers(name string, port int) bool {
	c := http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var v struct{ Instance string }
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.Instance == name
}

func lastLine(path string) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimPrefix(lines[len(lines)-1], "px: ")
}

func printStarted(in *instance, pid int) {
	stdout.printf("instance %s on 127.0.0.1:%d, pid %d\n", in.name, in.cfg.Port, pid)
	if in.cfg.NoMirror {
		stdout.printf("mirror: off\n")
	} else {
		stdout.printf("mirror: %s\n", in.mirrorDir())
	}
	stdout.printf("run: eval \"$(px env -i %s --label me)\"\n", in.name)
}

const stopHelp = `px stop NAME

Stops instance NAME: SIGTERM to the process holding its lock, then waits
for the store to flush. Requests still in flight end as aborted. Chrome
profiles and other agents share an instance: stop only one you started.

Flags:
  -i NAME   the same as NAME

Examples:
  px stop acme
  px stop acme && px prune -i acme --before 7d && px start acme
  px ps; px stop acme
`

func setupStop(fs *flag.FlagSet) func([]string) error {
	return func(args []string) error {
		name, err := nameArg(args, "stop")
		if err != nil {
			return err
		}
		in, err := loadInstance(name)
		if err != nil {
			return err
		}
		pid, ok := in.pid()
		if !ok {
			note("instance %s is not running", name)
			return nil
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			return fmt.Errorf("stop %s (pid %d): %v", name, pid, err)
		}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if _, ok := in.pid(); !ok {
				stdout.printf("stopped %s (pid %d)\n", name, pid)
				return nil
			}
		}
		return fmt.Errorf("instance %s (pid %d) is still running after 30s", name, pid)
	}
}

const psHelp = `px ps

One line per instance: name, state (running if a process holds its lock),
port, pid, requests, store size, mirrored files, mirror jobs dropped when
its queue was full, and the last request time.

Flags:
  -i NAME   only this instance

Examples:
  px ps
  px ps -i acme
  px ps | awk '$2 == "running" {print $1}'
`

func setupPs(fs *flag.FlagSet) func([]string) error {
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px ps takes no arguments")
		}
		list := listInstances()
		if instFlag != "" {
			in, err := loadInstance(instFlag)
			if err != nil {
				return err
			}
			list = []*instance{in}
		}
		if len(list) == 0 {
			note("no instance yet: px start NAME")
			return nil
		}
		stdout.budget = 0
		stdout.printf("NAME  STATE  PORT  PID  REQUESTS  STORE  MIRROR  DROPPED  LAST\n")
		now := time.Now()
		for _, in := range list {
			state, pidS := "stopped", "-"
			if pid, ok := in.pid(); ok {
				state, pidS = "running", strconv.Itoa(pid)
			}
			var n, mirrored, dropped, last int64
			if db, err := openRead(in.dir); err == nil {
				db.QueryRow("SELECT COUNT(*), COALESCE(MAX(start_ms),0) FROM requests").Scan(&n, &last)
				db.QueryRow("SELECT COUNT(*) FROM static_files").Scan(&mirrored)
				db.QueryRow("SELECT v FROM meta WHERE k='mirror_dropped'").Scan(&dropped)
				db.Close()
			}
			lastS := "-"
			if last > 0 {
				lastS = clock(last, now)
			}
			stdout.printf("%s  %s  %d  %s  %d  %s  %d  %d  %s\n", in.name, state, in.cfg.Port, pidS, n, size(dirSize(in.dir)), mirrored, dropped, lastS)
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

Prints export lines that route a shell's tools through this instance with
label L: http_proxy, https_proxy, HTTP_PROXY, HTTPS_PROXY (label as the
proxy username), NO_PROXY, NODE_USE_ENV_PROXY=1, NODE_EXTRA_CA_CERTS,
REQUESTS_CA_BUNDLE, CURL_CA_BUNDLE, PX_INSTANCE and PX_LABEL. On any error it
prints "false", so eval "$(px env ...)" && curl stops instead of going
around px. Run both in one shell command: an agent's shell may not keep
variables between calls.
Without --label it keeps PX_LABEL, else picks a random name like brave_otter
and says so on stderr. Pass the same --label every time to keep your
requests under one label.
Java tools can't be labeled (Java refuses Basic auth on CONNECT). Go tools
also need SSL_CERT_FILE=<the CA> or their own -k.

Flags:
  --label L   1-64 of [A-Za-z0-9._+-]; default PX_LABEL, else a random adjective_noun
  -i NAME     instance

Examples:
  eval "$(px env --label me)" && curl https://acme.com/
  eval "$(px env -i acme --label scanner)" && python3 scan.py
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
		return usage("px env takes no arguments: px env --label me")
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
	in, err := resolve()
	if err != nil {
		return err
	}
	if _, ok := in.pid(); !ok {
		return usage("instance %s is not running: px start %s", in.name, in.name)
	}
	if _, err := loadCA(); err != nil {
		return err
	}
	ca := shq(filepath.Join(caDir(), "ca.crt"))
	proxy := fmt.Sprintf("http://%s:px@127.0.0.1:%d", label, in.cfg.Port)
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
	stdout.printf("export PX_INSTANCE=%s\nexport PX_LABEL=%s\n", shq(in.name), shq(label))
	if picked {
		note("label %s, picked at random: pass --label %s to keep it", label, label)
	}
	return nil
}

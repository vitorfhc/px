package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A target is one folder under ~/.px/targets: its store, body files and
// mirror. Clients name it as the proxy username, with their label as the
// password.

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func checkName(name string) error {
	if !nameRE.MatchString(name) || name == "." || name == ".." {
		return usage("bad target name %q: use 1-64 of [A-Za-z0-9._-]", name)
	}
	return nil
}

type targetCfg struct {
	Mirror string `json:"mirror,omitempty"`
}

type target struct {
	name, dir string
	cfg       targetCfg

	// Set while the daemon has the target open.
	db *sql.DB
	w  *writer
	m  *mirror
}

func targetsDir() string           { return filepath.Join(home(), "targets") }
func targetDir(name string) string { return filepath.Join(targetsDir(), name) }

var errNoTarget = errors.New("no such target")

// noTarget is errNoTarget as the CLI reports it.
type noTarget struct{ exitError }

func (e *noTarget) Is(err error) bool { return err == errNoTarget }
func (e *noTarget) Unwrap() error     { return &e.exitError } // exits 2

// diskName returns the folder under targets/ whose name is name but for
// case, or "". macOS folders ignore case, so Acme would open acme's store a
// second time: px takes names that differ only in case as one name, on
// every system.
func diskName(name string) string {
	entries, _ := os.ReadDir(targetsDir())
	found := ""
	for _, e := range entries {
		if e.Name() == name {
			return name
		}
		if found == "" && e.IsDir() && strings.EqualFold(e.Name(), name) {
			found = e.Name()
		}
	}
	return found
}

func loadTarget(name string) (*target, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	if d := diskName(name); d != name {
		msg := "no target " + name + ": px target add " + name
		if d != "" {
			msg = "no target " + name + ", but " + d + ": names differ in case only, so use -t " + d
		}
		return nil, &noTarget{exitError{2, msg}}
	}
	return readTarget(name)
}

// readTarget reads target.json of a folder known to exist.
func readTarget(name string) (*target, error) {
	tg := &target{name: name, dir: targetDir(name)}
	b, err := os.ReadFile(filepath.Join(tg.dir, "target.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, &noTarget{exitError{2, "no target " + name + ": px target add " + name}}
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &tg.cfg); err != nil {
		return nil, fmt.Errorf("target %s: %s: %v", name, filepath.Join(tg.dir, "target.json"), err)
	}
	return tg, nil
}

func (tg *target) save() error {
	b, _ := json.MarshalIndent(tg.cfg, "", "  ")
	return writeFile(filepath.Join(tg.dir, "target.json"), append(b, '\n'), 0600)
}

func (tg *target) mirrorDir() string {
	if tg.cfg.Mirror != "" {
		return tg.cfg.Mirror
	}
	return filepath.Join(tg.dir, "static")
}

func (tg *target) tmp(id int64, ext string) string {
	return filepath.Join(tg.dir, "tmp", strconv.FormatInt(id, 10)+ext)
}

// listTargets returns every target it can read, by name.
func listTargets() []*target {
	list, _ := allTargets()
	return list
}

// badTarget is a target whose target.json can't be read.
type badTarget struct {
	name string
	err  error
}

// allTargets returns every target, by name, those it can't read apart.
func allTargets() (list []*target, bad []badTarget) {
	entries, _ := os.ReadDir(targetsDir())
	for _, e := range entries {
		if checkName(e.Name()) != nil {
			continue
		}
		tg, err := readTarget(e.Name())
		switch {
		case err == nil:
			list = append(list, tg)
		// A folder without the file, or a file such as .DS_Store, is no target.
		case !errors.Is(err, errNoTarget) && !errors.Is(err, syscall.ENOTDIR):
			bad = append(bad, badTarget{e.Name(), err})
		}
	}
	return list, bad
}

// noteBad says on stderr which targets a list leaves out.
func noteBad(bad []badTarget) {
	for _, b := range bad {
		note("left out until it is fixed ({} gives the defaults): %v", b.err)
	}
}

func targetNames(list []*target) []string {
	var names []string
	for _, tg := range list {
		names = append(names, tg.name)
	}
	return names
}

// registry holds the targets the daemon has open. A target added while it
// runs opens at its first request; a name with no folder isn't remembered,
// so px target add takes effect without a restart.
type registry struct {
	noMirror bool

	mu     sync.Mutex
	open   map[string]*opening
	closed bool
}

type opening struct {
	ready chan struct{}
	tg    *target
	err   error
	retry time.Time // a failed open is tried again from then
}

// openRetry is how long a target that failed to open answers with that error
// before px tries again, so a burst of requests doesn't reopen it each time.
const openRetry = 3 * time.Second

// stale reports a failed open that is due another try.
func (o *opening) stale() bool {
	select {
	case <-o.ready:
		return o.err != nil && time.Now().After(o.retry)
	default:
		return false
	}
}

func newRegistry(noMirror bool) *registry {
	return &registry{noMirror: noMirror, open: map[string]*opening{}}
}

// get returns the open target, opening it first if need be. It returns
// errNoTarget for a name with no target folder.
func (rg *registry) get(name string) (*target, error) {
	if checkName(name) != nil {
		return nil, errNoTarget
	}
	rg.mu.Lock()
	if rg.closed {
		rg.mu.Unlock()
		return nil, errors.New("px is stopping")
	}
	o := rg.open[name]
	if o != nil && !o.stale() {
		rg.mu.Unlock()
		<-o.ready
		return o.tg, o.err
	}
	o = &opening{ready: make(chan struct{})}
	rg.open[name] = o
	rg.mu.Unlock()
	o.tg, o.err = rg.openTarget(name)
	if errors.Is(o.err, errNoTarget) {
		rg.mu.Lock()
		delete(rg.open, name)
		rg.mu.Unlock()
	}
	o.retry = time.Now().Add(openRetry)
	close(o.ready)
	return o.tg, o.err
}

// openTarget opens the store, stores leftovers from a crash, and starts the
// mirror.
func (rg *registry) openTarget(name string) (*target, error) {
	tg, err := loadTarget(name)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"tmp", "bodies", "exports"} {
		if err := os.MkdirAll(filepath.Join(tg.dir, d), 0700); err != nil {
			return nil, err
		}
	}
	db, err := openWrite(tg.dir)
	if err != nil {
		return nil, err
	}
	if err := recoverStore(db, tg.dir); err != nil {
		db.Close()
		return nil, err
	}
	w, err := newWriter(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	var m *mirror
	if !rg.noMirror {
		if m, err = startMirror(tg, w, db); err != nil {
			w.close()
			db.Close()
			return nil, err
		}
	}
	tg.db, tg.w, tg.m = db, w, m
	log.Printf("target %s open", name)
	return tg, nil
}

// closeAll commits what each target has queued and closes it. Targets
// opening meanwhile finish opening first.
func (rg *registry) closeAll() {
	rg.mu.Lock()
	rg.closed = true
	list := make([]*opening, 0, len(rg.open))
	for _, o := range rg.open {
		list = append(list, o)
	}
	rg.mu.Unlock()
	for _, o := range list {
		<-o.ready
		if o.tg != nil && o.tg.m != nil {
			o.tg.m.halt()
		}
	}
	for _, o := range list {
		if tg := o.tg; tg != nil {
			if tg.m != nil {
				tg.m.stop()
			}
			tg.w.close()
			tg.db.Close()
		}
	}
}

const targetHelp = `px target add NAME [--mirror DIR]

Adds target NAME: a folder with its own store, body files and JS/HTML
mirror. Clients send NAME as the proxy username and their label as the
password, so labels tell browsers, accounts or test runs apart within it:
curl -x http://NAME:LABEL@127.0.0.1:8090. A running px takes a new target
at its first request, without a restart. On a target that exists, --mirror
applies when px next starts. px ps lists the targets.

Flags:
  --mirror DIR   keep the mirror in DIR (saved) instead of the target folder
  -t NAME        the same as NAME

Examples:
  px target add acme
  px target add acme --mirror ~/work/acme/static
  px target add acme && eval "$(px env -t acme --label me)" && curl https://acme.com/
`

func setupTarget(fs *flag.FlagSet) func([]string) error {
	mirror := fs.String("mirror", "", "")
	return func(args []string) error {
		if len(args) == 0 || args[0] != "add" {
			return usage("px target add NAME: px target --help")
		}
		name, err := nameArg(args[1:], "target add")
		if err != nil {
			return err
		}
		if d := diskName(name); d != "" && d != name {
			return usage("target %s exists, and names differ in case only: use %s", d, d)
		}
		tg, err := loadTarget(name)
		isNew := errors.Is(err, errNoTarget)
		if isNew {
			tg = &target{name: name, dir: targetDir(name)}
		} else if err != nil {
			return err
		}
		if *mirror != "" {
			if tg.cfg.Mirror, err = filepath.Abs(*mirror); err != nil {
				return err
			}
		}
		if isNew {
			if err := os.MkdirAll(tg.dir, 0700); err != nil {
				return err
			}
			// The store exists from the start, so px ls works before any traffic.
			db, err := openWrite(tg.dir)
			if err != nil {
				return err
			}
			db.Close()
		}
		if isNew || *mirror != "" {
			if err := tg.save(); err != nil {
				return err
			}
		}
		switch {
		case isNew:
			stdout.printf("added target %s: %s\n", name, tg.dir)
		case *mirror != "":
			stdout.printf("target %s: mirror in %s from px's next start\n", name, tg.cfg.Mirror)
		default:
			stdout.printf("target %s exists: %s\n", name, tg.dir)
		}
		stdout.printf("run: eval \"$(px env -t %s --label me)\"\n", name)
		return nil
	}
}

// nameArg reads NAME from the arguments or -t.
func nameArg(args []string, cmd string) (string, error) {
	if len(args) == 1 {
		return args[0], checkName(args[0])
	}
	if len(args) == 0 && targetFlag != "" {
		return targetFlag, checkName(targetFlag)
	}
	return "", usage("px %s takes one target name: px %s acme", cmd, cmd)
}

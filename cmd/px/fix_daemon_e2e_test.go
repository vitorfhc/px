//go:build e2e

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// pxEnv runs px in dir with the test's environment less PX_*, proxies and
// unset, plus set.
func pxEnv(t *testing.T, dir string, unset []string, set []string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(pxBin, args...)
	cmd.Dir = dir
	for _, e := range (&pxi{}).env() {
		k, _, _ := strings.Cut(e, "=")
		drop := k == "PX_HOME"
		for _, u := range unset {
			drop = drop || k == u
		}
		if !drop {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, set...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// A relative PX_HOME is px's folder under the current one; with no PX_HOME
// and no HOME px exits 2 instead of using the current folder.
func TestRelativeHome(t *testing.T) {
	dir := t.TempDir()
	if out, errs, code := pxEnv(t, dir, nil, []string{"PX_HOME=work/px"}, "target", "add", "r"); code != 0 || !strings.Contains(out, filepath.Join(dir, "work", "px", "targets", "r")) {
		t.Fatalf("target add with a relative PX_HOME: exit %d\n%s%s", code, out, errs)
	}
	p := &pxi{t: t, home: filepath.Join(dir, "work", "px"), name: "r", port: freePort(t)}
	p.serve("--no-mirror")
	s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	resp, err := p.client("me", true).Get(s.URL + "/rel")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	p.lastID()
	if out, errs, code := pxEnv(t, dir, nil, []string{"PX_HOME=./work/px"}, "ls", "-t", "r"); code != 0 || !strings.Contains(out, "/rel") {
		t.Errorf("ls with a relative PX_HOME: exit %d\n%s%s", code, out, errs)
	}

	for _, args := range [][]string{{"target", "add", "h"}, {"ps"}} {
		if out, errs, code := pxEnv(t, dir, []string{"HOME"}, nil, args...); code != 2 || !strings.Contains(errs, "set HOME, or PX_HOME") {
			t.Errorf("px %v with no HOME: exit %d\n%s%s", args, code, out, errs)
		}
	}
	// eval "$(px env)" && curl must stop: px env prints false.
	if out, errs, code := pxEnv(t, dir, []string{"HOME"}, nil, "env", "--label", "me", "-t", "r"); code != 2 || out != "false\n" {
		t.Errorf("px env with no HOME: exit %d stdout %q\n%s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, ".px")); !os.IsNotExist(err) {
		t.Errorf("px made .px in the current folder: %v", err)
	}
}

// Old instances that can't move stay with a fix that works, the others still
// move, and files such as .DS_Store are no instance.
func TestMigrateLeavesCollisions(t *testing.T) {
	p := &pxi{t: t, home: newHome(t), name: "acme", port: freePort(t)}
	p.pxOK("target", "add", "acme")
	inst := filepath.Join(p.home, "instances")
	names := []string{"acme", "good"}
	if runtime.GOOS == "linux" { // folders that differ only in case
		names = append(names, "Zed", "zed")
	}
	for _, n := range names {
		os.MkdirAll(filepath.Join(inst, n), 0700)
		os.WriteFile(filepath.Join(inst, n, "instance.json"), []byte(`{"port": 8091}`), 0600)
	}
	os.WriteFile(filepath.Join(inst, ".DS_Store"), []byte("Bud1\x00"), 0600)
	p.serve("--no-mirror")
	p.stop() // the log is whole once px exits
	log := p.log.String()
	if _, err := os.Stat(filepath.Join(p.home, "targets", "good", "target.json")); err != nil {
		t.Errorf("good wasn't moved: %v\n%s", err, log)
	}
	if strings.Contains(log, ".DS_Store") {
		t.Errorf(".DS_Store taken as an instance:\n%s", log)
	}
	fix := fmt.Sprintf("mv %s %s", filepath.Join(inst, "acme"), filepath.Join(inst, "acme-old"))
	if !strings.Contains(log, "left "+filepath.Join(inst, "acme")+": target acme exists") || !strings.Contains(log, fix) {
		t.Errorf("no fix for acme in the log:\n%s", log)
	}
	if runtime.GOOS == "linux" && !strings.Contains(log, fmt.Sprintf("mv %s %s", filepath.Join(inst, "zed"), filepath.Join(inst, "zed-old"))) {
		t.Errorf("no fix for zed in the log:\n%s", log)
	}

	// The fix the log gives works, and instances/ goes with its .DS_Store.
	os.Rename(filepath.Join(inst, "acme"), filepath.Join(inst, "acme-old"))
	os.Rename(filepath.Join(inst, "zed"), filepath.Join(inst, "zed-old"))
	p.serve("--no-mirror")
	if _, err := os.Stat(inst); !os.IsNotExist(err) {
		t.Errorf("instances/ is still there: %v\n%s", err, p.log)
	}
	ps := p.pxOK("ps")
	for _, n := range []string{"acme", "acme-old", "good"} {
		if !strings.Contains(ps, "\n"+n+"  ") {
			t.Errorf("px ps lacks %s:\n%s", n, ps)
		}
	}
	if runtime.GOOS == "linux" && (!strings.Contains(ps, "\nZed  ") || !strings.Contains(ps, "\nzed-old  ")) {
		t.Errorf("px ps lacks Zed or zed-old:\n%s", ps)
	}
}

// px ps keeps the stdout budget, and its cut says how to see one target.
func TestPsBudget(t *testing.T) {
	p := &pxi{t: t, home: newHome(t), name: "t", port: freePort(t)}
	p.pxOK("target", "add", "t")
	for i := 0; i < 200; i++ {
		d := filepath.Join(p.home, "targets", fmt.Sprintf("%03d-%s", i, strings.Repeat("x", 60)))
		os.MkdirAll(d, 0700)
		os.WriteFile(filepath.Join(d, "target.json"), []byte("{}\n"), 0600)
	}
	out, errs, code := p.px("ps")
	if code != 0 || utf8.RuneCountInString(out) > budget || !strings.Contains(errs, "rerun with -t NAME for one target") {
		t.Errorf("px ps with 200 targets: exit %d, %d chars\n%s", code, utf8.RuneCountInString(out), errs)
	}
	if out := p.pxOK("ps", "-t", "t"); !strings.Contains(out, "\nt  ") {
		t.Errorf("px ps -t t:\n%s", out)
	}
}

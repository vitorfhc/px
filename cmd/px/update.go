package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

const updateHelp = `px update [--check]

Updates px to the latest release. How depends on how this px was installed:

  release binary   downloads px_OS_ARCH.tar.gz from the latest GitHub release,
                   checks it against checksums.txt, replaces this file
  go install       runs: go install github.com/vitorfhc/px/cmd/px@TAG
  a clone          runs git pull --ff-only in the clone it was built from,
                   then go install ./cmd/px there: you get that branch's head,
                   not the release tag. Needs a clean tree and a branch with
                   an upstream, else px refuses.

go install must write the px that is running, else px says so.
A running px keeps the old version until: px stop && px start

px ps and px start say once a day, on stderr, when a newer release exists; the
running px looks it up daily. PX_NO_UPDATE_CHECK=1 turns both off.

Flags:
  --check   print the current and latest version, change nothing; exit 10
            when an update exists, 0 when px is current

Examples:
  px update
  px update --check
  px update --check || px update
`

// installer is "release" in binaries built by the release workflow
// (-ldflags "-X main.installer=release").
var installer string

// releaseBase serves releases; tests point it elsewhere.
var releaseBase = "https://github.com/vitorfhc/px/releases"

type installKind int

const (
	installUnknown installKind = iota
	installRelease
	installGo
	installClone
)

// detectInstall tells how this binary was built from its build info.
func detectInstall(installer string, bi *debug.BuildInfo) installKind {
	if installer == "release" {
		return installRelease
	}
	if bi == nil {
		return installUnknown
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			return installClone
		}
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return installGo
	}
	return installUnknown
}

// semver reads vX.Y.Z (or X.Y.Z); pre-release suffixes are cut.
func semver(s string) (v [3]int, ok bool) {
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	p := strings.Split(s, ".")
	if len(p) != 3 {
		return v, false
	}
	for i := range p {
		n, err := strconv.Atoi(p[i])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// newer reports whether latest is a later release than current.
func newer(latest, current string) bool {
	a, ok1 := semver(latest)
	b, ok2 := semver(current)
	if !ok1 || !ok2 {
		return latest != current
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// viaPx reports whether this shell routes its tools through px (px env).
func viaPx() bool { return os.Getenv("PX_TARGET") != "" }

// httpc skips the proxy variables in a px env shell: they name px itself,
// whose CA Go does not trust everywhere and whose store should not record this.
var httpc = &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{
	Proxy: func(r *http.Request) (*url.URL, error) {
		if viaPx() {
			return nil, nil
		}
		return http.ProxyFromEnvironment(r)
	},
}}

func httpGet(url string) (io.ReadCloser, error) {
	resp, err := httpc.Get(url)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

// latestVersion reads the tag from the redirect of /releases/latest, which
// unlike the GitHub API has no anonymous rate limit.
func latestVersion() (string, error) {
	c := *httpc
	c.Timeout = 15 * time.Second // px update --check is a probe: don't hang on a bad network
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Get(releaseBase + "/latest")
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	i := strings.LastIndex(loc, "/tag/")
	if resp.StatusCode/100 != 3 || i < 0 {
		return "", fmt.Errorf("no latest release found at %s/latest", releaseBase)
	}
	tag := loc[i+len("/tag/"):]
	if _, ok := semver(tag); !ok { // it goes into URLs and a go install argument
		return "", fmt.Errorf("the latest release %q is not a version tag", tag)
	}
	return tag, nil
}

func setupUpdate(fset *flag.FlagSet) func([]string) error {
	check := fset.Bool("check", false, "")
	return func(args []string) error {
		if len(args) > 0 {
			return usage("px update takes no arguments: px update --help")
		}
		latest, err := latestVersion()
		if err != nil {
			return err
		}
		if !newer(latest, version) {
			fmt.Printf("px %s is up to date (latest release %s)\n", strings.TrimPrefix(version, "v"), strings.TrimPrefix(latest, "v"))
			return nil
		}
		fmt.Printf("px %s -> %s\n", strings.TrimPrefix(version, "v"), strings.TrimPrefix(latest, "v"))
		if *check {
			return &exitError{code: 10}
		}
		bi, _ := debug.ReadBuildInfo()
		switch detectInstall(installer, bi) {
		case installRelease:
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if exe, err = filepath.EvalSymlinks(exe); err != nil {
				return err
			}
			if err := replaceFromRelease(exe, latest); err != nil {
				return err
			}
		case installGo:
			if err := runShow("", "go", "install", "github.com/vitorfhc/px/cmd/px@"+latest); err != nil {
				return err
			}
			if err := checkInstalledHere(); err != nil {
				return err
			}
		case installClone:
			dir := cloneDir()
			if dir == "" {
				return usage("px was built from a clone that is gone or unknown: in your clone run  git pull && go install ./cmd/px")
			}
			if err := cloneReady(dir); err != nil {
				return err
			}
			if err := runShow(dir, "git", "pull", "--ff-only"); err != nil {
				return err
			}
			if err := runShow(dir, "go", "install", "./cmd/px"); err != nil {
				return err
			}
			if err := checkInstalledHere(); err != nil {
				return err
			}
		default:
			return usage("cannot tell how this px was installed: reinstall from %s/latest, or go install github.com/vitorfhc/px/cmd/px@latest", releaseBase)
		}
		note("updated to %s; a running px keeps the old version until: px stop && px start", latest)
		return nil
	}
}

// cloneDir is the checkout this binary was built from, or "".
func cloneDir() string {
	_, file, _, ok := runtime.Caller(0) // .../cmd/px/update.go, unless -trimpath
	if !ok {
		return ""
	}
	return cloneDirOf(file)
}

// cloneDirOf maps update.go's path to its px checkout, or "".
func cloneDirOf(file string) string {
	dir := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	if !filepath.IsAbs(dir) { // -trimpath leaves a module path, which means the cwd
		return ""
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return ""
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil || !strings.HasPrefix(string(mod), "module github.com/vitorfhc/px\n") {
		return ""
	}
	return dir
}

// cloneReady refuses a clone that a pull would disturb: edits, a detached
// HEAD, or a branch with no upstream.
func cloneReady(dir string) error {
	git := func(args ...string) (string, error) {
		c := exec.Command("git", args...)
		c.Dir = dir
		out, err := c.Output()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := git("status", "--porcelain"); err != nil || out != "" {
		return usage("the clone %s has uncommitted changes: commit or stash them, then px update", dir)
	}
	if _, err := git("symbolic-ref", "-q", "HEAD"); err != nil {
		return usage("the clone %s is on a detached HEAD: git switch main, then px update", dir)
	}
	if _, err := git("rev-parse", "--abbrev-ref", "@{upstream}"); err != nil {
		return usage("the current branch of %s has no upstream: git switch main, then px update", dir)
	}
	return nil
}

// checkInstalledHere fails when go install wrote a px other than this one.
func checkInstalledHere() error {
	out, err := exec.Command("go", "env", "GOBIN", "GOPATH").Output()
	if err != nil {
		return nil
	}
	f := strings.Split(string(out), "\n")
	dest := strings.TrimSpace(f[0])
	if dest == "" && len(f) > 1 {
		dest = filepath.Join(filepath.SplitList(strings.TrimSpace(f[1]))[0], "bin")
	}
	exe, err := os.Executable()
	if err != nil || dest == "" {
		return nil
	}
	dest = filepath.Join(dest, "px")
	a, err1 := filepath.EvalSymlinks(exe)
	b, err2 := filepath.EvalSymlinks(dest)
	if err1 != nil || err2 != nil || a == b {
		return nil
	}
	return fmt.Errorf("installed %s, but this px is %s: copy the new one over it or put %s first on PATH", b, a, filepath.Dir(b))
}

func runShow(dir, name string, args ...string) error {
	fmt.Fprintf(os.Stderr, "px: running %s %s\n", name, strings.Join(args, " "))
	c := exec.Command(name, args...)
	c.Dir = dir
	if viaPx() { // the proxy variables name px itself
		for _, e := range os.Environ() {
			if k, _, _ := strings.Cut(e, "="); !strings.HasSuffix(strings.ToLower(k), "_proxy") {
				c.Env = append(c.Env, e)
			}
		}
	}
	c.Stdout, c.Stderr = os.Stderr, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s %s: %v", name, args[0], err)
	}
	return nil
}

// replaceFromRelease downloads the tag's archive for this platform, checks
// its checksum, and swaps the new px over exe.
func replaceFromRelease(exe, tag string) error {
	asset := fmt.Sprintf("px_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	base := releaseBase + "/download/" + tag + "/"
	sums, err := httpGet(base + "checksums.txt")
	if err != nil {
		return err
	}
	want := ""
	sc := bufio.NewScanner(sums)
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset {
			want = f[0]
		}
	}
	sums.Close()
	if want == "" {
		return fmt.Errorf("checksums.txt of %s lists no %s", tag, asset)
	}
	body, err := httpGet(base + asset)
	if err != nil {
		return err
	}
	defer body.Close()
	// The new file sits beside exe so the rename stays on one filesystem.
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".px-update-*")
	if err != nil {
		return fmt.Errorf("cannot write next to %s (%v): rerun with permission to write there", exe, err)
	}
	defer os.Remove(tmp.Name())
	if err := extractPx(body, want, tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), exe)
}

// maxPx caps the px read from an archive, which is buffered before its checksum is known.
const maxPx = 256 << 20

// extractPx hashes the whole archive against wantSum and copies its px to w.
func extractPx(r io.Reader, wantSum string, w io.Writer) error {
	h := sha256.New()
	tr, err := gzip.NewReader(io.TeeReader(r, h))
	if err != nil {
		return err
	}
	t := tar.NewReader(tr)
	var found bytesBuf
	for {
		hd, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hd.Name == "px" || hd.Name == "./px" {
			if _, err := io.Copy(&found, io.LimitReader(t, maxPx+1)); err != nil {
				return err
			}
			if len(found) > maxPx {
				return fmt.Errorf("the archive's px is over %d MiB", maxPx>>20)
			}
		}
	}
	io.Copy(io.Discard, tr) // finish the hash past gzip's end
	if hex.EncodeToString(h.Sum(nil)) != wantSum {
		return fmt.Errorf("checksum mismatch: the download is not the release; nothing was changed")
	}
	if len(found) == 0 {
		return fmt.Errorf("the archive holds no px binary")
	}
	_, err = w.Write(found)
	return err
}

// bytesBuf buffers px in memory so nothing is written before the checksum passes.
type bytesBuf []byte

func (b *bytesBuf) Write(p []byte) (int, error) { *b = append(*b, p...); return len(p), nil }

// latestInfo is ~/.px/latest.json: what the daemon last learned about the
// newest release, and when px last told someone.
type latestInfo struct {
	Tag     string `json:"tag"`
	Checked int64  `json:"checked_ms"`
	Noted   string `json:"noted_tag"`
	NotedAt int64  `json:"noted_ms"`
}

const updateEvery = 24 * time.Hour

func latestPath() string { return filepath.Join(home(), "latest.json") }

func readLatest() (li latestInfo) {
	if b, err := os.ReadFile(latestPath()); err == nil {
		json.Unmarshal(b, &li)
	}
	return li
}

func (li latestInfo) save() {
	b, err := json.Marshal(li)
	if err != nil {
		return
	}
	// Rename, so a reader never sees half a file.
	tmp := latestPath() + fmt.Sprintf(".%d", os.Getpid())
	if os.WriteFile(tmp, b, 0600) != nil || os.Rename(tmp, latestPath()) != nil {
		os.Remove(tmp)
	}
}

// watchLatest runs in the daemon: it asks GitHub for the newest release
// when the cache is a day old, so no command an agent runs waits on the
// network. PX_NO_UPDATE_CHECK=1 turns it off.
func watchLatest() {
	if os.Getenv("PX_NO_UPDATE_CHECK") != "" {
		return
	}
	for {
		refreshLatest()
		time.Sleep(time.Hour)
	}
}

// refreshLatest looks up the newest release if the cache is a day old. It
// re-reads the cache after the lookup, so a note px ps made meanwhile stays.
func refreshLatest() {
	if time.Since(time.UnixMilli(readLatest().Checked)) < updateEvery {
		return
	}
	if tag, err := latestVersion(); err == nil {
		li := readLatest()
		li.Tag, li.Checked = tag, time.Now().UnixMilli()
		li.save()
	}
}

// updateNote tells, on stderr, that a newer release exists: at most once a
// day, and again for a newer one. It reads the daemon's cache and never
// touches the network.
func updateNote() {
	li := readLatest()
	if os.Getenv("PX_NO_UPDATE_CHECK") != "" || li.Tag == "" || !newer(li.Tag, version) {
		return
	}
	if li.Noted == li.Tag && time.Since(time.UnixMilli(li.NotedAt)) < updateEvery {
		return
	}
	note("%s is available (running %s): px update, then px stop && px start", strings.TrimPrefix(li.Tag, "v"), strings.TrimPrefix(version, "v"))
	li.Noted, li.NotedAt = li.Tag, time.Now().UnixMilli()
	li.save()
}

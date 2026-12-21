package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		latest, cur string
		want        bool
	}{{"v0.2.0", "0.1.0", true}, {"v0.1.0", "0.1.0", false}, {"v0.1.0", "0.1.1", false}, {"v1.0.0", "0.9.9", true}, {"v0.10.0", "0.9.0", true}} {
		if got := newer(c.latest, c.cur); got != c.want {
			t.Errorf("newer(%s, %s) = %v", c.latest, c.cur, got)
		}
	}
}

func TestDetectInstall(t *testing.T) {
	vcs := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abc"}}}
	goi := &debug.BuildInfo{Main: debug.Module{Version: "v0.2.0"}}
	dev := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}
	for _, c := range []struct {
		inst string
		bi   *debug.BuildInfo
		want installKind
	}{{"release", vcs, installRelease}, {"", vcs, installClone}, {"", goi, installGo}, {"", dev, installUnknown}, {"", nil, installUnknown}} {
		if got := detectInstall(c.inst, c.bi); got != c.want {
			t.Errorf("detectInstall(%q, %+v) = %v, want %v", c.inst, c.bi, got, c.want)
		}
	}
}

func TestExtractPx(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "px", Mode: 0755, Size: 3})
	tw.Write([]byte("bin"))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	var out bytes.Buffer
	if err := extractPx(bytes.NewReader(buf.Bytes()), hex.EncodeToString(sum[:]), &out); err != nil || out.String() != "bin" {
		t.Fatalf("extract: %v %q", err, out.String())
	}
	out.Reset()
	if err := extractPx(bytes.NewReader(buf.Bytes()), "00", &out); err == nil || out.Len() != 0 {
		t.Fatalf("bad checksum accepted: %v %q", err, out.String())
	}
}

func TestReplaceFromRelease(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "px", Mode: 0755, Size: 3})
	tw.Write([]byte("new"))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	asset := "px_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			http.Redirect(w, r, "/tag/v9.9.9", http.StatusFound)
		case "/download/v9.9.9/checksums.txt":
			fmt.Fprintf(w, "%x  %s\n", sum, asset)
		case "/download/v9.9.9/" + asset:
			w.Write(buf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := releaseBase
	releaseBase = srv.URL
	defer func() { releaseBase = old }()
	if v, err := latestVersion(); err != nil || v != "v9.9.9" {
		t.Fatalf("latest: %q %v", v, err)
	}
	exe := filepath.Join(t.TempDir(), "px")
	os.WriteFile(exe, []byte("old"), 0755)
	if err := replaceFromRelease(exe, "v9.9.9"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe holds %q", b)
	}
}

// releaseServer serves one release whose archive holds px = body and whose
// checksums.txt lists sumFor(archive); an empty sumName omits the entry.
func releaseServer(t *testing.T, body string, badSum bool, sumName string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "px", Mode: 0755, Size: int64(len(body))})
	tw.Write([]byte(body))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	if badSum {
		sum[0] ^= 1
	}
	asset := "px_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download/v9/checksums.txt":
			if sumName != "" {
				fmt.Fprintf(w, "%x  %s\n", sum, sumName)
			}
		case "/download/v9/" + asset:
			w.Write(buf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	old := releaseBase
	releaseBase = srv.URL
	t.Cleanup(func() { srv.Close(); releaseBase = old })
}

func TestReplaceFromReleaseFailures(t *testing.T) {
	asset := "px_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	for name, c := range map[string]struct {
		bad  bool
		sum  string
		want string
	}{"checksum mismatch": {true, asset, "checksum mismatch"}, "no checksum entry": {false, "other.tar.gz", "lists no"}} {
		releaseServer(t, "new", c.bad, c.sum)
		exe := filepath.Join(t.TempDir(), "px")
		os.WriteFile(exe, []byte("old"), 0755)
		err := replaceFromRelease(exe, "v9")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v", name, err)
		}
		if b, _ := os.ReadFile(exe); string(b) != "old" {
			t.Errorf("%s: exe holds %q, want it untouched", name, b)
		}
		if m, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".px-update-*")); len(m) != 0 {
			t.Errorf("%s: temp files left: %v", name, m)
		}
	}
}

func TestReplaceFromReleaseUnwritableDir(t *testing.T) {
	releaseServer(t, "new", false, "px_"+runtime.GOOS+"_"+runtime.GOARCH+".tar.gz")
	dir := t.TempDir()
	exe := filepath.Join(dir, "px")
	os.WriteFile(exe, []byte("old"), 0755)
	os.Chmod(dir, 0555)
	defer os.Chmod(dir, 0755)
	if f, err := os.CreateTemp(dir, "x"); err == nil { // running as root
		f.Close()
		t.Skip("directory is writable anyway")
	}
	if err := replaceFromRelease(exe, "v9"); err == nil || !strings.Contains(err.Error(), "cannot write next to") {
		t.Errorf("err = %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Errorf("exe holds %q", b)
	}
}

func TestCloneDirOf(t *testing.T) {
	if d := cloneDirOf("github.com/vitorfhc/px/cmd/px/update.go"); d != "" {
		t.Errorf("relative path gave %q", d)
	}
	root := t.TempDir()
	file := filepath.Join(root, "cmd", "px", "update.go")
	os.MkdirAll(filepath.Join(root, ".git"), 0755)
	os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/other\n"), 0644)
	if d := cloneDirOf(file); d != "" {
		t.Errorf("other module gave %q", d)
	}
	os.WriteFile(filepath.Join(root, "go.mod"), []byte("module github.com/vitorfhc/px\n\ngo 1.27\n"), 0644)
	if d := cloneDirOf(file); d != root {
		t.Errorf("px clone gave %q, want %q", d, root)
	}
}

func TestExtractPxCap(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	n := maxPx + 1
	tw.WriteHeader(&tar.Header{Name: "px", Mode: 0755, Size: int64(n)})
	tw.Write(make([]byte, n))
	tw.Close()
	gz.Close()
	if err := extractPx(&buf, "00", io.Discard); err == nil || !strings.Contains(err.Error(), "MiB") {
		t.Errorf("err = %v", err)
	}
}

func TestHTTPSkipsPxProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://acme:me@127.0.0.1:8090")
	t.Setenv("PX_TARGET", "acme")
	req, _ := http.NewRequest("GET", "https://github.com/", nil)
	if u, err := httpc.Transport.(*http.Transport).Proxy(req); u != nil || err != nil {
		t.Errorf("proxy %v %v in a px env shell", u, err)
	}
}

func TestUpdateNote(t *testing.T) {
	t.Setenv("PX_HOME", t.TempDir())
	t.Setenv("PX_NO_UPDATE_CHECK", "")
	capture := func() string {
		r, w, _ := os.Pipe()
		old := os.Stderr
		os.Stderr = w
		updateNote()
		w.Close()
		os.Stderr = old
		b, _ := io.ReadAll(r)
		return string(b)
	}
	if got := capture(); got != "" {
		t.Errorf("no cache, but noted: %q", got)
	}
	latestInfo{Tag: "v99.0.0", Checked: time.Now().UnixMilli()}.save()
	if got := capture(); !strings.Contains(got, "99.0.0 is available") {
		t.Errorf("first note: %q", got)
	}
	if got := capture(); got != "" {
		t.Errorf("repeated within a day: %q", got)
	}
	li := readLatest()
	li.NotedAt = time.Now().Add(-48 * time.Hour).UnixMilli()
	li.save()
	if got := capture(); got == "" {
		t.Error("not repeated after a day")
	}
	latestInfo{Tag: version}.save()
	if got := capture(); got != "" {
		t.Errorf("noted for the running version: %q", got)
	}
	latestInfo{Tag: "v99.0.0"}.save()
	t.Setenv("PX_NO_UPDATE_CHECK", "1")
	if got := capture(); got != "" {
		t.Errorf("noted though disabled: %q", got)
	}
}

func TestRefreshLatest(t *testing.T) {
	t.Setenv("PX_HOME", t.TempDir())
	hits, loc := 0, "/tag/v9.9.9"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, loc, http.StatusFound)
	}))
	defer srv.Close()
	old := releaseBase
	releaseBase = srv.URL
	defer func() { releaseBase = old }()
	latestInfo{Noted: "v9.9.8", NotedAt: 5}.save()
	refreshLatest()
	if li := readLatest(); li.Tag != "v9.9.9" || li.Noted != "v9.9.8" || li.NotedAt != 5 || hits != 1 {
		t.Errorf("after refresh: %+v, %d hits", li, hits)
	}
	refreshLatest() // fresh: no second lookup
	if hits != 1 {
		t.Errorf("looked up again within a day: %d hits", hits)
	}
	loc = "/tag/nightly"
	if v, err := latestVersion(); err == nil {
		t.Errorf("accepted non-version tag %q", v)
	}
}

//go:build e2e

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// px ps says once that a newer release exists, from the daemon's cache.
func TestPsUpdateNote(t *testing.T) {
	home := newHome(t)
	li := latestInfo{Tag: "v99.0.0", Checked: time.Now().UnixMilli()}
	t.Setenv("PX_HOME", home)
	li.save()
	if _, err := os.Stat(filepath.Join(home, "latest.json")); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		_, errs, code := pxEnv(t, t.TempDir(), nil, []string{"PX_HOME=" + home, "PX_NO_UPDATE_CHECK="}, "ps")
		if code != 0 {
			t.Fatalf("px ps: exit %d: %s", code, errs)
		}
		return errs
	}
	if errs := run(); !strings.Contains(errs, "99.0.0 is available") {
		t.Errorf("first px ps: %q", errs)
	}
	if errs := run(); strings.Contains(errs, "available") {
		t.Errorf("second px ps repeats the note: %q", errs)
	}
}

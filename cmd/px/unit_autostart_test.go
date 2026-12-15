package main

import (
	"strings"
	"testing"
)

func TestAutostartFiles(t *testing.T) {
	pl := plist(services[1], "/usr/local/bin/px", "/home/u/.px")
	for _, w := range []string{"<string>/usr/local/bin/px</string><string>ui</string><string>serve</string>", "SuccessfulExit", "/home/u/.px/ui.log"} {
		if !strings.Contains(pl, w) {
			t.Errorf("plist lacks %q:\n%s", w, pl)
		}
	}
	u := unit(services[0], "/usr/local/bin/px", "/home/u/.px")
	for _, w := range []string{`ExecStart="/usr/local/bin/px" serve`, "Restart=on-failure", "PX_HOME=/home/u/.px"} {
		if !strings.Contains(u, w) {
			t.Errorf("unit lacks %q:\n%s", w, u)
		}
	}
}

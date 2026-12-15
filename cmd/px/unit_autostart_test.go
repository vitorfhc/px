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
	if u := unit(services[0], "/opt/p x/px", "/home/jo smith/.px"); !strings.Contains(u, `Environment="PX_HOME=/home/jo smith/.px"`) || !strings.Contains(u, `ExecStart="/opt/p x/px" serve`) {
		t.Errorf("unit with spaces:\n%s", u)
	}
	if u := unit(services[0], "/a$b/px", "/h%m"); !strings.Contains(u, "/a$$b/px") || !strings.Contains(u, "/h%%m") {
		t.Errorf("unit escapes:\n%s", u)
	}
}

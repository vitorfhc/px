package main

import (
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const autostartHelp = `px autostart on|off|status

Starts px and px ui at login and restarts them if they die: LaunchAgents on
macOS (~/Library/LaunchAgents), systemd user units on Linux
(~/.config/systemd/user). A clean px stop or px ui stop stays stopped until
the next login. Runs the px binary that ran this command, with this PX_HOME.

  on       write the two services and load them (safe to repeat)
  off      unload and delete them
  status   say whether each is installed and running

Examples:
  px autostart on
  px autostart status
  px autostart off
`

// service is one thing launched at login.
type service struct {
	name string   // short name: px, px-ui
	args []string // arguments to the px binary
	log  string   // log file in PX_HOME
}

var services = []service{
	{"px", []string{"serve"}, "px.log"},
	{"px-ui", []string{"ui", "serve"}, "ui.log"},
}

func plistPath(s service) string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Library", "LaunchAgents", "dev."+s.name+".plist")
}

func unitPath(s service) string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "systemd", "user", s.name+".service")
}

// plist: KeepAlive on failure only, so a clean stop (exit 0) stays stopped.
func plist(s service, exe, pxHome string) string {
	args := "<string>" + html.EscapeString(exe) + "</string>"
	for _, a := range s.args {
		args += "<string>" + a + "</string>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>dev.%s</string>
<key>ProgramArguments</key><array>%s</array>
<key>EnvironmentVariables</key><dict><key>PX_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>ThrottleInterval</key><integer>10</integer>
<key>StandardOutPath</key><string>%s</string>
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, s.name, args, html.EscapeString(pxHome), html.EscapeString(filepath.Join(pxHome, s.log)), html.EscapeString(filepath.Join(pxHome, s.log)))
}

func unit(s service, exe, pxHome string) string {
	return fmt.Sprintf(`[Unit]
Description=%s

[Service]
Environment=PX_HOME=%s
ExecStart=%q %s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, s.name, pxHome, exe, strings.Join(s.args, " "))
}

func setupAutostart(fs *flag.FlagSet) func([]string) error {
	return func(args []string) error {
		if len(args) != 1 || (args[0] != "on" && args[0] != "off" && args[0] != "status") {
			return usage("px autostart takes on, off or status: px autostart --help")
		}
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return usage("px autostart supports macOS and Linux only")
		}
		return autostart(args[0])
	}
}

func sh(name string, a ...string) error {
	out, err := exec.Command(name, a...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(a, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func autostart(cmd string) error {
	darwin := runtime.GOOS == "darwin"
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if cmd == "on" && (strings.HasPrefix(exe, os.TempDir()) || strings.Contains(exe, "go-build")) {
		return usage("px is running from a temporary path (%s): install it first, e.g. go install ./cmd/px", exe)
	}
	for _, s := range services {
		path := unitPath(s)
		if darwin {
			path = plistPath(s)
		}
		switch cmd {
		case "on":
			body := unit(s, exe, home())
			if darwin {
				body = plist(s, exe, home())
			}
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(body), 0644); err != nil {
				return err
			}
			if darwin {
				sh("launchctl", "bootout", domain+"/dev."+s.name) // reload if already loaded
				err = sh("launchctl", "bootstrap", domain, path)
			} else {
				sh("systemctl", "--user", "daemon-reload")
				err = sh("systemctl", "--user", "enable", "--now", s.name+".service")
			}
			if err != nil {
				return err
			}
			stdout.printf("on: %s (%s)\n", s.name, path)
		case "off":
			if darwin {
				sh("launchctl", "bootout", domain+"/dev."+s.name)
			} else {
				sh("systemctl", "--user", "disable", "--now", s.name+".service")
			}
			os.Remove(path)
			stdout.printf("off: %s\n", s.name)
		default:
			state := "not installed"
			if _, err := os.Stat(path); err == nil {
				state = "installed"
				if darwin && sh("launchctl", "print", domain+"/dev."+s.name) == nil ||
					!darwin && sh("systemctl", "--user", "is-active", "--quiet", s.name+".service") == nil {
					state = "installed, loaded"
				}
			}
			stdout.printf("%s: %s\n", s.name, state)
		}
	}
	return nil
}

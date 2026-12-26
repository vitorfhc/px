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
	"time"
)

const autostartHelp = `px autostart on|off|status

Starts px and px ui when you log in and restarts them if they die:
LaunchAgents on macOS (~/Library/LaunchAgents), systemd user units on Linux
(~/.config/systemd/user, plus loginctl enable-linger so they start at boot
without a login). macOS can't run a LaunchAgent before login. A clean px stop
or px ui stop stays stopped until the next login. Runs the px binary that ran
this command, with this PX_HOME. It never stops a px that is already running,
except that on macOS a loaded service whose file changed (another px binary
or PX_HOME) is reloaded, which restarts it; it says so.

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

// sdq quotes a systemd value: % is a specifier, and in ExecStart so is $.
func sdq(v string, dollar bool) string {
	v = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(v)
	if dollar {
		v = strings.ReplaceAll(v, "$", "$$")
	}
	return `"` + v + `"`
}

func unit(s service, exe, pxHome string) string {
	return fmt.Sprintf(`[Unit]
Description=%s

[Service]
Environment=%s
ExecStart=%s %s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, s.name, sdq("PX_HOME="+pxHome, false), sdq(exe, true), strings.Join(s.args, " "))
}

func setupAutostart(fs *flag.FlagSet) func([]string) error {
	return func(args []string) error {
		if len(args) != 1 || (args[0] != "on" && args[0] != "off" && args[0] != "status") {
			return usage("px autostart takes on, off or status: px autostart --help")
		}
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return usage("px autostart supports macOS and Linux only")
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if args[0] == "on" && (strings.HasPrefix(exe, os.TempDir()) || strings.Contains(exe, "go-build")) {
			return usage("px is running from a temporary path (%s): install it first, e.g. go install ./cmd/px", exe)
		}
		return autostart(args[0], exe, runtime.GOOS == "darwin")
	}
}

// sh runs a command, its output in the error; tests replace it.
var sh = func(name string, a ...string) error {
	out, err := exec.Command(name, a...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(a, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// bootWait is how long px autostart on retries loading a service it stopped.
var bootWait = 25 * time.Second

func autostart(cmd, exe string, darwin bool) error {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if _, err := os.UserHomeDir(); err != nil {
		return usage("can't find your home folder for the service files (%v): set HOME", err)
	}
	for _, s := range services {
		path := unitPath(s)
		if darwin {
			path = plistPath(s)
		}
		switch cmd {
		case "on":
			if (s.name == "px" && lockedPid(daemonPid)) || (s.name == "px-ui" && lockedPid(uiPid)) {
				note("%s already runs outside the service: the service takes over once it stops (retries every 10s)", s.name)
			}
			body := unit(s, exe, home())
			if darwin {
				body = plist(s, exe, home())
			}
			old, _ := os.ReadFile(path)
			changed := string(old) != body
			if changed {
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					return err
				}
				if err := os.WriteFile(path, []byte(body), 0644); err != nil {
					return err
				}
			}
			var err error
			if darwin {
				// bootout stops the service's px, so a loaded service is
				// reloaded only when its file changed.
				label := domain + "/dev." + s.name
				switch {
				case sh("launchctl", "print", label) != nil:
					err = sh("launchctl", "bootstrap", domain, path)
				case changed:
					note("service %s changed: reloading it restarts it, and requests in flight end as aborted", s.name)
					sh("launchctl", "bootout", label)
					// bootstrap fails until the old process is gone, which bootout
					// may not wait for: launchd kills it 20 s after its SIGTERM.
					for deadline := time.Now().Add(bootWait); ; time.Sleep(bootWait / 50) {
						if err = sh("launchctl", "bootstrap", domain, path); err == nil || time.Now().After(deadline) {
							break
						}
					}
				}
			} else {
				sh("systemctl", "--user", "daemon-reload")
				err = sh("systemctl", "--user", "enable", "--now", s.name+".service")
			}
			if err != nil {
				return err
			}
			stdout.printf("on: %s (%s)\n", s.name, path)
			// With no user named, loginctl takes the caller.
			if !darwin && s.name == services[len(services)-1].name && sh("loginctl", "enable-linger") != nil {
				note("could not enable linger: run `loginctl enable-linger` to start at boot without a login")
			}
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

func lockedPid(f func() (int, bool)) bool { _, ok := f(); return ok }

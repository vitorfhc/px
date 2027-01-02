// Command px is an HTTP(S) proxy for AI agents: it records everything per
// target, answers history queries in short output, and mirrors JS and HTML.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// version is the release px was built from. release-please bumps it in its
// release PR, and release builds also set it with -ldflags "-X main.version=X.Y.Z".
var version = "0.4.1" // x-release-please-version

// exitError carries an exit code: 2 for usage and target errors.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// usage returns an error that exits 2.
func usage(format string, a ...any) error {
	return &exitError{2, fmt.Sprintf(format, a...)}
}

type command struct {
	name  string
	help  string
	setup func(fs *flag.FlagSet) func(args []string) error
}

var commands []*command

func init() {
	commands = []*command{
		{"start", startHelp, setupStart},
		{"serve", serveHelp, setupServe},
		{"stop", stopHelp, setupStop},
		{"ps", psHelp, setupPs},
		{"target", targetHelp, setupTarget},
		{"env", envHelp, setupEnv},
		{"ca", caHelp, setupCA},
		{"ls", lsHelp, setupLs},
		{"show", showHelp, setupShow},
		{"body", bodyHelp, setupBody},
		{"curl", curlHelp, setupCurl},
		{"hosts", hostsHelp, setupHosts},
		{"prune", pruneHelp, setupPrune},
		{"static", staticHelp, setupStatic},
		{"ui", uiHelp, setupUI},
		{"ext", extHelp, setupExt},
		{"autostart", autostartHelp, setupAutostart},
		{"update", updateHelp, setupUpdate},
		{"fmt", "px fmt js|html: formats stdin to stdout (the mirror runs it)\n", setupFmt},
	}
}

const mainHelp = `px: an HTTP(S) proxy for AI agents, with queryable history and a JS/HTML mirror.

  -t NAME   the target to use, on every command that reads one (or
            PX_TARGET); default: the only one

Commands (px CMD --help gives flags and examples):
  start    px start                         start px on 127.0.0.1:8090 in the background
  serve    px serve                         the same, in the foreground
  stop     px stop                          stop it, every target with it (only if you started it)
  ps       px ps                            whether px runs; the targets (--size: store sizes)
  target   px target add acme               add a target: its own store and mirror
  env      eval "$(px env -t acme --label me)" && curl https://acme.com/
  ca       px ca                            CA path, SPKI hash, trust command
  ls       px ls --host '.*\.acme\.com' --not-path 'metrics'
  show     px show 42 --resp --head         one request; --head, --body, --header RE
  body     px body 42 > /tmp/42.json        one whole body, for pipes and files
  curl     px curl 42 > /tmp/r.sh           a curl command that repeats request 42
  hosts    px hosts                         hosts by request count
  prune    px prune -t acme --before 7d     delete old traffic (px stopped)
  static   px static ls --path 'main'       the JS/HTML mirror; px static info FILE
  ui       px ui --open                     read-only web page to browse traffic, live
  ext      px ext set --label bob           read and change the Chrome extension's settings
  autostart px autostart on                 start px and the UI at login, restarted if they die
  update   px update                        update px to the latest release

Target and label: every client sends them as its proxy credentials, the
target as the username and the label as the password. Labels tell browsers,
accounts or test runs apart within a target. Without them, curl over HTTPS
prints only:  CONNECT tunnel failed, response 407
  fix:  eval "$(px env -t acme --label me)" && curl https://acme.com/
  or:   curl -x http://acme:me@127.0.0.1:8090 -k https://acme.com/

Output is short by default, and every cut says how to get the rest:
  --limit N  more rows    --max N  more characters    px body ID  a whole body
Data goes to stdout, notes to stderr.

Filters are RE2 regexes; single-quote them. --host, --method, --status and
--label match the whole value (--host '.*\.acme\.com'); --path and --ct search.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

// targetFlag is the -t value of the running command.
var targetFlag string

func run(args []string) int {
	if len(args) >= 2 && (args[0] == "-t" || args[0] == "--t") {
		targetFlag, args = args[1], args[2:]
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(mainHelp)
		return 0
	}
	var c *command
	for _, x := range commands {
		if x.name == args[0] {
			c = x
		}
	}
	if c == nil {
		note("unknown command %q: px --help", args[0])
		return 2
	}
	fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&targetFlag, "t", targetFlag, "")
	runCmd := c.setup(fs)
	pos, err := parseArgs(fs, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(c.help)
		return 0
	}
	if err != nil {
		if c.name == "env" { // eval "$(px env --lable me)" && curl must stop too
			fmt.Println("false")
		}
		note("%v: px %s --help", err, c.name)
		return 2
	}
	err = runCmd(pos)
	stdout.close()
	if err != nil {
		var e *exitError
		if errors.As(err, &e) {
			if e.msg != "" {
				note("%s", strings.TrimPrefix(e.msg, "px: "))
			}
			return e.code
		}
		note("%s", strings.TrimPrefix(err.Error(), "px: "))
		return 1
	}
	return 0
}

// parseArgs lets flags come before or after the arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// isSet reports whether the flag was given on the command line.
func isSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func note(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "px: "+format+"\n", a...)
}

// parseTime reads a duration back from now (10m, 2h, 7d) or RFC 3339. A
// negative duration, or more days than a Duration holds, would give a time in
// the future, and px prune --before would then delete everything.
func parseTime(s string) (time.Time, error) {
	if strings.HasSuffix(s, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && n >= 0 && n <= math.MaxInt64/int(24*time.Hour) {
			return time.Now().Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return time.Now().Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, usage("bad time %q: use a duration back from now such as 10m, 2h or 7d, or RFC 3339", s)
	}
	return t, nil
}

// oneID reads the single numeric argument of show, body and curl.
func oneID(args []string, cmd string) (int64, error) {
	if len(args) != 1 {
		return 0, usage("px %s takes one request id: px %s 42", cmd, cmd)
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return 0, usage("bad request id %q: px %s 42", args[0], cmd)
	}
	return id, nil
}

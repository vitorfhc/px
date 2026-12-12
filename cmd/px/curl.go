package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const curlHelp = `px curl ID [--direct] [--config FILE]

Prints a curl command that repeats request ID: every header inline except
Host (kept when it differs from the URL's), Content-Length, Connection,
Accept-Encoding and Proxy-*, plus
--compressed, --path-as-is -g and the recorded HTTP version. Short text
bodies go inline; others are saved to exports/ID.body and named by path.
By default it goes through px to this target with your label (PX_LABEL,
else curl) and -k.

Flags:
  --direct        no proxy, for a portable PoC
  --config FILE   write a curl config for curl -K instead: the proxy, -k and
                  the headers minus Content-Type and Cookie. The cookies go
                  to FILE.jar, which curl reads and updates, so cookies the
                  server sets carry over to the next replay. Then print the
                  curl -K command that repeats ID. With -d, add
                  -H 'Content-Type: ...' or curl sends form-urlencoded.
  -t NAME         target

Examples:
  px curl 42 > /tmp/r.sh && sh /tmp/r.sh
  px curl 42 --direct
  px curl 42 --config /tmp/r.curlrc; curl -K /tmp/r.curlrc 'https://acme.com/api?id=2'
`

// sq single-quotes s for a POSIX shell.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// cq quotes s for a curl config file.
func cq(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func setupCurl(fs *flag.FlagSet) func([]string) error {
	direct := fs.Bool("direct", false, "")
	config := fs.String("config", "", "")
	return func(args []string) error {
		id, err := oneID(args, "curl")
		if err != nil {
			return err
		}
		tg, err := resolve()
		if err != nil {
			return err
		}
		db, err := openRead(tg.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		r, err := getRow(db, id)
		if err != nil {
			return err
		}
		stdout.budget = 0
		label := os.Getenv("PX_LABEL")
		if !labelRE.MatchString(label) {
			label = "curl"
		}
		proxy := fmt.Sprintf("http://%s:%s@127.0.0.1:%d", tg.name, label, loadDaemon().Port)
		version := "--http1.1"
		if r.proto == "h2" {
			version = "--http2"
		}
		type hdr struct{ k, v string }
		var hdrs []hdr
		has := map[string]bool{}
		for _, l := range strings.Split(getHeaders(db, id, 0), "\n") {
			k, v, ok := strings.Cut(l, ": ")
			lk := strings.ToLower(k)
			if !ok || lk == "host" && v == r.authority() || lk == "content-length" || lk == "connection" || lk == "accept-encoding" || strings.HasPrefix(lk, "proxy-") {
				continue
			}
			hdrs = append(hdrs, hdr{k, v})
			has[lk] = true
		}
		data := ""
		if r.reqHash != "" {
			rc, _, err := openSide(db, tg.dir, r, 0)
			if err != nil {
				return err
			}
			defer rc.Close()
			head := make([]byte, 8001) // 2,000 characters take at most 8,000 bytes
			n, err := io.ReadFull(rc, head)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return err
			}
			if head = head[:n]; n <= 8000 && inlineText(head) {
				data = sq(string(head))
			} else if n > 0 {
				p := filepath.Join(tg.dir, "exports", strconv.FormatInt(id, 10)+".body")
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					return err
				}
				f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
				if err != nil {
					return err
				}
				_, err = f.Write(head)
				if err == nil {
					_, err = io.Copy(f, rc)
				}
				if cerr := f.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					return err
				}
				data = sq("@" + p)
			}
		}
		// curl adds these unless told not to; the recorded request didn't have them.
		for _, k := range []string{"User-Agent", "Accept", "Content-Type"} {
			if !has[strings.ToLower(k)] && (k != "Content-Type" || data != "") {
				hdrs = append(hdrs, hdr{k + ":", ""})
			}
		}
		method := ""
		switch {
		case r.method == "HEAD":
			method = "--head"
		case r.method == "GET" && data == "", r.method == "POST" && data != "":
		default:
			method = "-X " + sq(r.method)
		}
		hline := func(h hdr) string {
			switch {
			case strings.HasSuffix(h.k, ":"):
				return h.k // curl's syntax to drop a header
			case h.v == "":
				return h.k + ";" // curl's syntax for an empty one
			}
			return h.k + ": " + h.v
		}
		var cmd []string
		if *config == "" {
			cmd = append(cmd, "curl")
			if !*direct {
				cmd = append(cmd, "-x", sq(proxy))
			}
			cmd = append(cmd, "-k", "--compressed", "--path-as-is", "-g", version)
			for _, h := range hdrs {
				cmd = append(cmd, "-H", sq(hline(h)))
			}
		} else {
			var c strings.Builder
			fmt.Fprintf(&c, "# px curl %d: use with curl -K %s\n", id, *config)
			if !*direct {
				fmt.Fprintf(&c, "proxy = %s\n", cq(proxy))
			}
			c.WriteString("insecure\ncompressed\npath-as-is\ngloboff\n" + strings.TrimPrefix(version, "--") + "\n")
			var cookies []string
			for _, h := range hdrs {
				switch strings.ToLower(h.k) {
				case "cookie":
					cookies = append(cookies, h.v)
				case "content-type", "content-type:":
					cmd = append(cmd, "-H", sq(hline(h)))
				default:
					fmt.Fprintf(&c, "header = %s\n", cq(hline(h)))
				}
			}
			jar := *config + ".jar"
			fmt.Fprintf(&c, "cookie = %s\ncookie-jar = %s\n", cq(jar), cq(jar))
			if err := os.WriteFile(*config, []byte(c.String()), 0600); err != nil {
				return err
			}
			secure := "FALSE"
			if r.scheme == "https" {
				secure = "TRUE"
			}
			var j strings.Builder
			j.WriteString("# Netscape HTTP Cookie File\n")
			for _, line := range cookies {
				for _, kv := range strings.Split(line, ";") {
					k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
					if k != "" {
						fmt.Fprintf(&j, "%s\tFALSE\t/\t%s\t0\t%s\t%s\n", r.host, secure, k, v)
					}
				}
			}
			if err := os.WriteFile(jar, []byte(j.String()), 0600); err != nil {
				return err
			}
			cmd = append([]string{"curl", "-K", sq(*config)}, cmd...)
		}
		if method != "" {
			cmd = append(cmd, method)
		}
		if data != "" {
			cmd = append(cmd, "--data-binary", data)
		}
		cmd = append(cmd, sq(r.url()))
		stdout.printf("%s\n", strings.Join(cmd, " "))
		return nil
	}
}

// inlineText: text of at most 2,000 characters whose only control
// characters are \n and \t, since retyping a body loses CRs.
func inlineText(b []byte) bool {
	if !utf8.Valid(b) || utf8.RuneCount(b) > 2000 {
		return false
	}
	for _, c := range b {
		if c < 0x20 && c != '\n' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

package main

import (
	"database/sql"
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
Host (kept when it differs from the URL's), Content-Length (kept when a
bodyless request sent 0), Connection, Accept-Encoding and Proxy-*, plus
--compressed, --path-as-is -g and the recorded HTTP version. Short text
bodies go inline; others are saved to exports/ID.body and named by path.
A request target curl would change (a raw #, space or non-ASCII byte) is
sent with --request-target. By default it goes through px to this target
with your label (PX_LABEL, else curl) and -k.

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
		proxy := ""
		if !*direct {
			label := os.Getenv("PX_LABEL")
			if !labelRE.MatchString(label) {
				label = "curl"
			}
			proxy = fmt.Sprintf("http://%s:%s@127.0.0.1:%d", tg.name, label, loadDaemon().Port)
		}
		cmd, notes, err := curlCmd(db, tg.dir, r, proxy, *config)
		if err != nil {
			return err
		}
		for _, n := range notes {
			note("%s", n)
		}
		stdout.printf("%s\n", cmd)
		return nil
	}
}

// curlCmd builds the curl command that repeats request r: through proxy
// unless it is "", and with config set, writing that curl config file and
// its cookie jar. A body that can't go inline is saved to exports/ID.body.
// The notes are for stderr.
func curlCmd(db *sql.DB, dir string, r *row, proxy, config string) (string, []string, error) {
	return curlCmdFrom(db, dir, r, proxy, config, "")
}

// curlCmdFrom is curlCmd; with pipe set, a body that can't go inline is
// read from stdin, piped from that command, instead of saved to exports/.
func curlCmdFrom(db *sql.DB, dir string, r *row, proxy, config, pipe string) (string, []string, error) {
	var notes []string
	version := "--http1.1"
	if r.proto == "h2" {
		version = "--http2"
	}
	type hdr struct{ k, v string }
	var hdrs []hdr
	has := map[string]bool{}
	clZero := ""
	raw := getHeaders(db, r.id, 0)
	for _, l := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(l, ": ")
		lk := strings.ToLower(k)
		if lk == "content-length" && v == "0" {
			clZero = k
		}
		if !ok || lk == "host" && v == r.authority() || lk == "content-length" || lk == "connection" || lk == "accept-encoding" || strings.HasPrefix(lk, "proxy-") {
			continue
		}
		hdrs = append(hdrs, hdr{k, v})
		has[lk] = true
	}
	// The body: what the store holds, or the .part of a row still in flight
	// or aborted by px stop.
	data := ""
	rc, partial, err := openSide(db, dir, r, 0)
	if err != nil {
		return "", nil, err
	}
	defer rc.Close()
	head := make([]byte, 8001) // 2,000 characters take at most 8,000 bytes
	n, err := io.ReadFull(rc, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", nil, err
	}
	head, blen := head[:n], int64(n)
	switch {
	case n == 0:
	case n <= 8000 && inlineText(head):
		data = "--data-raw " + sq(string(head)) // --data-binary would read a body starting with @ as a file
	case pipe != "":
		m, err := io.Copy(io.Discard, rc)
		if err != nil {
			return "", nil, err
		}
		blen += m
		data = "--data-binary @-"
	default:
		p := filepath.Join(dir, "exports", strconv.FormatInt(r.id, 10)+".body")
		if blen, err = exportBody(p, head, rc, r); err != nil {
			return "", nil, err
		}
		data = "--data-binary " + sq("@"+p)
	}
	if cl := headerValue(raw, "Content-Length"); partial && cl != strconv.FormatInt(blen, 10) && (blen > 0 || cl != "" && cl != "0") {
		notes = append(notes, fmt.Sprintf("%s; the command sends the %s bytes of its body px has", soFar(r), comma(int(blen))))
	}
	if data == "" && clZero != "" {
		hdrs = append(hdrs, hdr{clZero, "0"}) // curl sends none without a body
	}
	// curl adds these unless told not to; the recorded request didn't have them.
	for _, k := range []string{"User-Agent", "Accept", "Content-Type"} {
		if !has[strings.ToLower(k)] && (k != "Content-Type" || data != "") {
			hdrs = append(hdrs, hdr{k + ":", ""})
		}
	}
	// Over HTTP/1.1 curl adds Expect: 100-continue to a big body (over 1 MB,
	// over 1 KB in older versions).
	if version == "--http1.1" && blen > 1024 && !has["expect"] {
		hdrs = append(hdrs, hdr{"Expect:", ""})
	}
	method := ""
	switch {
	case r.method == "HEAD" && data == "":
		method = "--head"
	case r.method == "GET" && data == "", r.method == "POST" && data != "":
	default:
		method = "-X " + sq(r.method)
	}
	if r.method == "HEAD" && data != "" { // curl takes --head or a body, not both
		notes = append(notes, "curl may wait for a body, which no answer to a HEAD has: add --max-time 10 if it hangs")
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
	if config == "" {
		cmd = append(cmd, "curl")
		if proxy != "" {
			cmd = append(cmd, "-x", sq(proxy))
		}
		cmd = append(cmd, "-k", "--compressed", "--path-as-is", "-g", version)
		for _, h := range hdrs {
			cmd = append(cmd, "-H", sq(hline(h)))
		}
	} else {
		var c strings.Builder
		fmt.Fprintf(&c, "# px curl %d: use with curl -K %s\n", r.id, config)
		if proxy != "" {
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
		jar := config + ".jar"
		fmt.Fprintf(&c, "cookie = %s\ncookie-jar = %s\n", cq(jar), cq(jar))
		if err := os.WriteFile(config, []byte(c.String()), 0600); err != nil {
			return "", nil, err
		}
		secure := "FALSE"
		if r.scheme == "https" {
			secure = "TRUE"
		}
		// curl picks cookies by the Host header it sends, not by the URL's host.
		domain := r.host
		if h, _ := splitHostPort(headerValue(raw, "Host"), 0); h != "" {
			domain = strings.ToLower(h)
		}
		var j strings.Builder
		j.WriteString("# Netscape HTTP Cookie File\n")
		seen := map[string]bool{}
		lost, sum := "", len("Cookie: ")
		for _, line := range cookies {
			for _, kv := range strings.Split(line, ";") {
				kv = strings.TrimSpace(kv)
				if kv == "" {
					continue
				}
				k, v, ok := strings.Cut(kv, "=")
				lk := strings.ToLower(k)
				entry := fmt.Sprintf("%s\tFALSE\t/\t%s\t0\t%s\t%s\n", domain, secure, k, v)
				sum += len("; ") + len(kv)
				switch {
				case seen[k]:
					lost = k + " occurs more than once"
				case !ok || k == "" || strings.Contains(kv, "\t"):
					lost = "one has no name, no = or a tab in it"
				case r.scheme != "https" && (strings.HasPrefix(lk, "__secure-") || strings.HasPrefix(lk, "__host-")):
					lost = "curl sends " + k + " over https only"
				case len(seen) == 150 || len(entry) >= 5000 || sum >= 8190: // curl 8.7.1's limits
					lost = "there are too many, or they are too long"
				}
				seen[k] = true
				if k != "" {
					j.WriteString(entry)
				}
			}
		}
		if lost != "" {
			notes = append(notes, fmt.Sprintf("the cookie jar can't hold this request's cookies as sent (%s), so the replay sends others: px curl %d without --config sends them as recorded", lost, r.id))
		}
		if err := os.WriteFile(jar, []byte(j.String()), 0600); err != nil {
			return "", nil, err
		}
		cmd = append([]string{"curl", "-K", sq(config)}, cmd...)
	}
	if method != "" {
		cmd = append(cmd, method)
	}
	if data != "" {
		cmd = append(cmd, data)
	}
	u := r.url()
	if target, ok := curlTarget(r); ok {
		origin := r.scheme + "://" + r.authority()
		u = origin + "/"
		if strings.HasPrefix(target, "/") {
			u = origin + curlEscape(target)
		}
		// curl sends the target as given, and a plain-HTTP proxy needs the
		// absolute form.
		if proxy != "" && r.scheme == "http" {
			target = origin + strings.TrimPrefix(target, "*")
		}
		cmd = append(cmd, "--request-target", sq(target))
	}
	cmd = append(cmd, sq(u))
	if data == "--data-binary @-" {
		cmd = append([]string{pipe, "|"}, cmd...)
	}
	return strings.Join(cmd, " "), notes, nil
}

// exportBody saves a request body to p: head, then the rest of rc. A file
// that already holds the stored body is kept.
func exportBody(p string, head []byte, rc io.Reader, r *row) (int64, error) {
	if r.reqHash != "" {
		if h, n, err := hashFile(p); err == nil && h == r.reqHash {
			return n, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(head)
	var m int64
	if err == nil {
		m, err = io.Copy(f, rc)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return int64(n) + m, err
}

// curlTarget is r's request target when curl, given the URL, would send
// another: it cuts a raw # and escapes spaces, controls and non-ASCII bytes
// in the path, and rejects some.
func curlTarget(r *row) (string, bool) {
	t := r.path
	if r.query != "" {
		t += "?" + r.query
	}
	if !strings.HasPrefix(t, "/") {
		return t, true // OPTIONS *
	}
	for i := 0; i < len(t); i++ {
		if c := t[i]; c == '#' || c <= ' ' || c >= 0x7f {
			return t, true
		}
	}
	return t, false
}

// curlEscape percent-encodes the bytes curlTarget looks for, for a URL curl
// takes.
func curlEscape(t string) string {
	var b strings.Builder
	for i := 0; i < len(t); i++ {
		if c := t[i]; c == '#' || c <= ' ' || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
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

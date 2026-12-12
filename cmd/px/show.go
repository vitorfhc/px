package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// decode undoes Content-Encoding, stacked encodings included (applied last,
// undone first).
func decode(r io.Reader, cenc string) (io.Reader, string, error) {
	encs := strings.Split(cenc, ",")
	for i := len(encs) - 1; i >= 0; i-- {
		switch e := strings.ToLower(strings.TrimSpace(encs[i])); e {
		case "", "identity":
		case "gzip", "x-gzip":
			zr, err := gzip.NewReader(r)
			if err != nil {
				return nil, "", fmt.Errorf("gzip: %v", err)
			}
			r = zr
		case "deflate":
			br := bufio.NewReader(r)
			if h, err := br.Peek(2); err == nil && h[0]&0x0f == 8 && (uint16(h[0])<<8|uint16(h[1]))%31 == 0 {
				zr, err := zlib.NewReader(br)
				if err != nil {
					return nil, "", fmt.Errorf("deflate: %v", err)
				}
				r = zr
			} else {
				r = flate.NewReader(br)
			}
		case "br":
			r = brotli.NewReader(r)
		case "zstd":
			d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil, "", fmt.Errorf("zstd: %v", err)
			}
			r = d.IOReadCloser()
		default:
			return nil, "", fmt.Errorf("unknown Content-Encoding %q", e)
		}
	}
	return r, cenc, nil
}

// openSide opens a side's wire bytes: the body store, or tmp/<id>.part while
// the request still streams. A .part gone missing means the row just
// finished, so the row is read again once.
func openSide(db *sql.DB, dir string, r *row, side int) (io.ReadCloser, bool, error) {
	for try := 0; ; try++ {
		hash, ext := r.respHash, ".part"
		if side == 0 {
			hash, ext = r.reqHash, ".req.part"
		}
		if hash != "" {
			rc, err := openBody(dir, hash)
			return rc, false, err
		}
		if r.state != "pending" {
			return io.NopCloser(strings.NewReader("")), false, nil
		}
		f, err := os.Open(filepath.Join(dir, "tmp", strconv.FormatInt(r.id, 10)+ext))
		if err == nil {
			return f, true, nil
		}
		if !errors.Is(err, os.ErrNotExist) || try > 0 {
			return io.NopCloser(strings.NewReader("")), true, nil
		}
		nr, err := getRow(db, r.id)
		if err != nil {
			return nil, false, err
		}
		*r = *nr
	}
}

func isText(b []byte) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	for i := 0; i < 3 && len(b) > 0 && !utf8.Valid(b); i++ {
		b = b[:len(b)-1] // a rune cut by the peek is fine
	}
	return utf8.Valid(b)
}

// bodyView reads a decoded body: up to max characters, then counts the rest.
type bodyView struct {
	text   string
	total  int
	binary bool
}

func readView(rd io.Reader, max int) (bodyView, error) {
	br := bufio.NewReaderSize(rd, 64<<10)
	head, err := br.Peek(8192)
	if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
		return bodyView{}, err
	}
	if !isText(head) {
		return bodyView{binary: true}, nil
	}
	var b strings.Builder
	n := 0
	for n < max {
		r, _, err := br.ReadRune()
		if err == io.EOF {
			break
		}
		if err != nil {
			return bodyView{}, err
		}
		b.WriteRune(r)
		n++
	}
	rest := 0
	buf := make([]byte, 64<<10)
	for {
		k, err := br.Read(buf)
		for _, c := range buf[:k] {
			if c&0xc0 != 0x80 {
				rest++
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return bodyView{}, err
		}
	}
	return bodyView{text: b.String(), total: n + rest}, nil
}

// renderBody prints one side's body: decoded text cut at max, or a one-line
// summary when it is binary or fails to decode.
func renderBody(db *sql.DB, dir string, r *row, side, max int) (string, error) {
	rc, partial, err := openSide(db, dir, r, side)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	cenc, ct, n, hash := r.cenc, r.ctype, r.respLen, r.respHash
	flag := ""
	if side == 0 {
		raw := getHeaders(db, r.id, 0)
		cenc, ct, n, hash, flag = headerValue(raw, "Content-Encoding"), headerValue(raw, "Content-Type"), r.reqLen, r.reqHash, " --req"
	}
	if partial {
		note("request %d is still %s; its body so far is shown", r.id, r.state)
	}
	var v bodyView
	dec, _, derr := decode(rc, cenc)
	if derr == nil {
		v, derr = readView(dec, max)
	}
	if derr != nil {
		note("body %s failed to decode (%v); showing the stored bytes", cenc, derr)
		rc.Close()
		if rc, _, err = openSide(db, dir, r, side); err != nil {
			return "", err
		}
		if v, err = readView(rc, max); err != nil {
			return "", err
		}
	}
	if v.binary {
		if ct == "" {
			ct = "no Content-Type"
		}
		return fmt.Sprintf("[binary: %s, %s bytes stored, sha256 %s; px body %d%s > FILE]\n", ct, comma(int(n)), hash, r.id, flag), nil
	}
	if v.total == 0 {
		return "", nil
	}
	if v.total > max {
		return v.text + fmt.Sprintf("…+%s chars: --max %d\n", comma(v.total-max), v.total), nil
	}
	return strings.TrimSuffix(v.text, "\n") + "\n", nil
}

const showHelp = `px show ID [--req|--resp] [--head|--body|--header RE] [--max N]
        [--sse | --sse-text [--sse-path P]] [--ws]

One request: its line, headers and body, then the response's. Header values
are cut at 200 chars and bodies at 2,000; each cut says the --max that gets
the rest. Binary bodies become one line.

Flags:
  --req, --resp    only that side (--body alone means the response)
  --head           only the start line and headers
  --body           only the body, still cut
  --header RE      only headers whose name matches RE in full, values uncut
  --max N          characters: header values, bodies, SSE and frame output
  --sse            SSE events: number, time offset, event=, id=, data
  --sse-text       the events' text joined; JSON data needs --sse-path,
                   and without it 20 candidate paths (--max: all)
  --sse-path P     key path in each event's JSON, array indices ignored
  --ws             WebSocket frames: direction, offset, opcode, length, payload
  -i NAME          instance
Fallback for odd SSE: px body ID | sed -n 's/^data: //p' | jq

Examples:
  px show 42 --resp --head
  px show 42 --header 'set-cookie|location'
  px show 42 --sse-text --sse-path 'choices.delta.content'
`

func setupShow(fs *flag.FlagSet) func([]string) error {
	req := fs.Bool("req", false, "")
	resp := fs.Bool("resp", false, "")
	head := fs.Bool("head", false, "")
	bodyOnly := fs.Bool("body", false, "")
	header := fs.String("header", "", "")
	max := fs.Int("max", 2000, "")
	sse := fs.Bool("sse", false, "")
	sseText := fs.Bool("sse-text", false, "")
	ssePath := fs.String("sse-path", "", "")
	ws := fs.Bool("ws", false, "")
	return func(args []string) error {
		id, err := oneID(args, "show")
		if err != nil {
			return err
		}
		if isSet(fs, "max") {
			stdout.budget = 0
		}
		var hre *regexp.Regexp
		if *header != "" {
			if hre, err = compile("header", *header, `(?i)^(?:%s)$`); err != nil {
				return err
			}
		}
		in, err := resolve()
		if err != nil {
			return err
		}
		db, err := openRead(in.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		r, err := getRow(db, id)
		if err != nil {
			return err
		}
		switch {
		case *ws:
			return showWS(db, in.dir, r, *max)
		case *sse || *sseText || *ssePath != "":
			return showSSE(db, in.dir, r, *sseText || *ssePath != "", *ssePath, *max, isSet(fs, "max"))
		}
		sides := []int{0, 1}
		if *req && !*resp {
			sides = []int{0}
		} else if *resp && !*req || *bodyOnly && !*req {
			sides = []int{1}
		}
		if !*req && !*resp && !*head && !*bodyOnly && hre == nil {
			stdout.printf("%d  %s  %s  %s  %s", r.id, clock(r.start, time.Now()), r.label, r.proto, r.state)
			if r.state == "done" {
				stdout.printf("  ttfb %dms  %dms", r.ttfb, r.dur)
			}
			if r.err != "" {
				stdout.printf("  %s", r.err)
			}
			stdout.printf("\n")
		}
		for i, side := range sides {
			raw := getHeaders(db, r.id, side)
			if hre != nil {
				for _, l := range strings.Split(raw, "\n") {
					if k, _, ok := strings.Cut(l, ": "); ok && hre.MatchString(k) {
						stdout.printf("%s\n", l)
					}
				}
				continue
			}
			if i > 0 && !*bodyOnly {
				stdout.printf("\n")
			}
			if !*bodyOnly {
				stdout.printf("%s\n", startLine(r, side))
				for _, l := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
					if l != "" {
						k, v, _ := strings.Cut(l, ": ")
						vmax := 200
						if isSet(fs, "max") {
							vmax = *max
						}
						stdout.printf("%s: %s\n", k, cut(v, vmax))
					}
				}
			}
			if *head {
				continue
			}
			if side == 1 && r.status == 0 {
				continue
			}
			b, err := renderBody(db, in.dir, r, side, *max)
			if err != nil {
				return err
			}
			if b != "" && !*bodyOnly {
				stdout.printf("\n")
			}
			stdout.printf("%s", b)
		}
		return nil
	}
}

func startLine(r *row, side int) string {
	v := "HTTP/1.1"
	if r.proto == "h2" {
		v = "HTTP/2"
	}
	if side == 0 {
		return r.method + " " + r.url() + " " + v
	}
	if r.status == 0 {
		return "(no response: " + r.state + ")"
	}
	return v + " " + strconv.Itoa(r.status)
}

const bodyHelp = `px body ID [--req] [--raw]

Prints one whole body on stdout, decoded (gzip, deflate, br, zstd) unless
--raw. It is made for pipes and files: redirect it, never read it raw.

Flags:
  --req     the request body (default: the response body)
  --raw     the bytes as stored, still Content-Encoded
  -i NAME   instance

Examples:
  px body 42 > /tmp/42.json
  px body 42 | jq '.data.user.email'
  px body 42 | rg -o '.{0,80}api_key.{0,80}'
`

func setupBody(fs *flag.FlagSet) func([]string) error {
	req := fs.Bool("req", false, "")
	raw := fs.Bool("raw", false, "")
	return func(args []string) error {
		id, err := oneID(args, "body")
		if err != nil {
			return err
		}
		in, err := resolve()
		if err != nil {
			return err
		}
		db, err := openRead(in.dir)
		if err != nil {
			return err
		}
		defer db.Close()
		r, err := getRow(db, id)
		if err != nil {
			return err
		}
		side, cenc := 1, r.cenc
		if *req {
			side, cenc = 0, headerValue(getHeaders(db, id, 0), "Content-Encoding")
		}
		rc, partial, err := openSide(db, in.dir, r, side)
		if err != nil {
			return err
		}
		defer rc.Close()
		if partial {
			note("request %d is still %s; its body so far follows", id, r.state)
		}
		var src io.Reader = rc
		if !*raw {
			d, _, err := decode(rc, cenc)
			if err != nil {
				note("body failed to decode (%v); writing the stored bytes", err)
			} else {
				src = d
			}
		}
		w := bufio.NewWriterSize(os.Stdout, 64<<10)
		_, err = io.Copy(w, src)
		if ferr := w.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			return fmt.Errorf("body %d: %v", id, err)
		}
		return nil
	}
}

type sseEvent struct {
	end             int
	event, id, data string
}

// parseSSE splits an event stream into events; a last event with no blank
// line after it (still streaming) is kept.
func parseSSE(b string) []sseEvent {
	var evs []sseEvent
	var cur sseEvent
	var data []string
	has := false
	for pos := 0; pos < len(b); {
		next := len(b)
		line := b[pos:]
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line, next = line[:i], pos+i+1
		}
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			if has {
				cur.data, cur.end = strings.Join(data, "\n"), next
				evs = append(evs, cur)
			}
			cur, data, has = sseEvent{}, nil, false
		} else if line[0] != ':' {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "data":
				data = append(data, value)
			case "event":
				cur.event = value
			case "id":
				cur.id = value
			}
			has = true
		}
		pos = next
	}
	if has {
		cur.data, cur.end = strings.Join(data, "\n"), len(b)
		evs = append(evs, cur)
	}
	return evs
}

func showSSE(db *sql.DB, dir string, r *row, text bool, path string, max int, maxSet bool) error {
	if r.kind != "sse" {
		return usage("request %d is not an SSE response (Content-Type %q): px show %d --resp --body", r.id, r.ctype, r.id)
	}
	rc, partial, err := openSide(db, dir, r, 1)
	if err != nil {
		return err
	}
	defer rc.Close()
	if partial {
		note("request %d is still %s; the events so far are shown", r.id, r.state)
	}
	dec, _, err := decode(rc, r.cenc)
	if err != nil {
		return fmt.Errorf("%v: px body %d --raw", err, r.id)
	}
	// A stream that decodes to more than 20 MB, a gzip bomb for one, is cut there.
	b, err := io.ReadAll(io.LimitReader(dec, maxDecoded+1))
	if err != nil {
		return fmt.Errorf("body %d: %v", r.id, err)
	}
	if len(b) > maxDecoded {
		b = b[:maxDecoded]
		note("only the events in the first 20 MB are shown; all of them: px body %d", r.id)
	}
	evs := parseSSE(string(b))
	if !text {
		var offs, ms []int
		if r.cenc == "" {
			var t string
			db.QueryRow("SELECT times FROM sse_times WHERE id=?", r.id).Scan(&t)
			for _, p := range strings.Split(t, ",") {
				o, m, ok := strings.Cut(p, ":")
				if ok {
					a, _ := strconv.Atoi(o)
					c, _ := strconv.Atoi(m)
					offs, ms = append(offs, a), append(ms, c)
				}
			}
		}
		var out strings.Builder
		for i, e := range evs {
			at := "?"
			if j := sort.SearchInts(offs, e.end); j < len(offs) {
				at = fmt.Sprintf("+%.3fs", float64(ms[j])/1000)
			}
			fmt.Fprintf(&out, "%d  %s", i+1, at)
			if e.event != "" {
				fmt.Fprintf(&out, "  event=%s", e.event)
			}
			if e.id != "" {
				fmt.Fprintf(&out, "  id=%s", e.id)
			}
			fmt.Fprintf(&out, "  %s\n", strings.ReplaceAll(e.data, "\n", `\n`))
		}
		stdout.printf("%s", cutBlock(out.String(), max))
		if len(evs) == 0 {
			note("0 events")
		}
		return nil
	}
	isJSON := false
	for _, e := range evs {
		d := strings.TrimSpace(e.data)
		if d != "" && d != "[DONE]" {
			isJSON = (d[0] == '{' || d[0] == '[') && json.Valid([]byte(d))
			break
		}
	}
	if !isJSON {
		if path != "" {
			note("the data isn't JSON, so --sse-path is ignored")
		}
		var out strings.Builder
		for _, e := range evs {
			out.WriteString(e.data)
		}
		stdout.printf("%s", cutBlock(out.String()+"\n", max))
		return nil
	}
	type cand struct {
		path   string
		events int
		text   strings.Builder
	}
	cands := map[string]*cand{}
	var order []*cand
	var joined strings.Builder
	for _, e := range evs {
		var v any
		if json.Unmarshal([]byte(e.data), &v) != nil {
			continue
		}
		seen := map[string]bool{}
		walkJSON(v, "", func(p, s string) {
			if path != "" {
				if p == path {
					joined.WriteString(s)
				}
				return
			}
			c := cands[p]
			if c == nil {
				c = &cand{path: p}
				cands[p] = c
				order = append(order, c)
			}
			if !seen[p] {
				c.events++
				seen[p] = true
			}
			c.text.WriteString(s)
		})
	}
	if path != "" {
		stdout.printf("%s", cutBlock(joined.String()+"\n", max))
		if joined.Len() == 0 {
			note("no strings at %q: px show %d --sse-text lists the paths", path, r.id)
		}
		return nil
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].text.Len() > order[j].text.Len() })
	// A list of 20 paths; an explicit --max lists them all, cut at --max chars.
	var all, out strings.Builder
	shown, cutAny := 0, false
	for i, c := range order {
		prev := strings.ReplaceAll(c.text.String(), "\n", `\n`)
		if utf8.RuneCountInString(prev) > 60 {
			prev = prev[:runeOffset(prev, 60)] + "…"
		}
		line, ct := cutLine(fmt.Sprintf("%s  %d events  %s chars  %q", c.path, c.events, comma(utf8.RuneCountInString(c.text.String())), prev), 160)
		all.WriteString(line + "\n")
		if i < 20 || maxSet {
			out.WriteString(line + "\n")
			cutAny = cutAny || ct
			shown++
		}
	}
	if maxSet {
		stdout.printf("%s", cutBlock(out.String(), max))
	} else {
		stdout.printf("%s", out.String())
	}
	if len(order) > shown {
		note("%d of %d paths shown, longest first. All: --max %d", shown, len(order), utf8.RuneCountInString(all.String()))
	}
	if cutAny {
		note("lines ending in … were cut at 160 chars")
	}
	if len(order) > 0 {
		note("pick one: px show %d --sse-text --sse-path '%s'", r.id, order[0].path)
	}
	return nil
}

// walkJSON calls fn for each string leaf with its key path, array indices
// ignored.
func walkJSON(v any, prefix string, fn func(path, s string)) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			walkJSON(t[k], p, fn)
		}
	case []any:
		for _, c := range t {
			walkJSON(c, prefix, fn)
		}
	case string:
		fn(prefix, t)
	}
}

// cutBlock cuts a whole multi-line output at max characters, saying how to
// get the rest.
func cutBlock(s string, max int) string {
	total := utf8.RuneCountInString(s)
	if total <= max {
		return s
	}
	return s[:runeOffset(s, max)] + fmt.Sprintf("…+%s chars: --max %d\n", comma(total-max), total)
}

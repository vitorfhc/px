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
				return nil, "", fmt.Errorf("gzip: %w", err)
			}
			r = zr
		case "deflate":
			br := bufio.NewReader(r)
			if h, err := br.Peek(2); err == nil && h[0]&0x0f == 8 && (uint16(h[0])<<8|uint16(h[1]))%31 == 0 {
				zr, err := zlib.NewReader(br)
				if err != nil {
					return nil, "", fmt.Errorf("deflate: %w", err)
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
				return nil, "", fmt.Errorf("zstd: %w", err)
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
// finished, so the row is read again once. px stop records the rows in
// flight as aborted and leaves their .part files to the next start, so an
// aborted row without a stored body reads its .part too.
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
		if r.state != "pending" && r.state != "aborted" {
			return io.NopCloser(strings.NewReader("")), false, nil
		}
		f, err := os.Open(filepath.Join(dir, "tmp", strconv.FormatInt(r.id, 10)+ext))
		if err == nil {
			return f, true, nil
		}
		if r.state == "aborted" {
			return io.NopCloser(strings.NewReader("")), false, nil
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

// soFar starts the note for a body read from its .part file.
func soFar(r *row) string {
	if r.state == "pending" {
		return fmt.Sprintf("request %d is still pending", r.id)
	}
	return fmt.Sprintf("request %d was %s before px stored its bodies", r.id, r.state)
}

// decodedBody reads a body with its Content-Encoding undone. A body that may
// stop short (its row isn't done: still streaming, aborted or failed) ends
// where its bytes do: the decoder's unexpected EOF reads as the end, and
// early records it.
type decodedBody struct {
	r     io.Reader
	cut   bool
	early bool
}

func (d *decodedBody) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if d.cut && errors.Is(err, io.ErrUnexpectedEOF) {
		d.early, err = true, io.EOF
	}
	return n, err
}

// openDecoded undoes cenc on a side's wire bytes. An empty body needs no
// decoding, whatever its Content-Encoding says (a HEAD, a 204).
func openDecoded(rc io.Reader, cenc string, r *row) (*decodedBody, error) {
	br := bufio.NewReader(rc)
	if _, err := br.Peek(1); err == io.EOF {
		return &decodedBody{r: br}, nil
	}
	cut := r.state != "done"
	dec, _, err := decode(br, cenc)
	if err != nil {
		if cut && errors.Is(err, io.ErrUnexpectedEOF) {
			return &decodedBody{r: strings.NewReader(""), early: true}, nil
		}
		return nil, err
	}
	return &decodedBody{r: dec, cut: cut}, nil
}

// earlyNote says a stored body stopped mid-stream, unless soFar said it.
func earlyNote(d *decodedBody, r *row, partial bool, cenc string) {
	if d != nil && d.early && !partial {
		note("request %d was %s, so its %s body stops mid-stream; what it decodes to is shown", r.id, r.state, cenc)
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
	defer func() { rc.Close() }()
	cenc, ct, n, hash := r.cenc, r.ctype, r.respLen, r.respHash
	flag := ""
	if side == 0 {
		raw := getHeaders(db, r.id, 0)
		cenc, ct, n, hash, flag = headerValue(raw, "Content-Encoding"), headerValue(raw, "Content-Type"), r.reqLen, r.reqHash, " --req"
	}
	if partial {
		note("%s; its body so far is shown", soFar(r))
	}
	var v bodyView
	dec, derr := openDecoded(rc, cenc, r)
	if derr == nil {
		v, derr = readView(dec, max)
	}
	if derr != nil {
		note("body %s failed to decode (%v); showing the stored bytes", cenc, derr)
		nrc, _, err := openSide(db, dir, r, side)
		if err != nil {
			return "", err
		}
		rc.Close()
		rc = nrc
		if v, err = readView(rc, max); err != nil {
			return "", err
		}
	} else {
		earlyNote(dec, r, partial, cenc)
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
  -t NAME          target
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
		// A --max under the budget asks for less, so the budget stays.
		if isSet(fs, "max") && *max > stdout.budget {
			stdout.budget = 0
		}
		stdout.maxHint = true
		var hre *regexp.Regexp
		if *header != "" {
			if hre, err = compile("header", *header, `(?i)^(?:%s)$`); err != nil {
				return err
			}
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
		switch {
		case *ws:
			return showWS(db, tg.dir, r, *max)
		case *sse || *sseText || *ssePath != "":
			return showSSE(db, tg.dir, r, *sseText || *ssePath != "", *ssePath, *max, isSet(fs, "max"))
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
			b, err := renderBody(db, tg.dir, r, side, *max)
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
  -t NAME   target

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
		side, cenc := 1, r.cenc
		if *req {
			side, cenc = 0, headerValue(getHeaders(db, id, 0), "Content-Encoding")
		}
		return writeBody(os.Stdout, db, tg.dir, r, side, cenc, *raw)
	}
}

// writeBody writes one side's body to out, decoded unless raw. A body that
// fails to decode before anything reached out is written as stored instead;
// one that fails later is an error, so decoded and stored bytes never mix.
func writeBody(out io.Writer, db *sql.DB, dir string, r *row, side int, cenc string, raw bool) error {
	rc, partial, err := openSide(db, dir, r, side)
	if err != nil {
		return err
	}
	defer func() { rc.Close() }()
	if partial {
		note("%s; its body so far follows", soFar(r))
	}
	cw := &writeCounter{w: out}
	w := bufio.NewWriterSize(cw, 64<<10)
	stored := func(derr error) error {
		note("body failed to decode (%v); writing the stored bytes", derr)
		nrc, _, err := openSide(db, dir, r, side)
		if err != nil {
			return err
		}
		rc.Close()
		rc = nrc
		_, err = io.Copy(w, rc)
		return err
	}
	if raw {
		_, err = io.Copy(w, rc)
	} else if d, derr := openDecoded(rc, cenc, r); derr != nil {
		err = stored(derr)
	} else {
		src := &errTrackingReader{r: d}
		_, err = io.Copy(w, src)
		switch {
		case src.err == nil:
			earlyNote(d, r, partial, cenc)
		case cw.n == 0:
			w.Reset(cw)
			err = stored(src.err)
		default:
			w.Flush()
			return fmt.Errorf("body %d: %v after %s decoded bytes; the stored bytes: px body %d --raw", r.id, src.err, comma(int(cw.n)), r.id)
		}
	}
	if ferr := w.Flush(); err == nil {
		err = ferr
	}
	if err != nil {
		return fmt.Errorf("body %d: %v", r.id, err)
	}
	return nil
}

// errTrackingReader keeps the error a read failed with, to tell it from a
// write's.
type errTrackingReader struct {
	r   io.Reader
	err error
}

func (e *errTrackingReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

type writeCounter struct {
	w io.Writer
	n int64
}

func (c *writeCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type sseEvent struct {
	end             int
	event, id, data string
}

// parseSSE splits an event stream into the events EventSource dispatches: a
// blank line ends a block, which is an event only if it had a data field. The
// event type resets with each block; the last event id carries over to the
// events after it. A last event with no blank line after it (still
// streaming) is kept.
func parseSSE(b string) []sseEvent {
	var evs []sseEvent
	var cur sseEvent
	var data []string
	lastID := ""
	for pos := 0; pos < len(b); {
		next := len(b)
		line := b[pos:]
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line, next = line[:i], pos+i+1
		}
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			if data != nil {
				cur.data, cur.id, cur.end = strings.Join(data, "\n"), lastID, next
				evs = append(evs, cur)
			}
			cur, data = sseEvent{}, nil
		} else if line[0] != ':' {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "data":
				data = append(data, value)
			case "event":
				cur.event = value
			case "id":
				if !strings.Contains(value, "\x00") {
					lastID = value
				}
			}
		}
		pos = next
	}
	if data != nil {
		cur.data, cur.id, cur.end = strings.Join(data, "\n"), lastID, len(b)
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
		note("%s; the events so far are shown", soFar(r))
	}
	dec, err := openDecoded(rc, r.cenc, r)
	if err != nil {
		return fmt.Errorf("%v: px body %d --raw", err, r.id)
	}
	// A stream that decodes to more than 20 MB, a gzip bomb for one, is cut there.
	b, err := io.ReadAll(io.LimitReader(dec, maxDecoded+1))
	if err != nil {
		return fmt.Errorf("body %d: %v: px body %d --raw", r.id, err, r.id)
	}
	earlyNote(dec, r, partial, r.cenc)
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
	// A stream may mix the two, such as a "connected" before its JSON events: the
	// larger part decides, and with --sse-path one JSON event is enough.
	nJSON, nText := 0, 0
	for _, e := range evs {
		switch d := strings.TrimSpace(e.data); {
		case d == "" || d == "[DONE]":
		case (d[0] == '{' || d[0] == '[') && json.Valid([]byte(d)):
			nJSON++
		default:
			nText++
		}
	}
	if nJSON == 0 || path == "" && nText > nJSON {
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
	if nText > 0 {
		note("%s events aren't JSON and are left out: px show %d --sse", comma(nText), r.id)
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

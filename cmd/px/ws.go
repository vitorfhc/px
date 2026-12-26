package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// relay passes a WebSocket's bytes both ways untouched after the 101, while
// parsing frames for the record.
func (p *proxy) relay(w http.ResponseWriter, r *http.Request, tg *target, resp *http.Response, rec *row, start time.Time, end func(string)) {
	up, ok := resp.Body.(io.ReadWriteCloser)
	conn, brw, err := http.NewResponseController(w).Hijack()
	if !ok || err != nil {
		rec.state, rec.err = "error", "the 101 response can't be relayed"
		resp.Body.Close()
		end("")
		return
	}
	fmt.Fprintf(brw, "HTTP/1.1 %s\r\n", resp.Status)
	resp.Header.Write(brw)
	brw.WriteString("\r\n")
	if err := brw.Flush(); err != nil {
		conn.Close()
		up.Close()
		rec.state = "aborted"
		end("")
		return
	}
	wr := &wsRec{tg: tg, id: rec.id, start: start}
	ext := strings.ToLower(resp.Header.Get("Sec-WebSocket-Extensions"))
	out, in := &wsDir{rec: wr, dir: 0}, &wsDir{rec: wr, dir: 1}
	if strings.Contains(ext, "permessage-deflate") {
		out.infl = &inflater{noTakeover: strings.Contains(ext, "client_no_context_takeover")}
		in.infl = &inflater{noTakeover: strings.Contains(ext, "server_no_context_takeover")}
	}
	// A side that ends cleanly half-closes the other side's write, as TCP
	// does, and the other direction carries on: a client may send its last
	// frame, shut down its write and read the reply. Both close once the other
	// direction ends too, or goes quiet for wsDrain, or a half-close fails.
	var last atomic.Int64
	done := make(chan bool, 2)
	pipe := func(dst io.Writer, src io.Reader, frames io.Writer) {
		_, err := io.Copy(dst, io.TeeReader(activity{src, &last}, frames))
		done <- err == nil && closeWrite(dst)
	}
	go pipe(up, brw.Reader, out)
	go pipe(conn, up, in)
	if <-done {
		last.Store(time.Now().UnixNano())
		tick := time.NewTicker(wsDrain / 4)
	drain:
		for {
			select {
			case <-done:
				break drain
			case <-tick.C:
				if time.Since(time.Unix(0, last.Load())) > wsDrain {
					conn.Close()
					up.Close()
				}
			}
		}
		tick.Stop()
		conn.Close()
		up.Close()
	} else {
		conn.Close()
		up.Close()
		<-done
	}
	out.drop()
	in.drop()
	end("")
}

// wsDrain is how long a half-closed WebSocket may stay quiet before px closes
// it, so a peer that died without a FIN can't hold the relay open.
var wsDrain = 30 * time.Second

// activity notes when its reader last returned bytes.
type activity struct {
	r    io.Reader
	last *atomic.Int64
}

func (a activity) Read(b []byte) (int, error) {
	n, err := a.r.Read(b)
	if n > 0 {
		a.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// closeWrite shuts the write side of a relay end: TCP sends FIN, TLS a
// close_notify, and the 101 body passes it to its conn.
func closeWrite(w io.Writer) bool {
	if c, ok := w.(*bufConn); ok {
		w = c.Conn
	}
	c, ok := w.(interface{ CloseWrite() error })
	return ok && c.CloseWrite() == nil
}

type wsRec struct {
	tg    *target
	id    int64
	start time.Time
	mu    sync.Mutex
	n     int64
}

func (wr *wsRec) spill() *spill {
	return &spill{tmp: filepath.Join(wr.tg.dir, "tmp"), h: sha256.New()}
}

// save records one message (or control frame): small payloads inline,
// large ones in the body store.
func (wr *wsRec) save(dir int, op byte, s *spill) {
	wr.mu.Lock()
	wr.n++
	n := wr.n
	wr.mu.Unlock()
	t := time.Since(wr.start).Milliseconds()
	inline, hash := s.mem, ""
	if s.n > 4096 {
		inline, hash = nil, s.store(wr.tg.dir)
	}
	id, l := wr.id, s.n
	wr.tg.w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ws_frames(id,n,dir,t_ms,opcode,len,payload,hash) VALUES(?,?,?,?,?,?,?,?)`, id, n, dir, t, op, l, inline, hash)
		return err
	}, nil)
}

// spill holds one payload as it streams in: in memory up to 4 MB, then in a
// file in tmp/, so a message of any size costs the daemon little memory.
type spill struct {
	tmp string
	mem []byte
	f   *os.File
	n   int64
	h   hash.Hash
}

func (s *spill) Write(b []byte) (int, error) {
	s.h.Write(b)
	s.n += int64(len(b))
	if s.f == nil && len(s.mem)+len(b) > 4<<20 {
		s.toFile()
	}
	if s.f == nil {
		s.mem = append(s.mem, b...)
	} else if _, err := s.f.Write(b); err != nil {
		die(err)
	}
	return len(b), nil
}

func (s *spill) toFile() {
	f, err := os.CreateTemp(s.tmp, "ws-")
	if err == nil {
		_, err = f.Write(s.mem)
	}
	if err != nil {
		die(err)
	}
	s.f, s.mem = f, nil
}

func (s *spill) reader() io.Reader {
	if s.f == nil {
		return bytes.NewReader(s.mem)
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		die(err)
	}
	return s.f
}

// store moves the payload into the body store and returns its hash.
func (s *spill) store(dir string) string {
	hash := hex.EncodeToString(s.h.Sum(nil))
	if s.f == nil {
		s.toFile()
	}
	err := s.f.Close()
	if err == nil {
		err = storeBody(dir, s.f.Name(), hash)
	}
	os.Remove(s.f.Name())
	s.f = nil
	if err != nil {
		die(err)
	}
	return hash
}

// free drops a payload that won't be recorded.
func (s *spill) free() {
	if s.f != nil {
		s.f.Close()
		os.Remove(s.f.Name())
		s.f = nil
	}
}

// wsDir parses one direction's frames from the bytes the relay copies,
// streaming each payload.
type wsDir struct {
	rec     *wsRec
	dir     int
	hdr     []byte // the next frame's header until it is whole
	left    uint64 // payload bytes of the current frame still to come
	masked  bool
	key     [4]byte
	off     int
	fin     bool
	op      byte
	msgOp   byte
	msgComp bool
	msg     *spill // the message being assembled
	cur     *spill // where the current frame's payload goes
	infl    *inflater
	buf     []byte
}

func (d *wsDir) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		if d.left == 0 {
			b = b[d.header(b):]
			continue
		}
		k := int(min(d.left, uint64(len(b))))
		// b is the relay's buffer: unmask a copy.
		p := append(d.buf[:0], b[:k]...)
		if d.masked {
			for i := range p {
				p[i] ^= d.key[(d.off+i)&3]
			}
		}
		d.buf, d.off, d.left, b = p, d.off+k, d.left-uint64(k), b[k:]
		d.cur.Write(p)
		if d.left == 0 {
			d.end()
		}
	}
	return n, nil
}

// header takes header bytes from b and returns how many; once the header is
// whole the frame starts.
func (d *wsDir) header(b []byte) int {
	k := min(len(b), 14-len(d.hdr))
	d.hdr = append(d.hdr, b[:k]...)
	h := d.hdr
	need, i := 2, 2
	if len(h) >= 2 {
		switch h[1] & 0x7f {
		case 126:
			i = 4
		case 127:
			i = 10
		}
		need = i
		if h[1]&0x80 != 0 {
			need += 4
		}
	}
	if len(h) < need {
		return k
	}
	used := k - (len(h) - need)
	rsv1 := h[0]&0x40 != 0
	d.fin, d.op, d.masked = h[0]&0x80 != 0, h[0]&0x0f, h[1]&0x80 != 0
	d.left = uint64(h[1] & 0x7f)
	switch i {
	case 4:
		d.left = uint64(binary.BigEndian.Uint16(h[2:]))
	case 10:
		d.left = binary.BigEndian.Uint64(h[2:])
	}
	if d.masked {
		copy(d.key[:], h[i:])
	}
	d.hdr, d.off = d.hdr[:0], 0
	if d.op >= 8 {
		d.cur = d.rec.spill()
	} else {
		if d.op != 0 {
			if d.msg != nil {
				d.msg.free()
			}
			d.msg, d.msgOp, d.msgComp = nil, d.op, rsv1
		}
		if d.msg == nil {
			d.msg = d.rec.spill()
		}
		d.cur = d.msg
	}
	if d.left == 0 {
		d.end()
	}
	return used
}

// end handles a frame whose payload has all been read.
func (d *wsDir) end() {
	if d.op >= 8 {
		d.rec.save(d.dir, d.op, d.cur)
		return
	}
	if !d.fin {
		return
	}
	m := d.msg
	d.msg = nil
	if d.msgComp && d.infl != nil {
		out := d.rec.spill()
		if d.infl.inflate(m.reader(), out) == nil {
			m.free()
			m = out
		} else { // recorded compressed, as it came
			out.free()
		}
	}
	d.rec.save(d.dir, d.msgOp, m)
}

// drop frees the payloads of a message and frame the socket's end cut short.
func (d *wsDir) drop() {
	for _, s := range []*spill{d.msg, d.cur} {
		if s != nil {
			s.free()
		}
	}
}

// inflater decodes permessage-deflate in order, keeping the last 32 KB as
// the dictionary: with context takeover each message refers to earlier ones.
type inflater struct {
	noTakeover bool
	lost       bool // the window is: later messages can't be decoded
	window     []byte
	fr         io.ReadCloser
	buf        []byte
}

var deflateTail = []byte{0, 0, 0xff, 0xff, 1, 0, 0, 0xff, 0xff}

// maxWindow is how much of one message px decodes to keep the window for the
// next ones. Only the first maxDecoded bytes of it are written anywhere.
const maxWindow = 1 << 30

var errInflated = errors.New("inflates to more than px decodes")

// inflate decodes one message to out. It fails on one that inflates to more
// than maxDecoded: 1 MB on the wire can hold 1 GB, and a full disk stops px.
func (f *inflater) inflate(in io.Reader, out io.Writer) error {
	if f.lost {
		return errInflated
	}
	if f.noTakeover {
		f.window = f.window[:0]
	}
	r := io.MultiReader(in, bytes.NewReader(deflateTail))
	if f.fr == nil {
		f.fr, f.buf = flate.NewReaderDict(r, f.window), make([]byte, 32<<10)
	} else {
		f.fr.(flate.Resetter).Reset(r, f.window) // copies the dictionary
	}
	n, err := io.CopyBuffer(io.MultiWriter(out, f), io.LimitReader(f.fr, maxDecoded+1), f.buf)
	if err != nil || n <= maxDecoded {
		return err
	}
	if !f.noTakeover {
		n, err = io.CopyBuffer(f, io.LimitReader(f.fr, maxWindow), f.buf)
		f.lost = err != nil || n == maxWindow
	}
	return errInflated
}

// Write keeps the last 32 KB of the output.
func (f *inflater) Write(b []byte) (int, error) {
	f.window = append(f.window, b...)
	if len(f.window) > 32768 {
		f.window = f.window[:copy(f.window, f.window[len(f.window)-32768:])]
	}
	return len(b), nil
}

var opNames = map[int]string{0: "cont", 1: "text", 2: "binary", 8: "close", 9: "ping", 10: "pong"}

// showWS prints one line per frame, reading each payload as a stream and
// keeping only the first max characters of the output.
func showWS(db *sql.DB, dir string, r *row, max int) error {
	if r.kind != "ws" {
		return usage("request %d is not a WebSocket: px ls --ws", r.id)
	}
	rows, err := db.Query("SELECT n, dir, t_ms, opcode, len, payload, hash FROM ws_frames WHERE id=? ORDER BY n", r.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out strings.Builder
	total, frames := 0, 0
	add := func(s string) {
		if total <= max {
			out.WriteString(s)
		}
		total += utf8.RuneCountInString(s)
	}
	for rows.Next() {
		var n, t, l int64
		var d, op int
		var payload []byte
		var hash string
		if err := rows.Scan(&n, &d, &t, &op, &l, &payload, &hash); err != nil {
			return err
		}
		frames++
		arrow := ">"
		if d == 1 {
			arrow = "<"
		}
		name := opNames[op]
		if name == "" {
			name = fmt.Sprint(op)
		}
		add(fmt.Sprintf("%d  %s  +%.3fs  %s  %d  ", n, arrow, float64(t)/1000, name, l))
		switch {
		case hash != "":
			if err := streamText(dir, hash, l, add); err != nil {
				return err
			}
		case op == 8 && len(payload) >= 2:
			add(fmt.Sprintf("%d %s", binary.BigEndian.Uint16(payload), closeReason(payload[2:])))
		case isText(payload):
			add(escapeLine(string(payload)))
		default:
			add(fmt.Sprintf("[binary %s bytes, sha256 %x]", comma(len(payload)), sha256.Sum256(payload)))
		}
		add("\n")
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if frames == 0 {
		note("0 frames")
	}
	s := out.String()
	if total > max {
		s = s[:runeOffset(s, max)] + fmt.Sprintf("…+%s chars: --max %d\n", comma(total-max), total)
	}
	stdout.printf("%s", s)
	return nil
}

var escapeLine = strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace

// closeReason keeps a close frame's reason on its line, like text payloads,
// with bytes that aren't UTF-8 as \xNN.
func closeReason(b []byte) string {
	var s strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&s, `\x%02x`, b[0])
		} else {
			s.Write(b[:n])
		}
		b = b[n:]
	}
	return escapeLine(s.String())
}

// streamText adds a stored payload as text, a chunk at a time, or a binary
// summary when its first 8 KB aren't text.
func streamText(dir, hash string, l int64, add func(string)) error {
	rc, err := openBody(dir, hash)
	if err != nil {
		add("[payload missing: " + err.Error() + "]")
		return nil
	}
	defer rc.Close()
	br := bufio.NewReaderSize(rc, 64<<10)
	head, err := br.Peek(8192)
	if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
		return err
	}
	if !isText(head) {
		add(fmt.Sprintf("[binary %s bytes, sha256 %s]", comma(int(l)), hash))
		return nil
	}
	buf := make([]byte, 64<<10)
	carry := 0
	for {
		k, err := br.Read(buf[carry:])
		k += carry
		// A chunk may end inside a rune: carry its start to the next read.
		end := k
		for i := k - 1; err == nil && i >= 0 && i >= k-utf8.UTFMax; i-- {
			if utf8.RuneStart(buf[i]) {
				if !utf8.FullRune(buf[i:k]) {
					end = i
				}
				break
			}
		}
		add(escapeLine(string(buf[:end])))
		carry = copy(buf, buf[end:k])
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

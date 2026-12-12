package main

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// relay passes a WebSocket's bytes both ways untouched after the 101, while
// parsing frames for the record.
func (p *proxy) relay(w http.ResponseWriter, r *http.Request, resp *http.Response, rec *row, start time.Time, end func(string)) {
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
	wr := &wsRec{p: p, id: rec.id, start: start}
	ext := strings.ToLower(resp.Header.Get("Sec-WebSocket-Extensions"))
	out, in := &wsDir{rec: wr, dir: 0}, &wsDir{rec: wr, dir: 1}
	if strings.Contains(ext, "permessage-deflate") {
		out.infl = &inflater{noTakeover: strings.Contains(ext, "client_no_context_takeover")}
		in.infl = &inflater{noTakeover: strings.Contains(ext, "server_no_context_takeover")}
	}
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(up, io.TeeReader(brw.Reader, out))
		done <- struct{}{}
	}()
	go func() {
		io.Copy(conn, io.TeeReader(up, in))
		done <- struct{}{}
	}()
	<-done
	conn.Close()
	up.Close()
	<-done
	end("")
}

type wsRec struct {
	p     *proxy
	id    int64
	start time.Time
	mu    sync.Mutex
	n     int64
}

// save records one message (or control frame): small payloads inline,
// large ones in the body store.
func (wr *wsRec) save(dir int, op byte, payload []byte) {
	wr.mu.Lock()
	wr.n++
	n := wr.n
	wr.mu.Unlock()
	t := time.Since(wr.start).Milliseconds()
	inline, hash := payload, ""
	if len(payload) > 4096 {
		inline = nil
		sum := sha256.Sum256(payload)
		hash = hex.EncodeToString(sum[:])
		f, err := os.CreateTemp(filepath.Join(wr.p.dir, "tmp"), "ws-")
		if err != nil {
			die(err)
		}
		_, err = f.Write(payload)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = storeBody(wr.p.dir, f.Name(), hash)
		}
		os.Remove(f.Name())
		if err != nil {
			die(err)
		}
	}
	id, l := wr.id, len(payload)
	wr.p.w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ws_frames(id,n,dir,t_ms,opcode,len,payload,hash) VALUES(?,?,?,?,?,?,?,?)`, id, n, dir, t, op, l, inline, hash)
		return err
	}, nil)
}

// wsDir parses one direction's frames from the bytes the relay copies.
type wsDir struct {
	rec     *wsRec
	dir     int
	buf     []byte
	msgOp   byte
	msgComp bool
	msg     []byte
	infl    *inflater
	broken  bool
}

func (d *wsDir) Write(b []byte) (int, error) {
	if d.broken {
		return len(b), nil
	}
	d.buf = append(d.buf, b...)
	for {
		n := d.frame()
		if n == 0 {
			break
		}
		d.buf = append(d.buf[:0], d.buf[n:]...)
	}
	return len(b), nil
}

// frame handles one complete frame at the start of buf and returns its size,
// or 0 when more bytes are needed.
func (d *wsDir) frame() int {
	b := d.buf
	if len(b) < 2 {
		return 0
	}
	fin, rsv1, op := b[0]&0x80 != 0, b[0]&0x40 != 0, b[0]&0x0f
	masked, ln, h := b[1]&0x80 != 0, uint64(b[1]&0x7f), 2
	switch ln {
	case 126:
		if len(b) < 4 {
			return 0
		}
		ln, h = uint64(binary.BigEndian.Uint16(b[2:])), 4
	case 127:
		if len(b) < 10 {
			return 0
		}
		ln, h = binary.BigEndian.Uint64(b[2:]), 10
	}
	// shortcut: a frame is buffered whole; frames over 1 GB stop the record (not the relay).
	if ln > 1<<30 {
		d.broken = true
		return 0
	}
	var key []byte
	if masked {
		if len(b) < h+4 {
			return 0
		}
		key, h = b[h:h+4], h+4
	}
	if uint64(len(b)-h) < ln {
		return 0
	}
	payload := make([]byte, ln)
	copy(payload, b[h:])
	for i := range payload {
		if masked {
			payload[i] ^= key[i%4]
		}
	}
	if op >= 8 {
		d.rec.save(d.dir, op, payload)
		return h + int(ln)
	}
	if op != 0 {
		d.msgOp, d.msgComp, d.msg = op, rsv1, nil
	}
	d.msg = append(d.msg, payload...)
	if fin {
		msg := d.msg
		d.msg = nil
		if d.msgComp && d.infl != nil {
			if out, err := d.infl.inflate(msg); err == nil {
				msg = out
			}
		}
		d.rec.save(d.dir, d.msgOp, msg)
	}
	return h + int(ln)
}

// inflater decodes permessage-deflate in order, keeping the last 32 KB as
// the dictionary: with context takeover each message refers to earlier ones.
type inflater struct {
	noTakeover bool
	window     []byte
	fr         io.ReadCloser
}

var deflateTail = []byte{0, 0, 0xff, 0xff, 1, 0, 0, 0xff, 0xff}

func (f *inflater) inflate(p []byte) ([]byte, error) {
	if f.noTakeover {
		f.window = nil
	}
	in := io.MultiReader(bytes.NewReader(p), bytes.NewReader(deflateTail))
	if f.fr == nil {
		f.fr = flate.NewReaderDict(in, f.window)
	} else {
		f.fr.(flate.Resetter).Reset(in, f.window)
	}
	out, err := io.ReadAll(f.fr)
	f.window = append(f.window, out...)
	if len(f.window) > 32768 {
		f.window = append([]byte(nil), f.window[len(f.window)-32768:]...)
	}
	return out, err
}

var opNames = map[int]string{0: "cont", 1: "text", 2: "binary", 8: "close", 9: "ping", 10: "pong"}

func showWS(db *sql.DB, dir string, r *row, max int) error {
	if r.kind != "ws" {
		return usage("request %d is not a WebSocket: px ls --ws", r.id)
	}
	rows, err := db.Query("SELECT n, dir, t_ms, opcode, len, payload, hash FROM ws_frames WHERE id=? ORDER BY n", r.id)
	if err != nil {
		return err
	}
	type frame struct {
		n, t       int64
		dir, op, l int
		payload    []byte
		hash       string
	}
	var frames []frame
	for rows.Next() {
		var f frame
		if err := rows.Scan(&f.n, &f.dir, &f.t, &f.op, &f.l, &f.payload, &f.hash); err != nil {
			rows.Close()
			return err
		}
		frames = append(frames, f)
	}
	rows.Close()
	var out strings.Builder
	for _, f := range frames {
		if f.hash != "" {
			if rc, err := openBody(dir, f.hash); err == nil {
				f.payload, _ = io.ReadAll(rc)
				rc.Close()
			}
		}
		arrow := ">"
		if f.dir == 1 {
			arrow = "<"
		}
		op := opNames[f.op]
		if op == "" {
			op = fmt.Sprint(f.op)
		}
		text := ""
		switch {
		case f.op == 8 && len(f.payload) >= 2:
			text = fmt.Sprintf("%d %s", binary.BigEndian.Uint16(f.payload), f.payload[2:])
		case isText(f.payload):
			text = strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace(string(f.payload))
		default:
			sum := sha256.Sum256(f.payload)
			text = fmt.Sprintf("[binary %s bytes, sha256 %x]", comma(len(f.payload)), sum)
		}
		fmt.Fprintf(&out, "%d  %s  +%.3fs  %s  %d  %s\n", f.n, arrow, float64(f.t)/1000, op, f.l, text)
	}
	if len(frames) == 0 {
		note("0 frames")
	}
	stdout.printf("%s", cutBlock(out.String(), max))
	return nil
}

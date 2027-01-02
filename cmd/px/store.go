package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

// headers.k is id*2 for the request and id*2+1 for the response, so the
// table needs no second index. The trigger keeps countRows right when an older
// px prunes the store.
const schema = `
CREATE TABLE IF NOT EXISTS requests(
  id INTEGER PRIMARY KEY,
  seq INTEGER NOT NULL DEFAULT 0,
  start_ms INTEGER NOT NULL DEFAULT 0,
  end_ms INTEGER NOT NULL DEFAULT 0,
  label TEXT NOT NULL DEFAULT '',
  proto TEXT NOT NULL DEFAULT '',
  scheme TEXT NOT NULL DEFAULT '',
  host TEXT NOT NULL DEFAULT '',
  port INTEGER NOT NULL DEFAULT 0,
  method TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL DEFAULT '',
  query TEXT NOT NULL DEFAULT '',
  req_hash TEXT NOT NULL DEFAULT '',
  req_len INTEGER NOT NULL DEFAULT 0,
  status INTEGER NOT NULL DEFAULT 0,
  resp_hash TEXT NOT NULL DEFAULT '',
  resp_len INTEGER NOT NULL DEFAULT 0,
  ctype TEXT NOT NULL DEFAULT '',
  cenc TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'http',
  state TEXT NOT NULL DEFAULT 'pending',
  error TEXT NOT NULL DEFAULT '',
  ttfb_ms INTEGER NOT NULL DEFAULT 0,
  dur_ms INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS requests_host ON requests(host);
CREATE INDEX IF NOT EXISTS requests_start ON requests(start_ms);
CREATE INDEX IF NOT EXISTS requests_seq ON requests(seq);
CREATE INDEX IF NOT EXISTS requests_kind ON requests(kind) WHERE kind<>'http';
CREATE TABLE IF NOT EXISTS headers(k INTEGER PRIMARY KEY, raw TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS ws_frames(
  id INTEGER NOT NULL, n INTEGER NOT NULL, dir INTEGER NOT NULL, t_ms INTEGER NOT NULL,
  opcode INTEGER NOT NULL, len INTEGER NOT NULL, payload BLOB, hash TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(id, n));
CREATE TABLE IF NOT EXISTS sse_times(id INTEGER PRIMARY KEY, times TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS static_files(path TEXT PRIMARY KEY, url TEXT NOT NULL, req_id INTEGER NOT NULL, hash TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS static_versions(path TEXT NOT NULL, req_id INTEGER NOT NULL, hash TEXT NOT NULL, commit_hash TEXT NOT NULL, t_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS static_versions_path ON static_versions(path);
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v INTEGER NOT NULL);
CREATE TRIGGER IF NOT EXISTS requests_gone AFTER DELETE ON requests BEGIN UPDATE meta SET v=v+1 WHERE k='gone'; END;
`

// countRows gives the number of requests at once: COUNT(*) reads a whole index,
// 1.2 s for 2.9M requests once it has left the page cache. Ids go up by one,
// so it is the highest id less 'gone', the ids no row has anymore. Appending
// rows, as an older px does too, leaves 'gone' right. It counts only in a store
// without one, which newWriter saves.
const countRows = `SELECT COALESCE(
	max(COALESCE((SELECT MAX(id) FROM requests),0), COALESCE((SELECT v FROM meta WHERE k='max_id'),0)) - (SELECT v FROM meta WHERE k='gone'),
	(SELECT COUNT(*) FROM requests))`

func dsn(path, query string) string {
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query}).String()
}

// openWrite opens the daemon's one write connection, creating the schema.
func openWrite(dir string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(filepath.Join(dir, "px.db"),
		"_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(67108864)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// openRead opens a store read-only, as every CLI command does.
func openRead(dir string) (*sql.DB, error) {
	p := filepath.Join(dir, "px.db")
	if _, err := os.Stat(p); err != nil {
		return nil, usage("no store in %s yet: px target add %s", dir, filepath.Base(dir))
	}
	db, err := sql.Open("sqlite", dsn(p, "mode=ro&_pragma=busy_timeout(10000)"))
	if err == nil {
		db.SetMaxIdleConns(readers) // or eachRange and scan open connections over and over
	}
	return db, err
}

type row struct {
	id, seq, start, end      int64
	label, proto, scheme     string
	host                     string
	port                     int
	method, path, query      string
	reqHash                  string
	reqLen                   int64
	status                   int
	respHash                 string
	respLen                  int64
	ctype, cenc, kind, state string
	err                      string
	ttfb, dur                int64
}

const rowCols = `id,seq,start_ms,end_ms,label,proto,scheme,host,port,method,path,query,req_hash,req_len,status,resp_hash,resp_len,ctype,cenc,kind,state,error,ttfb_ms,dur_ms`

func scanRow(s interface{ Scan(...any) error }) (*row, error) {
	r := &row{}
	err := s.Scan(&r.id, &r.seq, &r.start, &r.end, &r.label, &r.proto, &r.scheme, &r.host, &r.port,
		&r.method, &r.path, &r.query, &r.reqHash, &r.reqLen, &r.status, &r.respHash, &r.respLen,
		&r.ctype, &r.cenc, &r.kind, &r.state, &r.err, &r.ttfb, &r.dur)
	return r, err
}

func getRow(db *sql.DB, id int64) (*row, error) {
	r, err := scanRow(db.QueryRow("SELECT "+rowCols+" FROM requests WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, usage("no request %d: px ls", id)
	}
	return r, err
}

// url is the request's URL as the client asked for it.
func (r *row) url() string {
	u := r.scheme + "://" + r.authority() + r.path
	if r.query != "" {
		u += "?" + r.query
	}
	return u
}

func (r *row) authority() string {
	h := r.host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if (r.scheme == "https" && r.port != 443) || (r.scheme == "http" && r.port != 80) {
		h += ":" + strconv.Itoa(r.port)
	}
	return h
}

func getHeaders(db *sql.DB, id int64, side int) string {
	var s string
	db.QueryRow("SELECT raw FROM headers WHERE k=?", id*2+int64(side)).Scan(&s)
	return s
}

// die stops the daemon when the store can't be written: forwarding traffic it
// can't record would break the promise to store everything.
func die(err error) {
	log.Printf("store write failed, exiting: %v", err)
	os.Exit(1)
}

// writer is the one goroutine that writes the store, batching every 100 ms.
type writer struct {
	db     *sql.DB
	mu     sync.Mutex
	ops    []func(*sql.Tx) error
	afters []func()
	nextID int64
	seq    int64
	rows   int64 // in requests
	closed bool
	flushc chan chan struct{}

	analyzed int64 // rows when the statistics were taken
}

func newWriter(db *sql.DB) (*writer, error) {
	w := &writer{db: db, flushc: make(chan chan struct{})}
	// px prune keeps the highest id and seq in meta, so neither is handed out
	// twice. Each MAX stands alone: beside another, SQLite reads every row for it.
	if err := db.QueryRow(`SELECT max((SELECT COALESCE(MAX(id),0) FROM requests), (SELECT COALESCE(MAX(v),0) FROM meta WHERE k='max_id')),
		max((SELECT COALESCE(MAX(seq),0) FROM requests), (SELECT COALESCE(MAX(v),0) FROM meta WHERE k='max_seq'))`).Scan(&w.nextID, &w.seq); err != nil {
		return nil, err
	}
	// Once 'gone' is there this reads no index, and saves the same value again.
	if err := db.QueryRow(countRows).Scan(&w.rows); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`INSERT INTO meta(k,v) VALUES('gone',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, w.nextID-w.rows); err != nil {
		return nil, err
	}
	w.nextID++
	// A stat starts with the row count. A new store has no such table: 0.
	db.QueryRow("SELECT CAST(stat AS INTEGER) FROM sqlite_stat1 WHERE idx='requests_host'").Scan(&w.analyzed)
	w.analyze()
	go w.loop()
	return w, nil
}

// analyze refreshes the host index's statistics when the store has grown more
// than tenfold since they were taken: SQLite plans a host filter by them, and
// ones from a tiny store make it slow. No other plan needs any, and a bare
// ANALYZE would also count headers, most of the file.
//
// It reads the whole index while commits wait: analysis_limit bounds only the
// sampling, not the row count SQLite takes first. So statistics from 100,000
// rows stay for good.
func (w *writer) analyze() {
	w.mu.Lock()
	rows := w.rows
	w.mu.Unlock()
	if rows <= 10*w.analyzed || w.analyzed >= 100_000 {
		return
	}
	w.db.Exec("PRAGMA analysis_limit=1000")
	if _, err := w.db.Exec("ANALYZE requests_host"); err == nil {
		w.analyzed = rows
	}
}

// add queues one write; after runs once it is committed.
func (w *writer) add(op func(*sql.Tx) error, after func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.ops = append(w.ops, op)
	if after != nil {
		w.afters = append(w.afters, after)
	}
}

// begin allocates the id and queues the pending row under one lock, so rows
// reach the database in id order.
func (w *writer) begin(r *row, reqHeaders string) int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	r.id = w.nextID
	w.nextID++
	if w.closed { // px is stopping: the row isn't stored
		return r.id
	}
	w.rows++
	c := *r
	w.ops = append(w.ops, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO requests(id,start_ms,label,proto,scheme,host,port,method,path,query) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			c.id, c.start, c.label, c.proto, c.scheme, c.host, c.port, c.method, c.path, c.query)
		if err == nil {
			_, err = tx.Exec(`INSERT INTO headers(k,raw) VALUES(?,?)`, c.id*2, reqHeaders)
		}
		return err
	})
	return r.id
}

// respond records the response head.
func (w *writer) respond(id int64, status int, headers string, ttfb int64, ctype, cenc, kind string) {
	w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE requests SET status=?,ctype=?,cenc=?,kind=?,ttfb_ms=? WHERE id=?`, status, ctype, cenc, kind, ttfb, id)
		if err == nil {
			_, err = tx.Exec(`INSERT OR REPLACE INTO headers(k,raw) VALUES(?,?)`, id*2+1, headers)
		}
		return err
	}, nil)
}

// trailers adds the response trailers after the response headers.
func (w *writer) trailers(id int64, raw string) {
	w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE headers SET raw=raw||? WHERE k=?`, raw, id*2+1)
		return err
	}, nil)
}

// finish records the final state and stamps seq; after runs once committed.
func (w *writer) finish(r row, times string, after func()) {
	w.add(func(tx *sql.Tx) error {
		w.seq++
		_, err := tx.Exec(`UPDATE requests SET seq=?,end_ms=?,dur_ms=?,state=?,error=?,req_hash=?,req_len=?,resp_hash=?,resp_len=? WHERE id=?`,
			w.seq, r.end, r.dur, r.state, r.err, r.reqHash, r.reqLen, r.respHash, r.respLen, r.id)
		if err == nil && times != "" {
			_, err = tx.Exec(`INSERT OR REPLACE INTO sse_times(id,times) VALUES(?,?)`, r.id, times)
		}
		return err
	}, after)
}

func (w *writer) count(key string) {
	w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO meta(k,v) VALUES(?,1) ON CONFLICT(k) DO UPDATE SET v=v+1`, key)
		return err
	}, nil)
}

// loop commits until close's last flush.
func (w *writer) loop() {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	ckpt := time.NewTicker(30 * time.Second)
	defer ckpt.Stop()
	for {
		select {
		case <-tick.C:
			w.commit()
		case <-ckpt.C:
			// TRUNCATE waits for readers; with no busy wait it just gives up.
			w.db.Exec("PRAGMA busy_timeout=0")
			w.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			w.db.Exec("PRAGMA busy_timeout=5000")
			w.analyze()
		case c := <-w.flushc:
			w.commit()
			close(c)
			return
		}
	}
}

func (w *writer) commit() {
	w.mu.Lock()
	ops, afters := w.ops, w.afters
	w.ops, w.afters = nil, nil
	w.mu.Unlock()
	if len(ops) == 0 {
		return
	}
	tx, err := w.db.Begin()
	if err != nil {
		die(err)
	}
	for _, op := range ops {
		if err := op(tx); err != nil {
			die(err)
		}
	}
	if err := tx.Commit(); err != nil {
		die(err)
	}
	for _, a := range afters {
		a()
	}
}

// close writes what is queued, refuses later writes and ends the loop.
func (w *writer) close() {
	w.mu.Lock()
	was := w.closed
	w.closed = true
	w.mu.Unlock()
	if was {
		return
	}
	c := make(chan struct{})
	w.flushc <- c
	<-c
}

// Bodies are stored once per SHA-256, zstd-compressed, as the wire bytes.

func bodyFile(dir, hash string) string {
	return filepath.Join(dir, "bodies", hash[:2], hash+".zst")
}

var encoders = sync.Pool{New: func() any {
	e, _ := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	return e
}}

// storeBody compresses src into the body store unless the hash is already there.
func storeBody(dir, src, hash string) error {
	dst := bodyFile(dir, hash)
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := encoders.Get().(*zstd.Encoder)
	enc.Reset(tmp)
	_, err = io.Copy(enc, in)
	if cerr := enc.Close(); err == nil {
		err = cerr
	}
	encoders.Put(enc)
	if err == nil {
		err = flushBody(tmp)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// flushBody makes f's bytes reach the disk before anything written after them,
// so a power cut can't leave a body under its name with bytes missing: no later
// request would write it again. The response ends only after this. On macOS Sync
// empties the drive's whole cache, 5 ms and 200 bodies a second at best; a
// barrier keeps the order for a tenth of that.
func flushBody(f *os.File) error {
	if runtime.GOOS == "darwin" {
		const barrierFsync = 85 // F_BARRIERFSYNC, which package syscall lacks
		if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), barrierFsync, 0); e == 0 {
			return nil
		} // not every file system has it
	}
	return f.Sync()
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error { return r.close() }

// openBody returns a stored body's wire bytes.
func openBody(dir, hash string) (io.ReadCloser, error) {
	f, err := os.Open(bodyFile(dir, hash))
	if err != nil {
		return nil, err
	}
	d, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		f.Close()
		return nil, err
	}
	return readCloser{d, func() error { d.Close(); return f.Close() }}, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// sink writes one streaming body to tmp/<id>.part while hashing it. The file
// is created on the first byte.
type sink struct {
	mu   sync.Mutex
	path string
	f    *os.File
	h    hashWriter
	n    int64
	done bool
}

type hashWriter interface {
	io.Writer
	Sum([]byte) []byte
}

func (s *sink) write(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || len(b) == 0 {
		return
	}
	if s.f == nil {
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			die(err)
		}
		s.f, s.h = f, sha256.New()
	}
	if _, err := s.f.Write(b); err != nil {
		die(err)
	}
	s.h.Write(b)
	s.n += int64(len(b))
}

// store moves the body into the body store and returns its hash and length.
// The .part file stays until the row that names it is committed.
func (s *sink) store(dir string) (string, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	if s.f == nil {
		return "", 0
	}
	if err := s.f.Close(); err != nil {
		die(err)
	}
	hash := hex.EncodeToString(s.h.Sum(nil))
	if err := storeBody(dir, s.path, hash); err != nil {
		die(err)
	}
	return hash, s.n
}

// recoverStore runs before listening: it stores leftover .part files as their
// rows' bodies, marks pending rows aborted and empties tmp/.
func recoverStore(db *sql.DB, dir string) error {
	tmp := filepath.Join(dir, "tmp")
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		name := e.Name()
		col := "resp"
		if strings.HasSuffix(name, ".req.part") {
			col = "req"
		} else if !strings.HasSuffix(name, ".part") {
			continue
		}
		id, err := strconv.ParseInt(name[:strings.IndexByte(name, '.')], 10, 64)
		if err != nil {
			continue
		}
		p := filepath.Join(tmp, name)
		hash, n, err := hashFile(p)
		if err != nil || n == 0 {
			continue
		}
		if err := storeBody(dir, p, hash); err != nil {
			return err
		}
		if _, err := db.Exec(fmt.Sprintf("UPDATE requests SET %s_hash=?, %s_len=? WHERE id=?", col, col), hash, n, id); err != nil {
			return err
		}
	}
	// seq stays 0 until a row is final, so its index finds the pending ones.
	if _, err := db.Exec(`UPDATE requests SET state='aborted', seq=id+max((SELECT COALESCE(MAX(seq),0) FROM requests),
		(SELECT COALESCE(MAX(v),0) FROM meta WHERE k='max_seq')) WHERE seq=0 AND state='pending'`); err != nil {
		return err
	}
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	return os.MkdirAll(tmp, 0700)
}

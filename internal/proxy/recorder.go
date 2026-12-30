package proxy

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	waiting    = 1000                 // small exchanges that wait for each of the two steps
	roomBytes  = 64 << 20             // from which on large ones make the traffic wait, for each step
	gather     = 2 * time.Millisecond // in which entries for one transaction come together
	batchSize  = 500                  // entries stored in one transaction
	batchBytes = 32 << 20             // from which on no more are added to it
	busyTries  = 6                    // of ten seconds each, while another process writes
	troubled   = time.Second          // between two tries when the history cannot be written
)

// The same tables as in python/owlpellet/history_store.py; a test there compares them.
const schema = `
CREATE TABLE IF NOT EXISTS exchanges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at REAL NOT NULL,
    source TEXT NOT NULL,
    protocol TEXT NOT NULL,
    host TEXT NOT NULL,
    port INTEGER NOT NULL,
    is_tls INTEGER NOT NULL,
    method TEXT NOT NULL,
    path TEXT NOT NULL,
    query TEXT NOT NULL,
    ext TEXT NOT NULL,
    error TEXT,
    status INTEGER,
    answered_at REAL,
    roundtrip_ms INTEGER,
    response_length INTEGER,
    request_raw BLOB NOT NULL,
    response_raw BLOB
);
CREATE INDEX IF NOT EXISTS exchanges_by_time ON exchanges (
    created_at, id, status, method, response_length, roundtrip_ms, source, protocol
);
CREATE INDEX IF NOT EXISTS exchanges_by_host ON exchanges (
    host COLLATE NOCASE, created_at, id, status, method, response_length, roundtrip_ms,
    source, protocol
);
CREATE TABLE IF NOT EXISTS origins (
    exchange_id INTEGER PRIMARY KEY,
    agent TEXT,
    repeats INTEGER,
    kind TEXT,
    part_of INTEGER,
    request_complete INTEGER,
    response_complete INTEGER
);
CREATE TABLE IF NOT EXISTS scopes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    allowlist TEXT NOT NULL,
    denylist TEXT NOT NULL
);
`

const insert = `INSERT INTO exchanges (created_at, source, protocol, host, port, is_tls, method,
path, query, ext, error, status, answered_at, roundtrip_ms, response_length, request_raw, response_raw)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

// Places of columns in insert.
const (
	columnSource   = 1
	columnError    = 10
	columnResponse = 16
)

// One that is left from an entry that somebody deleted must not cost a new one with its number.
const insertOrigin = `INSERT OR REPLACE INTO origins (exchange_id, agent, repeats, kind, part_of, request_complete,
response_complete) VALUES (?, nullif(?, ''), nullif(?, 0), nullif(?, ''), nullif(?, 0), ?, ?)`

// A history from before version 0.6.0 lacks these columns, all of them.
const (
	lacksColumns = "SELECT NOT EXISTS (SELECT 1 FROM pragma_table_info('origins') WHERE name = 'kind')"
	addColumns   = `
ALTER TABLE origins ADD COLUMN kind TEXT;
ALTER TABLE origins ADD COLUMN part_of INTEGER;
ALTER TABLE origins ADD COLUMN request_complete INTEGER;
ALTER TABLE origins ADD COLUMN response_complete INTEGER;
`
)

// origin says where a request came from, as far as that is known.
type origin struct {
	agent   string // the name its sender gave, or nothing
	repeats int64  // the entry it was made from, or 0
}

type finished struct {
	host  string
	port  int
	isTLS bool
	*exchange
	from origin
}

// record is an entry as the tables hold it.
type record struct {
	row             []any
	from            origin
	kind            string
	self, partOf    *parent
	request, answer *bool // whether they are complete
}

// recorder writes finished exchanges to the history. Full queues make the traffic wait:
// slower traffic is better than lost traffic.
type recorder struct {
	db       *sql.DB
	finished chan finished
	packed   room // of finished
	rows     chan record
	unpacked room // of rows
	stored   chan struct{}
	trouble  atomic.Pointer[sqlite.Error] // why the history cannot be written now, or nil

	mu       sync.Mutex
	sessions map[*session]struct{}
	stopped  atomic.Bool // set before the sessions end: from then on, what is not recorded is not sent
}

// room makes whoever brings more than fits wait. One that is alone always fits.
type room struct {
	turn sync.Mutex // held while waiting, so that nobody overtakes
	mu   sync.Mutex
	more sync.Cond
	held int
}

func (r *room) take(n int) {
	r.turn.Lock()
	defer r.turn.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.more.L = &r.mu; r.held > 0 && r.held+n > roomBytes; {
		r.more.Wait()
	}
	r.held += n
}

func (r *room) give(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held -= n
	r.more.Signal()
}

// openHistory opens the file, and makes it and its tables when they are missing.
func openHistory(path string) (*sql.DB, error) {
	// It holds real credentials. SQLite gives its side files the rights of this one.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = f.Chmod(0o600); err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	pragmas := url.Values{"_pragma": {"busy_timeout(10000)", "journal_size_limit(67108864)", "synchronous(NORMAL)"}, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: pragmas.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// SQLite does not wait when two processes set up a new file at once.
	for range 50 {
		// The size of the pages only counts for a new file, and only before WAL.
		if _, err = db.Exec("PRAGMA page_size = 16384; PRAGMA journal_mode = WAL;" + schema); !isBusy(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err == nil {
		err = upgrade(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// upgrade gives an older history the columns that it lacks. The version before can go on using it.
func upgrade(db *sql.DB) error {
	var lacks bool
	if err := db.QueryRow(lacksColumns).Scan(&lacks); err != nil || !lacks {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // does nothing after the commit
	// Another process may have been faster.
	if err = tx.QueryRow(lacksColumns).Scan(&lacks); err != nil || !lacks {
		return err
	}
	if _, err = tx.Exec(addColumns); err != nil {
		return err
	}
	return tx.Commit()
}

// startAt makes the next entry get at least this id. It never goes back, so a proxy that is
// started again with the same options goes on where it was.
func startAt(db *sql.DB, first int64) error {
	if first <= 1 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // does nothing after the commit
	// SQLite keeps the last id of a table with AUTOINCREMENT here, and has no row before the first.
	if _, err = tx.Exec("INSERT INTO sqlite_sequence (name, seq) SELECT 'exchanges', 0 WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'exchanges')"); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE sqlite_sequence SET seq = max(seq, ?) WHERE name = 'exchanges'", first-1); err != nil {
		return err
	}
	return tx.Commit()
}

func openRecorder(path string) (*recorder, error) {
	db, err := openHistory(path)
	if err != nil {
		return nil, err
	}
	r := &recorder{
		db: db, finished: make(chan finished, waiting), rows: make(chan record, waiting),
		stored: make(chan struct{}), sessions: map[*session]struct{}{},
	}
	var readers sync.WaitGroup
	for range runtime.NumCPU() {
		readers.Go(func() {
			for e := range r.finished {
				size, next := e.size(), e.safeRecord()
				if next.partOf != nil {
					<-next.partOf.queued // before it takes room, which the other may be waiting for
				}
				r.unpacked.take(weight(next.row))
				r.rows <- next
				if next.self != nil {
					close(next.self.queued)
				}
				r.packed.give(size)
			}
		})
	}
	go func() { readers.Wait(); close(r.rows) }()
	go r.write()
	return r, nil
}

func (r *recorder) session(agent, host string, port int, isTLS bool) *session {
	s := &session{agent: agent, host: host, port: port, isTLS: isTLS, out: r, answered: make(chan struct{}, 1)}
	s.reader = &http1{s: s}
	r.mu.Lock()
	defer r.mu.Unlock()
	s.over = r.stopped.Load()
	r.sessions[s] = struct{}{}
	return s
}

func (r *recorder) forget(s *session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessions, s)
}

// close records what is unfinished and waits until everything is stored.
func (r *recorder) close(limit time.Duration) error {
	r.stopped.Store(true)
	r.mu.Lock()
	open := make([]*session, 0, len(r.sessions))
	for s := range r.sessions {
		open = append(open, s)
	}
	r.mu.Unlock()
	go func() { // it waits when the disk is slow
		for _, s := range open {
			s.end(false, noteStopped)
		}
		close(r.finished)
	}()
	select {
	case <-r.stored:
		return r.db.Close()
	case <-time.After(limit):
		if problem := r.trouble.Load(); problem != nil {
			return fmt.Errorf("the last entries could not be recorded: %w", problem)
		}
		return errors.New("the last entries could not be recorded in time")
	}
}

func (r *recorder) write() {
	defer close(r.stored)
	batch := make([]record, 0, batchSize)
	for next := range r.rows {
		batch = append(batch[:0], next)
		size := weight(next.row)
		time.Sleep(gather) // also so that send and the index, which are other processes, get their turn
	fill:
		for len(batch) < batchSize && size < batchBytes {
			select {
			case next, ok := <-r.rows:
				if !ok {
					break fill
				}
				batch = append(batch, next)
				size += weight(next.row)
			default:
				break fill
			}
		}
		if r.insist(batch) != nil {
			// One bad entry must not cost the others.
			for i := range batch {
				if err := r.insist(batch[i : i+1]); err != nil {
					log.Printf("Could not record a request: %v", err)
				}
			}
		}
		clear(batch) // large bodies must not stay in memory until the next batch
		r.unpacked.give(size)
	}
}

// insist stores the batch, however long that takes when the history is the problem. Until
// then the traffic waits, and new connections are refused with the reason.
func (r *recorder) insist(batch []record) error {
	for {
		_, err := store(r.db, batch)
		problem := troubleOf(err)
		if before := r.trouble.Swap(problem); before == nil && problem != nil {
			log.Printf("The history cannot be written. New connections are refused until it can: %v", problem)
		} else if before != nil && problem == nil {
			log.Print("The history can be written again")
		}
		if problem == nil {
			return err
		}
		time.Sleep(troubled)
	}
}

// troubleOf is err when it is about the history, such as a full disk, and not about an entry.
func troubleOf(err error) *sqlite.Error {
	var problem *sqlite.Error
	if errors.As(err, &problem) {
		switch problem.Code() & 0xff {
		case sqlite3.SQLITE_TOOBIG, sqlite3.SQLITE_CONSTRAINT, sqlite3.SQLITE_MISMATCH:
			return nil
		}
	}
	return problem
}

// size is about what an exchange takes in memory before its answer is unpacked.
func (e finished) size() int {
	return len(e.head) + len(e.request.data) + len(e.answerHead) + len(e.answer.data)
}

// weight is about the size of an entry in memory.
func weight(row []any) int {
	size := 0
	for _, value := range row {
		if b, ok := value.([]byte); ok {
			size += len(b)
		}
	}
	return size
}

func isBusy(err error) bool {
	var problem *sqlite.Error
	return errors.As(err, &problem) && problem.Code()&0xff == sqlite3.SQLITE_BUSY
}

// store keeps all of the batch or nothing, and returns the ids.
func store(db *sql.DB, batch []record) (ids []int64, err error) {
	ids, err = storeOnce(db, batch)
	for try := 1; try < busyTries && isBusy(err); try++ {
		ids, err = storeOnce(db, batch)
	}
	return ids, err
}

func storeOnce(db *sql.DB, batch []record) ([]int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // does nothing after the commit
	stmt, err := tx.Prepare(insert)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	origins, err := tx.Prepare(insertOrigin)
	if err != nil {
		return nil, err
	}
	defer origins.Close()
	ids := make([]int64, len(batch))
	for i, e := range batch {
		done, err := stmt.Exec(e.row...)
		if err != nil {
			return nil, err
		}
		if ids[i], err = done.LastInsertId(); err != nil {
			return nil, err
		}
		var partOf int64
		if e.partOf != nil {
			partOf = e.partOf.id
		}
		if _, err = origins.Exec(ids[i], e.from.agent, e.from.repeats, e.kind, partOf, e.request, e.answer); err != nil {
			return nil, err
		}
		if e.self != nil {
			e.self.id = ids[i]
		}
	}
	return ids, tx.Commit()
}

// safeRecord gives up the answer when it cannot be read, not the entry and not the proxy.
func (e finished) safeRecord() (found record) {
	defer func() {
		if problem := recover(); problem != nil {
			log.Printf("Could not read an answer of %s: %v", e.host, problem)
			e.answer, e.trailer = kept{lacks: true}, nil
			e.notes = append(e.notes, "the body of the answer could not be read")
			found = e.record()
		}
	}()
	return e.record()
}

// record is the exchange as the history holds it. The request is what was sent; the answer
// is without the framing of chunks and without compression, so that it can be searched.
func (e finished) record() record {
	notes, came := e.notes, e.answer
	if e.request.cut {
		notes = append(notes, noteCut)
	}
	path, query, _ := strings.Cut(e.path, "?")
	path = text(path)
	var status, answered, roundtrip, length, answer any
	answers := !e.answerStart.IsZero()
	if answers {
		body, whole, open := unpacked(e.answer.data, e.encoding)
		if !open {
			// Not with its value: a note must not say what a target wants it to say. Nothing is missing
			// for that alone, and all answers of a site can be like this.
			notes = append(notes, "the body of the answer could not be unpacked completely, see its Content-Encoding")
		}
		if came.cut = came.cut || !whole; came.cut {
			notes = append(notes, "only the beginning of the response body was recorded")
		}
		head := e.answerHead
		if len(e.trailer) > 0 {
			fields := bytes.TrimSuffix(bytes.TrimSuffix(head, []byte("\n")), []byte("\r")) // without the empty line
			head = slices.Concat(fields, e.trailer, head[len(fields):])
		}
		raw := append(append(make([]byte, 0, len(head)+len(body)), head...), body...)
		status, answered, length, answer = e.status, seconds(e.answerEnd), len(raw), raw
		if !e.requestEnd.IsZero() {
			roundtrip = max(0, e.answerStart.Sub(e.requestEnd).Milliseconds())
		}
	}
	var problem any
	if len(notes) > 0 {
		problem = text(strings.Join(notes, "; "))
	}
	request := append(append(make([]byte, 0, len(e.head)+len(e.request.data)), e.head...), e.request.data...)
	return record{
		row: []any{
			seconds(e.created), "proxy", e.protocol, text(strings.Trim(e.host, "[]")), e.port, e.isTLS,
			text(e.method), path, text(query), extension(path), problem,
			status, answered, roundtrip, length, request, answer,
		},
		from: e.from, kind: e.kind, self: e.self, partOf: e.partOf,
		// An entry with nothing but an answer has no request that could be complete.
		request: e.request.complete(!answers || len(request) > 0), answer: came.complete(answers),
	}
}

func seconds(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

// text makes any bytes readable. Bytes that are no UTF-8 are shown as \xff.
func text(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var out strings.Builder
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&out, `\x%02x`, s[0])
		} else {
			out.WriteString(s[:n])
		}
		s = s[n:]
	}
	return out.String()
}

// extension is the part of the file name after its last dot, as in history_store.py.
func extension(path string) string {
	name := strings.TrimRight(path, "/")
	name = strings.TrimLeft(name[strings.LastIndexByte(name, '/')+1:], ".")
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[i+1:]
	}
	return ""
}

package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	framing2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

const (
	// moreTime is how long an answer nobody asked for is waited for.
	moreTime = time.Second
	// maxExchanges is how many exchanges of one request are recorded. A target can send
	// answers nobody asked for without end.
	maxExchanges = 20
)

// Signs of a request that may reach the target as two: an encoded line break, another
// request in the body, or a header that decides where a request ends.
var maySplit = regexp.MustCompile(`(?ims)%(?:25)*(?:0|u000)[ad]|%(?:25)*e5%(?:25)*98%(?:25)*8[ad]` +
	`|\sHTTP/\d.*\sHTTP/\d|transfer.?encoding|^(?:upgrade|expect|connection)[ \t]*:`)

// Outcome is what became of a request. Without a response, Error says why none came.
type Outcome struct {
	ID        int64  `json:"id"`
	Error     string `json:"error,omitempty"`
	Note      string `json:"note,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Response  []byte `json:"response,omitempty"`
	// Whether the history has all of them. Left out when nobody knows.
	RequestComplete  *bool `json:"request_complete,omitempty"`
	ResponseComplete *bool `json:"response_complete,omitempty"`
	// Stopped is the signal that came before the entry was stored, if one did. It has not ended
	// the program yet.
	Stopped os.Signal `json:"-"`
}

// SendOptions say where a request goes and where it is recorded.
type SendOptions struct {
	History  string        // SQLite file for the recorded traffic
	Target   string        // host:port to send to
	TLS      bool          // speak TLS with the target
	OwnPort  int           // port of the proxy, which is no target
	Upstream string        // host:port of an HTTP proxy that is the way out, or nothing
	Limit    time.Duration // how long to wait for the answer
	Agent    string        // who sends it, or nothing
	Repeats  int64         // the entry of the history it was made from, or 0
}

// Send sends exactly these bytes and records the exchange.
func Send(request []byte, options SendOptions) (Outcome, error) {
	host, port, err := splitAddress(options.Target, 0)
	if err != nil || port == 0 {
		return Outcome{}, errors.Join(errors.New("the target has to be HOST:PORT"), err)
	}
	if len(request) == 0 {
		return Outcome{}, errors.New("there is no request to send")
	}
	if options.Agent != "" && !agentName.MatchString(options.Agent) {
		return Outcome{}, fmt.Errorf("nothing was sent, %q is no name for an agent: it has up to 64 letters, digits, dots, - and _", options.Agent)
	}
	p := newProxy(nil, newCollector(), options.OwnPort)
	p.upstream = options.Upstream
	db, err := openHistory(options.History) // before anything is sent, which must not happen in vain
	if err != nil {
		return Outcome{}, fmt.Errorf("nothing was sent, the history cannot be opened: %w", err)
	}
	defer db.Close()
	if options.Repeats != 0 {
		var known bool
		if err = db.QueryRow("SELECT EXISTS (SELECT 1 FROM exchanges WHERE id = ?)", options.Repeats).Scan(&known); err != nil {
			return Outcome{}, fmt.Errorf("nothing was sent, the history cannot be read: %w", err)
		}
		if !known {
			return Outcome{}, fmt.Errorf("nothing was sent, there is no entry %d that it could repeat", options.Repeats)
		}
	}
	exchanges, left, elapsed, release := p.send(host, port, options.TLS, request, options.Limit)
	defer release()
	found, err := keep(db, exchanges, left, origin{options.Agent, options.Repeats})
	if err != nil {
		return Outcome{}, err
	}
	found.ElapsedMS = elapsed.Milliseconds()
	found.Stopped = release()
	return found, nil
}

// newCollector is a recorder that keeps the finished exchanges in memory.
func newCollector() *recorder {
	return &recorder{finished: make(chan finished), sessions: map[*session]struct{}{}}
}

// keep stores the exchanges. The first one is the outcome, the others are named in its note,
// with the number of those that were left out.
func keep(db *sql.DB, exchanges []finished, left int, from origin) (Outcome, error) {
	var found Outcome
	var notes, interim, more []string
	for i, e := range exchanges {
		entry := e.safeRecord()
		entry.row[columnSource], entry.from = "replay", from
		// One by one: an odd answer nobody asked for must not cost the first exchange.
		ids, err := store(db, []record{entry})
		if err != nil {
			return Outcome{}, fmt.Errorf("the request was sent, but could not be recorded: %w", err)
		}
		id := ids[0]
		if i > 0 {
			if e.kind == kindInterim {
				interim = append(interim, fmt.Sprint(id))
			} else {
				more = append(more, fmt.Sprint(id))
			}
			continue
		}
		found.ID, found.RequestComplete, found.ResponseComplete = id, entry.request, entry.answer
		problem, _ := entry.row[columnError].(string)
		answered := false
		if found.Response, answered = entry.row[columnResponse].([]byte); !answered {
			found.Error = cmp.Or(problem, "the target gave no answer")
		} else if problem != "" {
			notes = append(notes, problem)
		}
	}
	if len(interim) > 0 {
		notes = append(notes, "the target sent an interim answer first, see the history entry "+strings.Join(interim, " and "))
	}
	if len(more) > 0 {
		notes = append(notes, "more than one exchange happened on this connection, see the history entries "+strings.Join(more, ", "))
	}
	if left > 0 {
		notes = append(notes, fmt.Sprintf("%d more were not recorded", left))
	}
	found.Note = strings.Join(notes, "; ")
	return found, nil
}

// send sends the request as it is and returns what happened, the exchange itself first, and
// how many exchanges were left out. The time ends with the answer. Nobody can stop the program
// until release is called: the target may have the request, so it gets an entry first.
func (p *proxy) send(host string, port int, isTLS bool, request []byte, limit time.Duration) (exchanges []finished, left int, elapsed time.Duration, release func() os.Signal) {
	var collecting sync.WaitGroup
	collecting.Go(func() {
		for e := range p.out.finished {
			p.out.packed.give(e.size())
			if len(e.head) > 0 && len(exchanges) > 0 && len(exchanges[0].head) == 0 {
				exchanges = slices.Insert(exchanges, 0, e) // an answer nobody asked for can end before it
			} else {
				exchanges = append(exchanges, e)
			}
			if len(exchanges) > maxExchanges {
				exchanges, left = exchanges[:maxExchanges], left+1
			}
		}
	})
	var notes []string
	elapsed, release = p.exchange(host, port, isTLS, request, limit, func(note string) { notes = append(notes, note) })
	close(p.out.finished)
	collecting.Wait()
	if len(exchanges) > 0 {
		exchanges[0].notes = append(exchanges[0].notes, notes...)
	}
	return exchanges, left, elapsed, release
}

// exchange calls differs with everything that did not reach the target as it is written.
func (p *proxy) exchange(host string, port int, isTLS bool, request []byte, limit time.Duration, differs func(string)) (elapsed time.Duration, release func() os.Signal) {
	begun := time.Now()
	conn, protocol, err := p.open(host, port, isTLS, wantsHTTP2(request))
	s := p.out.session("", host, port, isTLS)
	if err != nil {
		s.unread(request, begun, err.Error())
		var by stoppedBy
		_ = errors.As(err, &by)
		return time.Since(begun), func() os.Signal { return by.Signal }
	}
	defer conn.Close()
	begun = time.Now()
	// Closing ends everything that waits, also a write to a target that does not read.
	end := time.AfterFunc(limit, func() { conn.Close() })
	defer end.Stop()
	stopped, release := UntilStopped()
	defer context.AfterFunc(stopped, func() { conn.Close() })()
	reason := func(err error, elapsed time.Duration) string {
		if stopped.Err() != nil {
			return "stopped before the answer was complete; the request may have reached the target"
		}
		return reasonOf(err, limit, elapsed)
	}
	over := func(whole bool, err error) {
		s.end(whole, reason(err, elapsed))
		if s.newest.IsZero() { // for example when the target closed the connection at once
			s.unread(request, begun, reason(err, elapsed))
		}
	}
	if protocol == "h2" {
		next := newHTTP2(s)
		next.noPush = true
		s.reader = next
		err = sendHTTP2(&watched{conn, s}, request, isTLS, differs)
		elapsed = time.Since(begun)
		over(err == nil, err)
		return elapsed, release
	}
	if wantsHTTP2(request) {
		line, rest, _ := bytes.Cut(request, []byte("\n"))
		request = slices.Concat(line[:bytes.LastIndexByte(line, ' ')], []byte(" HTTP/1.1\r\n"), rest)
		differs("the target does not speak HTTP/2, so the request was sent as HTTP/1.1")
	}
	s.see(true, request)
	s.clientStopped() // whatever its head says, there is no more of it
	written := make(chan int, 1)
	go func() { // the target may answer before it has read everything
		n, _ := conn.Write(request)
		written <- n
	}()
	defer func() {
		conn.Close()
		if n := <-written; n < len(request) {
			differs(fmt.Sprintf("the target took only the first %d of the %d bytes of the request", n, len(request)))
		}
	}()
	surplus, err := readAnswers(&watched{conn, s}, s)
	elapsed = time.Since(begun)
	if err == nil && (surplus || maySplit.Match(request)) && end.Reset(moreTime) {
		_, err = io.Copy(io.Discard, &watched{conn, s})
		s.end(err == nil, "") // an error is also the end of that time
		return elapsed, release
	}
	over(errors.Is(err, io.EOF) && elapsed < limit, err)
	return elapsed, release
}

// unread records a request that was not sent, or that has only empty lines. All of it is one
// entry, whatever its head says.
func (s *session) unread(request []byte, begun time.Time, reason string) {
	end := headEnd(request, 0)
	if end < 0 {
		end = len(request)
	}
	e := &exchange{protocol: "http1", created: begun, head: request[:end:end], requestDone: true, notes: []string{reason}}
	e.method, e.path = requestLine(e.head)
	e.request.add(request[end:])
	s.finish(e)
}

func reasonOf(err error, limit, elapsed time.Duration) string {
	switch {
	case err != nil && elapsed >= limit:
		return fmt.Sprintf("no complete answer within %s; the request may have reached the target", limit)
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return noteTargetLeft
	}
	return err.Error()
}

// open connects as a client would that sends this request.
func (p *proxy) open(host string, port int, isTLS, two bool) (halfCloser, string, error) {
	target, err := p.dial(host, port)
	if err != nil {
		return nil, "", err
	}
	if !isTLS {
		return target, map[bool]string{true: "h2"}[two], nil
	}
	hello := &tls.ClientHelloInfo{SupportedProtos: []string{"http/1.1"}}
	if two {
		hello.SupportedProtos = []string{"h2", "http/1.1"}
	}
	if net.ParseIP(host) == nil {
		hello.ServerName = host
	}
	return p.secure(target, p.address(target, host, port), hello)
}

// watched shows a session what is read from a target.
type watched struct {
	halfCloser
	s *session
}

func (w *watched) Read(b []byte) (int, error) {
	n, err := w.halfCloser.Read(b)
	if n > 0 {
		w.s.see(false, b[:n])
	}
	return n, err
}

// readAnswers reads until every request has an answer. It ends with io.EOF when the target
// closes the connection, which can be the end of an answer. Bytes after the last complete
// request are surplus.
func readAnswers(from io.Reader, s *session) (surplus bool, err error) {
	buffer := make([]byte, 32<<10)
	for {
		done, surplus := s.satisfied()
		if done {
			return surplus, nil
		}
		if _, err := from.Read(buffer); err != nil {
			return false, err
		}
	}
}

// satisfied reports whether nothing more has to come: also when the target has answered a
// request that is not complete.
func (s *session) satisfied() (done, surplus bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.reader.(*http1)
	if s.over || s.switched || !ok || h.answers == 0 {
		return s.over || s.switched, false
	}
	surplus = len(h.waiting) == 1 && h.waiting[0] == h.sending && !h.requestHead
	return surplus || len(h.waiting) == 0, surplus
}

// --- HTTP/2 ---

func wantsHTTP2(request []byte) bool {
	line, _, _ := bytes.Cut(request, []byte("\n"))
	line = bytes.TrimRight(line, "\r")
	return bytes.HasSuffix(line, []byte(" HTTP/2")) || bytes.HasSuffix(line, []byte(" HTTP/2.0"))
}

// requestFieldsOf turns a request written like HTTP/1 into the fields of HTTP/2. Headers that
// HTTP/2 forbids stay in: whoever writes them wants to know what the target does with them.
func requestFieldsOf(head []byte, scheme string, differs func(string)) []hpack.HeaderField {
	method, path := requestLine(head)
	authority := ""
	var others []hpack.HeaderField
	for i, line := range strings.Split(string(head), "\n") {
		written, value, ok := strings.Cut(strings.TrimRight(line, "\r"), ":")
		name := strings.ToLower(strings.TrimSpace(written))
		if i == 0 {
			continue
		}
		if !ok || name == "" {
			if strings.TrimSpace(line) != "" {
				differs(fmt.Sprintf("HTTP/2 cannot carry the line %.80q, so it was not sent", strings.TrimRight(line, "\r")))
			}
			continue
		}
		if len(name) != len(written) {
			differs(fmt.Sprintf("the header %.80q was sent as %.80q", written, name))
		}
		value = strings.Trim(value, " \t")
		if name == "host" && authority == "" {
			authority = value
			continue
		}
		others = append(others, hpack.HeaderField{Name: name, Value: value})
	}
	return append([]hpack.HeaderField{
		{Name: ":method", Value: method}, {Name: ":scheme", Value: scheme},
		{Name: ":authority", Value: authority}, {Name: ":path", Value: path},
	}, others...)
}

// seen shows a session what a client writes.
type seen struct{ s *session }

func (w seen) Write(b []byte) (int, error) {
	w.s.see(true, b)
	return len(b), nil
}

// sendHTTP2 sends the request as the only stream of a connection and reads its answer.
func sendHTTP2(conn *watched, request []byte, isTLS bool, differs func(string)) error {
	const stream, window = 1, 1 << 30
	head, body := request, []byte(nil)
	if end := headEnd(request, 0); end >= 0 {
		head, body = request[:end], request[end:]
	}
	scheme := "http"
	if isTLS {
		scheme = "https"
	}
	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	for _, field := range requestFieldsOf(head, scheme, differs) {
		if err := encoder.WriteField(field); err != nil {
			return err
		}
	}
	size := 16384
	writeFields := func(framer *framing2.Framer) (err error) {
		for i, part := range slices.Collect(slices.Chunk(block.Bytes(), size)) {
			last := (i+1)*size >= block.Len()
			if i == 0 {
				err = framer.WriteHeaders(framing2.HeadersFrameParam{StreamID: stream, BlockFragment: part, EndStream: len(body) == 0, EndHeaders: last})
			} else if err == nil {
				err = framer.WriteContinuation(stream, last, part)
			}
		}
		return err
	}
	// The entry holds all of the request, whatever the target takes of it.
	entry := framing2.NewFramer(seen{conn.s}, nil)
	err := writeFields(entry)
	for rest := body; err == nil && len(rest) > 0; {
		n := min(len(rest), size)
		err = entry.WriteData(stream, n == len(rest), rest[:n])
		rest = rest[n:]
	}
	if err != nil {
		return err
	}
	whole := len(body)
	defer func() {
		if len(body) > 0 {
			differs(fmt.Sprintf("only the first %d of the %d bytes of the body were sent", whole-len(body), whole))
		}
	}()
	if _, err := io.WriteString(conn, preface); err != nil {
		return err
	}
	framer := framing2.NewFramer(conn, conn)
	framer.SetMaxReadFrameSize(1<<24 - 1)
	if err := cmp.Or(
		framer.WriteSettings(framing2.Setting{ID: framing2.SettingEnablePush, Val: 0}, framing2.Setting{ID: framing2.SettingInitialWindowSize, Val: window}),
		framer.WriteWindowUpdate(0, window),
		writeFields(framer),
	); err != nil {
		return err
	}
	// What the target lets us send: on the connection, on the stream, and for new streams.
	all, one, initial := int64(65535), int64(65535), int64(65535)
	ends, stopped := false, false // whether the header fields of the answer are the end of it, and whether the target takes no more
	for {
		for !stopped && len(body) > 0 && all > 0 && one > 0 {
			n := int(min(int64(len(body)), all, one, int64(size)))
			if err := framer.WriteData(stream, n == len(body), body[:n]); err != nil {
				stopped = true // the answer may be there already
				break
			}
			body, all, one = body[n:], all-int64(n), one-int64(n)
		}
		frame, err := framer.ReadFrame()
		if err != nil {
			return err
		}
		switch f := frame.(type) {
		case *framing2.SettingsFrame:
			if f.IsAck() {
				continue
			}
			if v, ok := f.Value(framing2.SettingInitialWindowSize); ok {
				one, initial = one+int64(v)-initial, int64(v)
			}
			if v, ok := f.Value(framing2.SettingMaxFrameSize); ok && v >= 1<<14 && v < 1<<24 {
				size = int(v)
			}
			err = framer.WriteSettingsAck()
		case *framing2.PingFrame:
			if !f.IsAck() {
				err = framer.WritePing(true, f.Data)
			}
		case *framing2.WindowUpdateFrame:
			if f.StreamID == 0 {
				all += int64(f.Increment)
			} else {
				one += int64(f.Increment)
			}
		case *framing2.RSTStreamFrame:
			return fmt.Errorf("the target ended the request with the HTTP/2 error %s", f.ErrCode)
		case *framing2.GoAwayFrame:
			if f.ErrCode != framing2.ErrCodeNo || f.LastStreamID < stream {
				return fmt.Errorf("the target ended the connection with the HTTP/2 error %s", f.ErrCode)
			}
		}
		if err != nil {
			return err
		}
		header := frame.Header()
		if header.StreamID != stream {
			continue
		}
		complete := false
		switch header.Type {
		case framing2.FrameData:
			complete = header.Flags.Has(framing2.FlagDataEndStream)
		case framing2.FrameHeaders:
			ends = header.Flags.Has(framing2.FlagHeadersEndStream)
			complete = ends && header.Flags.Has(framing2.FlagHeadersEndHeaders)
		case framing2.FrameContinuation:
			complete = ends && header.Flags.Has(framing2.FlagContinuationEndHeaders)
		}
		if complete {
			return nil
		}
	}
}

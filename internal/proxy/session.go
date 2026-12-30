package proxy

import (
	"bytes"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// kept is the recorded beginning of something that may be endless.
type kept struct {
	data []byte
	cut  bool

	lacks bool // a part of the request or the answer is missing, also of its head
	open  bool // nobody can say where it ends
}

// complete is nil when nobody knows, or when there is nothing of which that could be said.
func (k *kept) complete(there bool) *bool {
	lacks := k.cut || k.lacks
	if !there || k.open && !lacks {
		return nil
	}
	return new(!lacks)
}

func (k *kept) add(p []byte) {
	room := max(0, bodyLimit-len(k.data)) // a packed message may already hold more
	if len(p) > room {
		p, k.cut = p[:room], true
	}
	if need := len(k.data) + len(p); need > cap(k.data) && need > 64<<10 {
		// Doubling, where append grows by a quarter and copies a long body over and over.
		grown := make([]byte, len(k.data), max(need, min(2*cap(k.data), bodyLimit)))
		copy(grown, k.data)
		k.data = grown
	}
	k.data = append(k.data, p...)
}

// What an entry is. The Python side reads request and websocket from its method and protocol, so
// they are only said where these do not tell.
const (
	kindRequest  = "request"
	kindInterim  = "interim"
	kindLateBody = "late_body"
	kindUnasked  = "unasked"
	kindOther    = "other_protocol"
)

// parent is an entry that others belong to, such as the messages of a WebSocket.
type parent struct {
	queued chan struct{} // closed once it stands in line, so that what belongs to it is stored after it
	id     int64         // 0 until it is stored; only whoever stores entries uses it
}

// exchange is one request and its answer, while they pass.
type exchange struct {
	protocol, method, path string

	kind   string  // or nothing, see above
	self   *parent // when others belong to it
	partOf *parent // the one that it belongs to

	created, requestEnd time.Time
	head                []byte // of the request
	request             kept   // its body, exactly as sent
	requestDone         bool
	broken              bool // the client stopped sending within it, or nobody knows where it ends
	pushed              bool // the target made it up, see framePush
	headCut             bool // some header fields are missing
	expects             bool // the client waits for "100 Continue" before it sends the body

	answerStart, answerEnd time.Time
	status                 int
	answerHead             []byte
	trailer                []byte
	answer                 kept // the body without the framing of chunks
	answerDone             bool

	encoding string
	notes    []string

	interim *exchange // the answers before the real one, such as 103
	early   bool      // whether there was one, also if it is not kept
}

// Most interim answers only say that the client may send the body. A second one says nothing more,
// but Perl's LWP takes it for the real one.
var onlyContinue = regexp.MustCompile(`(?i)^HTTP/\d\S* 100(?: (?:Continue)?)?\r?\n(?:Content-Length: *0\r?\n)?\r?\n$`)

// asParent is for those that belong to e. The first call has to come before e is finished.
func (e *exchange) asParent() *parent {
	if e.self == nil {
		e.self = &parent{queued: make(chan struct{})}
	}
	return e.self
}

// before keeps an answer that came before the real one: curl can show it, and Python takes any
// but 100 for the real one. If it is not clear where it ends, some clients saw a real one in it.
func (e *exchange) before(status int, head []byte, clear bool, now time.Time) {
	again := e.early
	e.early = true
	switch first := e.interim; {
	case !again && onlyContinue.Match(head):
		return
	case first == nil:
		// Only the entry of the real answer has the request. This one has no method, so that nobody
		// takes it for a request.
		e.interim = &exchange{kind: kindInterim, protocol: e.protocol, path: e.path, created: now,
			requestDone: true, pushed: e.pushed, answerStart: now, answerEnd: now, status: status, answerHead: head}
	case len(first.answer.data) < headLimit:
		first.answer.add(head)
	default:
		first.answer.cut = true
	}
	if !clear {
		e.interim.notes = []string{noteEnds}
	}
}

// observer reads a copy of what passes in one connection.
type observer interface {
	fromClient(p []byte, now time.Time)
	fromTarget(p []byte, now time.Time)
	// closed is called once, with the reason why unfinished exchanges are unfinished.
	closed(targetEnded bool, reason string, now time.Time)
}

// session records one connection to a target. It only reads: whatever happens here,
// the bytes pass unchanged.
type session struct {
	agent string // the name of the client, or nothing
	host  string
	port  int
	isTLS bool
	out   *recorder

	mu     sync.Mutex
	reader observer
	over   bool
	newest time.Time // when the last entry began
	// Whether the target has said anything, and whether both sides left HTTP/1.
	spoke, switched bool
	answered        chan struct{} // gets a value when the target has said something
}

// begins is the time of a new entry. What came in one packet keeps its order in the history.
func (s *session) begins(now time.Time) time.Time {
	if now.UnixMicro() <= s.newest.UnixMicro() {
		now = s.newest.Add(time.Microsecond)
	}
	s.newest = now
	return now
}

// progress is how much of its last answer a client may have seen.
type progress int

const (
	nothing     progress = iota
	onlyInterim          // which some clients take for the whole answer
	headed
	complete // and the request is complete, too
)

// state says how far the last request is, and whether both sides left HTTP/1.
func (s *session) state() (seen progress, switched bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.reader.(*http1)
	switch {
	case s.over || ok && len(h.waiting) == 0 && h.sending == nil:
		seen = complete
	case !ok:
	case len(h.waiting) == 0 || h.answerHead && h.waiting[len(h.waiting)-1] == h.answering:
		seen = headed
	case h.taken:
		seen = onlyInterim
	}
	return seen, s.switched
}

// clientGoesOn is called when the client asks for another target. It reports whether the client
// has seen the end of the last answer, though none was seen here.
func (s *session) clientGoesOn() (seen bool) {
	s.guarded(func(now time.Time) {
		if h, ok := s.reader.(*http1); ok {
			seen = h.clientGoesOn(now)
		}
	})
	return seen
}

func (s *session) hasAnswered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spoke
}

// see reports whether p is recorded: after the end of the session it is not.
func (s *session) see(fromClient bool, p []byte) (recorded bool) {
	s.guarded(func(now time.Time) {
		recorded = true
		if fromClient {
			s.reader.fromClient(p, now)
		} else {
			s.spoke = true
			s.reader.fromTarget(p, now)
		}
	})
	if !fromClient {
		select {
		case s.answered <- struct{}{}:
		default:
		}
	}
	return recorded
}

func (s *session) end(targetEnded bool, reason string) {
	s.guarded(func(now time.Time) {
		s.over = true
		s.reader.closed(targetEnded, reason, now)
	})
	s.out.forget(s)
}

// guarded keeps an error in reading the copy away from the traffic.
func (s *session) guarded(read func(time.Time)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return
	}
	defer func() {
		if problem := recover(); problem != nil {
			log.Printf("Could not read a connection to %s: %v", s.host, problem)
			s.over = true
			const reason = "the rest of this connection could not be read"
			s.finish(&exchange{protocol: "http1", created: time.Now(), requestDone: true, request: kept{open: true}, notes: []string{reason}})
			defer func() { _ = recover() }()
			s.reader.closed(false, reason, time.Now())
		}
	}()
	read(time.Now())
}

// clientStopped is called when the client sends nothing more but still waits for answers. A
// request that is not complete then gets the notes. Without any, it was meant to be like that.
func (s *session) clientStopped(notes ...string) {
	s.guarded(func(time.Time) {
		h, ok := s.reader.(*http1)
		if !ok || h.sending == nil {
			return
		}
		e, meant := h.sending, len(notes) == 0
		if !e.broken {
			e.broken, e.request.lacks = true, !meant
			e.notes = append(e.notes, notes...)
		}
		e.request.open = e.request.open && !meant
	})
}

func (s *session) finish(e *exchange) {
	first := e.interim
	if first != nil && e.answerStart.IsZero() {
		// The real one is missing, if the target did not mean this to be all.
		first.answer.lacks, first.answer.open = e.answer.lacks || !e.answerDone, e.answer.open
		e.status, e.answerHead, e.answer, e.answerStart, e.answerEnd = first.status, first.answerHead, first.answer, first.answerStart, first.answerEnd
		e.notes = append(e.notes, first.notes...)
		first = nil
	}
	if first != nil {
		first.partOf = e.asParent()
	}
	if !e.requestDone && !e.broken {
		e.notes, e.request.lacks = append(e.notes, noteIncomplete), true
	}
	if e.kind == "" && e.method == "" && len(e.head) > 0 {
		e.kind = kindRequest // as when the client left within its first line
	}
	from := origin{agent: s.agent}
	if e.pushed {
		from.agent = ""
	}
	f := finished{s.host, s.port, s.isTLS, e, from}
	s.out.packed.take(f.size())
	s.out.finished <- f
	if first != nil {
		first.notes = append(first.notes, noteInterim)
		s.finish(first)
	}
}

// sealed is a connection that could not be opened. Only that it was there is recorded.
type sealed struct {
	s      *session
	e      *exchange
	passed bool // whether the target got anything of it
}

func (c *sealed) fromClient([]byte, time.Time) { c.passed = true }
func (*sealed) fromTarget([]byte, time.Time)   {}
func (c *sealed) closed(_ bool, reason string, _ time.Time) {
	note := "the connection was passed on unread"
	if !c.passed {
		note = "the connection could not be passed on: " + reason
	}
	c.e.notes = append(c.e.notes, note)
	c.s.finish(c.e)
}

// --- HTTP/1 ---

const (
	noteClientLeft = "the client left before the exchange ended"
	noteTargetLeft = "the target closed the connection before the exchange ended"
	noteStopped    = "the proxy stopped before the exchange ended"
	noteEnds       = "clients may see different ends of this answer"
	noteGoesOn     = "the end of the answer is not clear, it was taken to be where the client sent its next request"
	noteInterim    = "an interim answer, the real one to this request has an entry of its own"
	noteLateBody   = "the body of a request that the target had already refused, the request has an entry of its own" // also in backend.py

	// With one of these, why_not_repeatable in python/owlpellet/backend.py refuses to send a
	// request again, as a part of it is missing in the history.
	noteBroken     = "the client stopped sending within the request"
	noteIncomplete = "the request is not complete"
)

var noteCut = fmt.Sprintf("only the first %d bytes of the request body were recorded", bodyLimit)

var prefaceHead = []byte("PRI * HTTP/2.0\r\n\r\n")

type http1 struct {
	s *session

	sending     *exchange // the request that is not complete
	requestHead bool      // whether its head is complete
	requestBody framing

	waiting []*exchange // without a complete answer, oldest first

	answering  *exchange
	partHead   []byte // a head that is not complete
	answerHead bool
	answerBody framing

	// Whether the client may have taken an interim answer for the real one, as Python does with
	// any but 100, or may have seen a real one in it. If so, it can go on before the real one ends.
	taken bool

	answers int // complete ones

	// For the body of a request that the target refused before it came: Go sends it all the same,
	// while curl can go on with the next request. requestBody still says where it ends.
	refused *exchange

	early []byte // what the target sent before the client said anything
	begun bool
}

// nextRequest is only the beginning of a request line, as the rest can come later.
var nextRequest = regexp.MustCompile(`^[\r\n]*[A-Z][A-Z-]* (?:/|http|\* HTTP/)`)

// isLate tells the body of a refused request from the next request.
func (h *http1) isLate(p []byte) bool {
	body := h.requestBody // a copy, only to see whether p can be a part of it
	body.take(p, func([]byte) {})
	return body.kind != untilClose && !nextRequest.Match(p)
}

func (h *http1) fromClient(p []byte, now time.Time) {
	if !h.begun {
		h.begun = true
		if early := h.early; early != nil {
			h.early = nil
			defer func() { h.s.reader.fromTarget(early, now) }()
		}
	}
	for len(p) > 0 {
		if late := h.refused; late != nil {
			if h.refused = nil; h.isLate(p) {
				late.created = h.s.begins(now)
				h.sending = late
			}
		}
		if h.sending == nil {
			if p[0] == '\r' || p[0] == '\n' {
				p = p[1:]
				continue
			}
			h.clientGoesOn(now)
			created := h.s.begins(now)
			h.sending = &exchange{protocol: "http1", created: created}
			if begun := h.answering; begun != nil && len(h.waiting) == 0 {
				// The answer began before the request. The client takes it for the answer to this one.
				*h.sending = *begun
				e := h.sending
				e.kind, e.created, e.requestDone, e.requestEnd = "", created, false, time.Time{}
				e.notes = []string{"the answer began before the request"}
				h.answering = e
			}
			h.requestHead = false
			h.waiting = append(h.waiting, h.sending)
		}
		e := h.sending
		if h.requestHead {
			n := h.requestBody.take(p, func([]byte) {})
			e.request.add(p[:n])
			p = p[n:]
			h.requestRead(now)
			continue
		}
		before := len(e.head)
		e.head = append(e.head, p...)
		end := headEnd(e.head, before)
		if end < 0 {
			if len(e.head) <= headLimit {
				return
			}
			end = len(e.head) // no head of any use is this long
			h.requestBody = framing{kind: untilClose}
			e.notes = append(e.notes, "the head of the request did not end")
		} else {
			h.requestBody = requestFraming(e.head[:end])
		}
		p = p[end-before:]
		e.head = e.head[:end:end]
		h.requestHead = true
		if bytes.Equal(e.head, prefaceHead) {
			h.remove(e)
			next := newHTTP2(h.s)
			next.client.skip = len(preface) - len(prefaceHead)
			h.s.reader = next
			next.fromClient(p, now)
			return
		}
		e.method, e.path = requestLine(e.head)
		e.expects = hasToken(values(e.head, "expect"), "100-continue")
		h.requestRead(now)
	}
}

// clientGoesOn ends an answer without a clear end: a client that sends its next request has seen
// one. Otherwise, a target could have all later answers taken for a part of this one.
func (h *http1) clientGoesOn(now time.Time) bool {
	switch {
	case h.isRest():
		h.answerEnded(now)
		return true
	case !h.unclear():
		return false
	case len(h.waiting) == 0:
		return true
	}
	e := h.waiting[0]
	var next []byte
	if h.answering == nil || !h.answerHead && h.taken && !h.headEnds() { // what came after the interim answer is for the next request
		e.answerStart, next = time.Time{}, h.partHead
	} else {
		h.cut(e)
	}
	h.answering = e
	e.notes = append(e.notes, noteGoesOn)
	h.answerEnded(now)
	h.fromTarget(next, now)
	return true
}

// isRest says that what came after the last answer is not HTTP. Most clients drop it, and some take
// it for a part of that answer. None takes it for the beginning of the next.
func (h *http1) isRest() bool {
	return h.answers > 0 && len(h.waiting) == 0 && h.answering != nil && h.answerHead && h.answering.answerHead == nil
}

// unclear says that the client may have seen the end of the last answer, when none was seen here.
func (h *http1) unclear() bool {
	switch {
	case len(h.waiting) == 0: // there is an answer, but nobody knows where the request ends
		return h.sending != nil && h.requestBody.kind == untilClose
	case len(h.waiting) > 1:
		return false
	case h.answering != nil && h.answerHead:
		return (h.taken || !h.answerBody.clear) && asksHTTP(h.answering.head)
	}
	return h.taken || h.headEnds()
}

// headEnds says that for curl or Ruby, the head that is not complete has an end.
func (h *http1) headEnds() bool { return hasLoneCR(h.partHead) || hasLineOfSpaces(h.partHead) }

// cut takes what there is of an answer that does not come to its end.
func (h *http1) cut(e *exchange) {
	if !h.answerHead {
		e.answerHead, e.status = h.partHead, statusOf(h.partHead)
	}
	e.answer.add(h.answerBody.line)
	e.trailer = h.answerBody.trailer
}

// requestRead looks whether the request ends here.
func (h *http1) requestRead(now time.Time) {
	switch {
	case h.requestBody.done:
		h.requestEnded(now)
	case h.requestBody.kind == untilClose: // it cannot be read, so nobody can say that a part is missing
		h.sending.broken, h.sending.request.open = true, true
	}
}

func (h *http1) requestEnded(now time.Time) {
	e := h.sending
	h.sending = nil
	e.requestDone, e.requestEnd = true, now
	h.finishIfDone(e)
}

func (h *http1) fromTarget(p []byte, now time.Time) {
	if !h.begun {
		// An HTTP/2 target may speak first; only the client's bytes say which it is.
		if h.early = append(h.early, p...); len(h.early) <= headLimit {
			return
		}
		p, h.early, h.begun = h.early, nil, true // no HTTP/2 target says that much
	}
	for len(p) > 0 {
		if h.answering == nil {
			if h.answers > 0 && (p[0] == '\r' || p[0] == '\n') {
				p = p[1:] // some servers send an empty line after a body
				continue
			}
			if len(h.waiting) > 0 {
				h.answering = h.waiting[0]
			} else {
				// The target saw one more request than was read here, as after request smuggling.
				h.answering = &exchange{kind: kindUnasked, protocol: "http1", created: h.s.begins(now), requestDone: true, requestEnd: now, notes: []string{"the target sent this answer without a request of its own"}}
			}
			h.answerHead, h.partHead, h.answerBody = false, nil, framing{}
			h.answering.answerStart = now
		}
		e := h.answering
		if h.answerHead {
			n := h.answerBody.take(p, e.answer.add)
			p = p[n:]
			if h.answerBody.done {
				h.answerEnded(now)
			}
			continue
		}
		before := len(h.partHead)
		h.partHead = append(h.partHead, p...)
		if !startsLikeHTTP(h.partHead) {
			e.notes = append(e.notes, "the answer is not HTTP")
			e.answer.add(h.partHead)
			h.answerHead, h.partHead, h.answerBody = true, nil, framing{kind: untilClose}
			return
		}
		end := headEnd(h.partHead, before)
		if end < 0 {
			if len(h.partHead) <= headLimit {
				return
			}
			e.notes, e.answer.open = append(e.notes, "the head of the answer did not end"), true
			e.status, e.answerHead, h.partHead = statusOf(h.partHead), h.partHead, nil
			h.answerHead, h.answerBody = true, framing{kind: untilClose}
			return
		}
		p = p[end-before:]
		head := h.partHead[:end:end]
		h.partHead = nil
		status, sure := statusOf(head), hasOneStatus(head)
		// Without having been asked, the client goes on with HTTP/1, whatever the target says.
		changes := sure && status == 101 && len(values(e.head, "upgrade")) > 0
		if sure && status >= 100 && status < 200 && !changes && len(h.waiting) > 0 {
			clear := isPlain(head) && hasNoBody(head)
			e.expects, h.taken = e.expects && status != 100, status != 100 || !clear || e.early
			e.before(status, head, clear, h.s.begins(now))
			e.answerStart, h.answering = time.Time{}, nil // the real answer still comes
			continue
		}
		e.status, e.answerHead = status, head
		e.encoding = strings.Join(values(head, "content-encoding"), ",")
		if changes {
			h.switched(e, p, now)
			return
		}
		h.answerHead, h.answerBody = true, responseFraming(head, status, e.method)
		if h.answerBody.done {
			h.answerEnded(now)
		}
	}
}

func (h *http1) answerEnded(now time.Time) {
	e := h.answering
	h.nameEnd(e, h.answerBody.done)
	h.answering, h.partHead, h.taken = nil, nil, false
	h.answers++
	e.answerDone, e.answerEnd = true, now
	e.answer.open = !h.answerBody.done
	e.trailer = h.answerBody.trailer
	h.remove(e)
	if e == h.sending && e.expects && e.status >= 300 && len(e.request.data) == 0 {
		// Refused before the body was sent. After a success, all clients still send it.
		if !e.broken {
			e.notes, e.request.lacks = append(e.notes, noteIncomplete), true
			h.refused = &exchange{kind: kindLateBody, partOf: e.asParent(), protocol: e.protocol, path: e.path, answerDone: true, notes: []string{noteLateBody}}
		}
		h.requestEnded(e.answerStart)
		return
	}
	h.finishIfDone(e)
}

// nameEnd says so when clients do not agree on the end of an answer.
func (h *http1) nameEnd(e *exchange, whole bool) {
	if whole && !h.answerBody.clear && e.answerHead != nil {
		e.notes = append(e.notes, noteEnds)
	}
}

func (h *http1) finishIfDone(e *exchange) {
	if e.requestDone && e.answerDone {
		h.s.finish(e)
	}
}

func (h *http1) remove(gone *exchange) {
	for i, e := range h.waiting {
		if e == gone {
			h.waiting = append(h.waiting[:i:i], h.waiting[i+1:]...)
			return
		}
	}
}

// switched hands the connection to the reader of the protocol that both sides agreed on.
func (h *http1) switched(e *exchange, rest []byte, now time.Time) {
	h.remove(e)
	h.s.switched = true
	e.requestDone, e.answerDone, e.answerEnd = true, true, now
	both := func(protocol string) bool {
		return hasToken(values(e.head, "upgrade"), protocol) && hasToken(values(e.answerHead, "upgrade"), protocol)
	}
	switch {
	case both("websocket"):
		h.s.reader = newWebSocket(h.s, e)
		h.s.finish(e)
	case both("h2c"):
		// The answer to this request comes as the first stream of HTTP/2.
		e.answerDone, e.status, e.answerHead, e.encoding = false, 0, nil, ""
		e.answerStart = time.Time{}
		next := newHTTP2(h.s)
		next.client.skip = len(preface)
		next.streams[1] = e
		h.s.reader = next
	default:
		other := &exchange{kind: kindOther, partOf: e.asParent(), protocol: "http1", method: e.method, path: e.path, created: h.s.begins(now), requestDone: true, requestEnd: now, answerStart: now, status: e.status, notes: []string{"what followed the change of protocol"}}
		h.s.finish(e)
		h.s.reader = &http1{s: h.s, begun: true, waiting: []*exchange{other},
			sending: other, requestHead: true, requestBody: framing{kind: untilClose},
			answering: other, answerHead: true, answerBody: framing{kind: untilClose}}
	}
	if len(rest) > 0 {
		h.s.reader.fromTarget(rest, now)
	}
}

func (h *http1) closed(targetEnded bool, reason string, now time.Time) {
	if len(h.early) > 0 {
		h.begun = true
		h.fromTarget(h.early, now)
	}
	unfinished := h.waiting
	if h.answering != nil && len(unfinished) == 0 {
		unfinished = []*exchange{h.answering}
	}
	for _, e := range unfinished {
		complete := e == h.answering && h.answerHead && h.answerBody.kind == untilClose && targetEnded
		if e == h.answering {
			e.answerEnd = now
			h.nameEnd(e, h.answerHead)
			h.cut(e)
			e.answer.lacks = !complete
		}
		if !complete || !e.requestDone && !e.broken {
			e.notes = append(e.notes, reason)
		}
		h.s.finish(e)
	}
	h.waiting = nil
	if e := h.sending; e != nil && e.answerDone { // answered before the request was complete
		if !e.broken {
			e.notes = append(e.notes, reason)
		}
		h.s.finish(e)
	}
}

// requestLine takes the method and the path with its query from the first line.
func requestLine(head []byte) (method, path string) {
	line, _, _ := strings.Cut(string(head), "\n")
	line = strings.TrimRight(line, "\r")
	method, path, _ = strings.Cut(line, " ")
	if i := strings.LastIndex(path, " HTTP/"); i >= 0 {
		path = path[:i]
	}
	return method, path
}

// asksHTTP tells a request from what the client of another protocol sends.
func asksHTTP(head []byte) bool {
	line, _, _ := bytes.Cut(head, []byte("\n"))
	return bytes.Contains(line, []byte(" HTTP/"))
}

func startsLikeHTTP(head []byte) bool {
	const start = "HTTP/"
	n := min(len(head), len(start))
	return string(head[:n]) == start[:n]
}

func statusOf(head []byte) int {
	line, _, _ := strings.Cut(string(head), "\n")
	if parts := strings.Fields(line); len(parts) > 1 {
		if n, err := strconv.Atoi(parts[1]); err == nil && n > 0 && n < 1<<31 {
			return n
		}
	}
	return 0
}

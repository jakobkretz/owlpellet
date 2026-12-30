package proxy

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http2/hpack"
)

const (
	preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

	frameData         = 0
	frameHeaders      = 1
	frameReset        = 3
	frameSettings     = 4
	framePush         = 5
	frameContinuation = 9

	flagEndStream  = 0x1
	flagEndHeaders = 0x4
	flagPadded     = 0x8
	flagPriority   = 0x20
	flagAck        = 0x1

	settingPush = 2

	maxTable    = 1 << 16
	maxPromises = 1024 // of one connection that are recorded
)

// http2 reads the frames of both sides. Streams end in any order.
type http2 struct {
	s              *session
	client, target *frames
	streams        map[uint32]*exchange
	noPush         bool // the client does not take promised streams
	promised       int  // size of all their fields, and a little for each
}

// frames cuts what one side sends into frames.
type frames struct {
	skip   int // bytes of the preface that are still to come
	head   []byte
	body   []byte // of any frame but DATA, which is passed on in pieces
	left   int
	pad    int // -1 until the length of the padding is known
	table  *hpack.Decoder
	fields []hpack.HeaderField
	size   int

	block     []byte // header fields so far, until END_HEADERS
	stream    uint32
	endStream bool
	isPush    bool
	asked     bool // the promise belongs to a request that waits for its answer
}

func newHTTP2(s *session) *http2 {
	h := &http2{s: s, client: &frames{}, target: &frames{}, streams: map[uint32]*exchange{}}
	for _, side := range []*frames{h.client, h.target} {
		side.table = hpack.NewDecoder(4096, func(f hpack.HeaderField) {
			// A few bytes can stand for a very long list of fields.
			if side.size += len(f.Name) + len(f.Value) + 32; side.size <= headLimit {
				side.fields = append(side.fields, f)
			}
		})
		side.table.SetAllowedMaxDynamicTableSize(maxTable)
	}
	return h
}

func (h *http2) fromClient(p []byte, now time.Time) { h.read(h.client, true, p, now) }
func (h *http2) fromTarget(p []byte, now time.Time) { h.read(h.target, false, p, now) }

func (h *http2) read(side *frames, isClient bool, p []byte, now time.Time) {
	n := min(side.skip, len(p))
	side.skip -= n
	p = p[n:]
	for len(p) > 0 {
		if len(side.head) < 9 {
			n := min(9-len(side.head), len(p))
			side.head = append(side.head, p[:n]...)
			p = p[n:]
			if len(side.head) < 9 {
				return
			}
			side.left = int(side.head[0])<<16 | int(side.head[1])<<8 | int(side.head[2])
			side.pad, side.body = 0, side.body[:0]
			if side.head[3] == frameData && side.head[4]&flagPadded != 0 {
				side.pad = -1
			}
		}
		stream := binary.BigEndian.Uint32(side.head[5:]) & (1<<31 - 1)
		n := min(side.left, len(p))
		part := p[:n]
		p = p[n:]
		side.left -= n
		if side.head[3] == frameData {
			if side.pad < 0 && len(part) > 0 {
				side.pad, part = int(part[0]), part[1:]
			}
			// The padding is the end of the frame; some of it may be in this part.
			part = part[:max(0, len(part)-max(0, side.pad-side.left))]
			h.data(stream, isClient, part, now)
		} else if len(side.body)+n <= headLimit {
			side.body = append(side.body, part...)
		} else {
			panic("a frame that is not data is too long")
		}
		if side.left > 0 {
			return
		}
		h.frame(side, isClient, side.head[3], side.head[4], stream, now)
		side.head = side.head[:0]
	}
}

func (h *http2) data(stream uint32, isClient bool, p []byte, _ time.Time) {
	if e := h.streams[stream]; e != nil {
		if isClient {
			e.request.add(p)
		} else {
			e.answer.add(p)
		}
	}
}

func (h *http2) frame(side *frames, isClient bool, kind, flags byte, stream uint32, now time.Time) {
	body := side.body
	switch kind {
	case frameData:
		if flags&flagEndStream != 0 {
			h.ended(stream, isClient, now)
		}
		return
	case frameReset:
		if e := h.streams[stream]; e != nil && len(body) == 4 {
			who := "target"
			if isClient {
				who = "client"
			}
			// A target may answer early and then tell the client to stop sending.
			if code := binary.BigEndian.Uint32(body); !e.answerDone || code != 0 {
				e.notes = append(e.notes, fmt.Sprintf("the %s reset the stream with code %d", who, code))
			}
			h.finish(stream, now)
		}
		return
	case frameSettings:
		for ; isClient && flags&flagAck == 0 && len(body) >= 6; body = body[6:] {
			if binary.BigEndian.Uint16(body) == settingPush {
				h.noPush = binary.BigEndian.Uint32(body[2:]) == 0
			}
		}
		return
	case frameHeaders, framePush:
		if flags&flagPadded != 0 {
			body = body[1 : len(body)-int(body[0])]
		}
		if kind == framePush {
			side.asked = h.streams[stream] != nil
			stream = binary.BigEndian.Uint32(body) & (1<<31 - 1)
			body = body[4:]
		} else if flags&flagPriority != 0 {
			body = body[5:]
		}
		side.block = append(side.block[:0], body...)
		side.stream, side.isPush = stream, kind == framePush
		side.endStream = kind == frameHeaders && flags&flagEndStream != 0
	case frameContinuation:
		if side.block = append(side.block, body...); len(side.block) > headLimit {
			panic("a block of header fields is too long")
		}
	default:
		return
	}
	if flags&flagEndHeaders == 0 {
		return
	}
	side.fields, side.size = nil, 0
	if _, err := side.table.Write(side.block); err != nil {
		panic(err) // the table is wrong from here on, so nothing after it can be read
	}
	if err := side.table.Close(); err != nil {
		panic(err)
	}
	if side.isPush {
		h.promise(side, now)
		return
	}
	if isClient {
		h.requestFields(side.stream, side.fields, now)
	} else {
		h.answerFields(side.stream, side.fields, now)
	}
	if e := h.streams[side.stream]; e != nil && side.size > headLimit {
		e.headCut = true
		if isClient {
			e.request.lacks = true
		} else {
			e.answer.lacks = true
		}
	}
	if side.endStream {
		h.ended(side.stream, isClient, now)
	}
}

// promise records a request that the target makes up, to send an answer nobody asked for. It
// may not pass itself off as one of the client, and a few bytes must not fill the history.
// Before the first request, nobody knows yet whether the client takes any.
func (h *http2) promise(side *frames, now time.Time) {
	if h.noPush || !side.asked || h.promised >= headLimit || side.stream%2 != 0 || h.streams[side.stream] != nil {
		return
	}
	h.requestFields(side.stream, side.fields, now)
	e := h.streams[side.stream]
	e.kind, e.pushed, e.headCut = kindUnasked, true, side.size > headLimit
	e.request.lacks = e.headCut
	e.notes = append(e.notes, "the target made up this request (server push), the client did not send it")
	if h.promised += side.size + headLimit/maxPromises; h.promised >= headLimit {
		e.notes = append(e.notes, "those after it on this connection were not recorded")
	}
	h.ended(side.stream, true, now)
}

func (h *http2) requestFields(stream uint32, fields []hpack.HeaderField, now time.Time) {
	if e := h.streams[stream]; e != nil { // after the body
		e.head = insertFields(e.head, fields)
		return
	}
	e := &exchange{protocol: "http2", created: h.s.begins(now)}
	var host string
	var others []hpack.HeaderField
	var hosts []string
	cookies := -1
	for _, f := range fields {
		switch f.Name {
		case ":method":
			e.method = f.Value
		case ":path":
			e.path = f.Value
		case ":authority":
			host = f.Value
		case ":scheme":
		case "cookie": // a client may send each cookie in a field of its own; HTTP/1 has one line
			if cookies >= 0 {
				others[cookies].Value += "; " + f.Value
				continue
			}
			cookies = len(others)
			others = append(others, f)
		default:
			if f.Name == "host" {
				hosts = append(hosts, f.Value)
			}
			others = append(others, f)
		}
	}
	e.head = []byte(e.method + " " + e.path + " HTTP/2.0\r\n")
	// A host field that says something else stays too. send takes the first line for :authority.
	if host != "" && !slices.Equal(hosts, []string{host}) {
		e.head = append(e.head, "host: "+host+"\r\n"...)
	}
	e.head = insertFields(append(e.head, "\r\n"...), others)
	h.streams[stream] = e
}

func (h *http2) answerFields(stream uint32, fields []hpack.HeaderField, now time.Time) {
	e := h.streams[stream]
	if e == nil {
		return
	}
	if e.answerHead != nil {
		e.answerHead = insertFields(e.answerHead, fields)
		return
	}
	status := 0
	var encodings []string
	var others []hpack.HeaderField
	for _, f := range fields {
		if f.Name == ":status" {
			status, _ = strconv.Atoi(f.Value)
			continue
		}
		if f.Name == "content-encoding" {
			encodings = append(encodings, f.Value)
		}
		others = append(others, f)
	}
	head := insertFields([]byte(fmt.Sprintf("HTTP/2.0 %d \r\n\r\n", status)), others)
	if status >= 100 && status < 200 {
		e.before(status, head, true, h.s.begins(now))
		return
	}
	e.status, e.answerStart, e.answerHead, e.encoding = status, now, head, strings.Join(encodings, ",")
}

// insertFields puts fields before the empty line that ends head.
func insertFields(head []byte, fields []hpack.HeaderField) []byte {
	head = head[:len(head)-2]
	for _, f := range fields {
		if len(head) >= headLimit {
			break
		}
		head = append(head, f.Name+": "+f.Value+"\r\n"...)
	}
	return append(head, "\r\n"...)
}

func (h *http2) ended(stream uint32, isClient bool, now time.Time) {
	e := h.streams[stream]
	if e == nil {
		return
	}
	if isClient {
		e.requestDone, e.requestEnd = true, now
	} else {
		e.answerDone, e.answerEnd = true, now
	}
	if e.requestDone && e.answerDone {
		h.finish(stream, now)
	}
}

func (h *http2) finish(stream uint32, now time.Time) {
	e := h.streams[stream]
	delete(h.streams, stream)
	e.request.lacks = e.request.lacks || len(e.head) >= headLimit
	e.answer.lacks = e.answer.lacks || !e.answerDone || len(e.answerHead) >= headLimit
	if e.headCut || len(e.head) >= headLimit || len(e.answerHead) >= headLimit {
		e.notes = append(e.notes, "only the beginning of the headers was recorded")
	}
	if e.answerEnd.IsZero() {
		e.answerEnd = now
	}
	h.s.finish(e)
}

func (h *http2) closed(_ bool, reason string, now time.Time) {
	for stream, e := range h.streams {
		e.notes = append(e.notes, reason)
		h.finish(stream, now)
	}
}

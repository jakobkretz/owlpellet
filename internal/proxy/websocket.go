package proxy

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"io"
	"time"
)

const (
	window = 32 << 10
	// A packed message is needed whole, or those after it cannot be unpacked either.
	packedLimit = 16 << 20
	// unpackLimit stops a small message that unpacks to gigabytes.
	unpackLimit = 256 << 20
)

// webSocket records each message as an entry of its own.
type webSocket struct {
	s              *session
	opened         *parent // the request that opened it
	path           string
	status         int
	client, target messages
}

type messages struct {
	head       []byte
	left       uint64
	mask       []byte
	at         int
	control    bool
	last       bool
	message    kept
	compressed bool
	begun      time.Time
	open       bool

	before []byte // the end of what was unpacked, which later messages can refer to
}

// newWebSocket has to be called before e is finished.
func newWebSocket(s *session, e *exchange) *webSocket {
	return &webSocket{s: s, opened: e.asParent(), path: e.path, status: e.status}
}

func (w *webSocket) fromClient(p []byte, now time.Time) { w.read(&w.client, true, p, now) }
func (w *webSocket) fromTarget(p []byte, now time.Time) { w.read(&w.target, false, p, now) }

func (w *webSocket) read(m *messages, isClient bool, p []byte, now time.Time) {
	for len(p) > 0 {
		if need := headLength(m.head); len(m.head) < need {
			n := min(need-len(m.head), len(p))
			m.head = append(m.head, p[:n]...)
			p = p[n:]
			if len(m.head) < headLength(m.head) {
				continue
			}
			m.begin(w.s.begins(now))
		}
		n := int(min(m.left, uint64(len(p)))) //nolint:gosec // no more than len(p)
		if !m.control {
			part := p[:n]
			if m.mask != nil {
				part = bytes.Clone(part)
				for i := range part {
					part[i] ^= m.mask[(m.at+i)%4]
				}
			}
			if m.compressed && len(m.message.data)+n <= packedLimit {
				m.message.data = append(m.message.data, part...)
			} else {
				m.message.add(part)
			}
		}
		m.at += n
		m.left -= uint64(n)
		p = p[n:]
		if m.left > 0 {
			return
		}
		m.head = m.head[:0]
		if !m.control && m.last {
			w.emit(m, isClient, now, "")
		}
	}
}

// headLength is the length of a frame's head, as far as the bytes so far tell.
func headLength(head []byte) int {
	if len(head) < 2 {
		return 2
	}
	n := 2
	switch head[1] & 0x7f {
	case 126:
		n += 2
	case 127:
		n += 8
	}
	if head[1]&0x80 != 0 {
		n += 4
	}
	return n
}

func (m *messages) begin(now time.Time) {
	head := m.head
	opcode := head[0] & 0x0f
	m.control = opcode >= 8
	m.at, m.mask = 0, nil
	if head[1]&0x80 != 0 {
		m.mask = bytes.Clone(head[len(head)-4:])
	}
	switch size := head[1] & 0x7f; size {
	case 126:
		m.left = uint64(binary.BigEndian.Uint16(head[2:]))
	case 127:
		m.left = binary.BigEndian.Uint64(head[2:])
	default:
		m.left = uint64(size)
	}
	if m.control {
		return
	}
	m.last = head[0]&0x80 != 0
	if opcode != 0 {
		m.message, m.compressed, m.begun, m.open = kept{}, head[0]&0x40 != 0, now, true
	}
}

func (w *webSocket) emit(m *messages, isClient bool, now time.Time, note string) {
	content, lacks := m.message, !m.last || m.left > 0
	m.message, m.open = kept{}, false
	e := &exchange{partOf: w.opened, protocol: "websocket", method: "WEBSOCKET", path: w.path, created: m.begun, requestDone: true, answerDone: true}
	if note != "" {
		e.notes = append(e.notes, note)
	}
	if m.compressed {
		var ok bool
		if content, ok = m.unpack(content); !ok {
			e.notes = append(e.notes, "the message could not be unpacked")
		}
	}
	content.lacks = lacks
	if isClient {
		e.request = content
	} else {
		e.status, e.answer, e.answerStart, e.answerEnd = w.status, content, now, now
	}
	w.s.finish(e)
}

// ending is a kept beginning that also remembers the last bytes.
type ending struct {
	kept
	last []byte
}

func (e *ending) Write(p []byte) (int, error) {
	e.add(p)
	e.last = append(e.last, p[max(0, len(p)-window):]...)
	if len(e.last) > 2*window {
		e.last = append(e.last[:0], e.last[len(e.last)-window:]...)
	}
	return len(p), nil
}

// unpack returns the message as it came when that does not work. The messages after it
// are then tried without what came before: those that need it fail, instead of being wrong.
func (m *messages) unpack(message kept) (kept, bool) {
	if !message.cut {
		// The sender leaves this ending out; the second part is an empty last block.
		const left = "\x00\x00\xff\xff\x01\x00\x00\xff\xff"
		packed := bytes.NewReader(append(message.data, left...))
		out := &ending{last: m.before}
		n, err := io.Copy(out, io.LimitReader(flate.NewReaderDict(packed, m.before), unpackLimit))
		// A message can also have an end of its own, with a zero after it. More than that would
		// be lost, so such a message stays packed.
		more := message.data[max(0, len(message.data)-max(0, packed.Len()-len(left))):]
		if err == nil && n < unpackLimit && len(bytes.Trim(more, "\x00")) == 0 {
			m.before = bytes.Clone(out.last[max(0, len(out.last)-window):])
			return out.kept, true
		}
	}
	m.before = nil
	found := kept{cut: message.cut}
	found.add(message.data)
	return found, false
}

func (w *webSocket) closed(_ bool, reason string, now time.Time) {
	for _, side := range []struct {
		m        *messages
		isClient bool
	}{{&w.client, true}, {&w.target, false}} {
		if side.m.open {
			w.emit(side.m, side.isClient, now, reason)
		}
	}
}

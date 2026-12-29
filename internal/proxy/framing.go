package proxy

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// bodyLimit is how much of a body is recorded.
	bodyLimit = 10 << 20
	// headLimit is how much of a head is.
	headLimit = 1 << 20
)

type framingKind int

const (
	noBody framingKind = iota
	fixedLength
	chunked
	untilClose
)

// framing finds the end of an HTTP/1 body in bytes that arrive in any pieces.
type framing struct {
	kind framingKind
	left int // of the body, or of the current chunk
	done bool
	// clear says that no two programs should disagree about where the message ends.
	clear bool
	// unseen says that some clients take the chunks for a part of the content.
	unseen bool

	line    []byte // an unfinished line between chunks
	state   chunkState
	trailer []byte
}

type chunkState int

const (
	chunkSize chunkState = iota
	chunkData
	chunkEnd
	chunkTrailer
)

// take returns how many bytes of p belong to the body. What is content, without the
// framing of chunks, goes to content.
func (f *framing) take(p []byte, content func([]byte)) int {
	if f.done {
		return 0
	}
	switch f.kind {
	case noBody:
		f.done = true
		return 0
	case untilClose:
		content(p)
		return len(p)
	case fixedLength:
		n := min(len(p), f.left)
		content(p[:n])
		f.left -= n
		f.done = f.left == 0
		return n
	}
	used := 0
	for used < len(p) && !f.done {
		if f.kind == untilClose {
			content(p[used:])
			return len(p)
		}
		if f.state == chunkData {
			n := min(len(p)-used, f.left)
			content(p[used : used+n])
			used += n
			if f.left -= n; f.left == 0 {
				f.state = chunkEnd
			}
			continue
		}
		end := bytes.IndexByte(p[used:], '\n')
		if end < 0 {
			f.line = append(f.line, p[used:]...)
			used = len(p)
			if len(f.line) > headLimit {
				f.giveUp(f.line, content)
			}
			break
		}
		line := append(f.line, p[used:used+end+1]...)
		used += end + 1
		f.line = nil
		extended := f.state == chunkSize && bytes.IndexByte(line, ';') >= 0
		if !f.endOfLine(line) {
			f.giveUp(line, content)
		} else if extended && f.unseen {
			f.clear = false // for these clients, the answer goes on until the connection closes
			content(line)
		}
	}
	return used
}

// giveUp is for chunks that cannot be read. Nobody knows where they end, and the line may be
// content.
func (f *framing) giveUp(line []byte, content func([]byte)) {
	content(line)
	f.kind, f.clear, f.line = untilClose, false, nil
}

// endOfLine reports whether the line can stand where it does.
func (f *framing) endOfLine(line []byte) bool {
	text := strings.TrimRight(string(line), "\r\n")
	switch f.state {
	case chunkEnd:
		f.state = chunkSize
		f.clear = f.clear && len(line) == 2 // Python skips two bytes here, whatever they are
		return text == ""
	case chunkTrailer:
		if text == "" {
			f.done = true
			break
		}
		if len(f.trailer)+len(line) > headLimit {
			return false
		}
		f.trailer = append(f.trailer, line...)
	case chunkSize:
		size, _, _ := strings.Cut(text, ";")
		n, err := strconv.ParseInt(strings.TrimSpace(size), 16, strconv.IntSize)
		if err != nil || n < 0 {
			return false
		}
		f.left, f.state = int(n), chunkData
		if n == 0 {
			f.state = chunkTrailer
		}
	}
	return true
}

// headEnd returns the index after the empty line that ends a head, or -1. Only the
// part from from on is new.
func headEnd(head []byte, from int) int {
	for i := max(0, from-3); ; {
		n := bytes.IndexByte(head[i:], '\n')
		if n < 0 {
			return -1
		}
		i += n + 1
		rest := head[i:]
		if len(rest) > 0 && rest[0] == '\n' {
			return i + 1
		}
		if len(rest) > 1 && rest[0] == '\r' && rest[1] == '\n' {
			return i + 2
		}
	}
}

// values returns the values of a header in the order they were sent, with the spaces at their
// end, which Python keeps. Its name can have a space before the colon: browsers and some servers
// read it all the same.
func values(head []byte, name string) []string {
	var found []string
	var value []byte // a buffer of its own: a header can go on for hundreds of thousands of lines
	ours := false
	_, lines, _ := bytes.Cut(head, []byte("\n"))
	for line := range bytes.SplitSeq(lines, []byte("\n")) {
		if goesOn(line) {
			if ours {
				value = bytes.TrimSpace(append(append(value, ' '), bytes.TrimSpace(line)...))
			}
			continue
		}
		if ours {
			found = append(found, string(value))
		}
		key, rest, ok := bytes.Cut(line, []byte(":"))
		if ours = ok && strings.EqualFold(string(bytes.TrimSpace(key)), name); ours {
			value = append(value[:0], bytes.TrimSuffix(bytes.TrimLeft(rest, " \t"), []byte("\r"))...)
		}
	}
	if ours {
		found = append(found, string(value))
	}
	return found
}

// goesOn says that a line belongs to the header before it.
func goesOn(line []byte) bool { return len(line) > 0 && (line[0] == ' ' || line[0] == '\t') }

// aboutLength are the headers that say where a message ends.
var aboutLength = []string{"content-length", "transfer-encoding"}

// isOdd says that some programs read one of the headers and others do not: a line of it starts
// with a space, or has one before its colon.
func isOdd(head []byte, names ...string) bool {
	ours := false
	_, lines, _ := bytes.Cut(head, []byte("\n"))
	for line := range bytes.SplitSeq(lines, []byte("\n")) {
		if ours && goesOn(line) {
			return true
		}
		name, _, _ := bytes.Cut(line, []byte(":"))
		bare := bytes.TrimSpace(name)
		ours = slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(string(bare), name) })
		if ours && len(bare) != len(name) {
			return true
		}
	}
	return false
}

var statusLine = regexp.MustCompile(`^HTTP/1\.[01] [1-9][0-9][0-9][ \r\n]`)

// hasOneStatus says that all programs read the same status in the head of an answer. Python, for
// example, takes more than a space for the end of the version.
func hasOneStatus(head []byte) bool { return statusLine.Match(head) && !hasLoneCR(head) }

// isPlain says that they also find the same end of the head, and the same headers, as far as these
// say where the answer ends. Python, for example, reads no header after a line without a colon.
func isPlain(head []byte) bool {
	if !hasOneStatus(head) || isOdd(head, aboutLength...) || hasLineOfSpaces(head) {
		return false
	}
	_, lines, _ := bytes.Cut(head, []byte("\n"))
	first := true
	for line := range bytes.SplitSeq(lines, []byte("\n")) {
		if !first && goesOn(line) {
			continue
		}
		first = false
		colon := bytes.IndexByte(line, ':')
		if colon < 1 && len(line) > 0 && line[0] != '\r' {
			return false
		}
		for _, c := range line[:max(0, colon)] {
			if c <= ' ' || c > '~' {
				return false
			}
		}
	}
	return true
}

// hasNoBody says that no program looks for a body behind an interim answer, as aiohttp does behind
// some that have a length.
func hasNoBody(head []byte) bool {
	other := func(length string) bool { return length != "0" }
	return len(values(head, "transfer-encoding")) == 0 && !slices.ContainsFunc(values(head, "content-length"), other)
}

// hasLoneCR finds a CR without an LF. For Python a line ends there, and for curl the whole head
// does if the CR starts a line.
func hasLoneCR(head []byte) bool {
	for {
		i := bytes.IndexByte(head, '\r')
		if i < 0 || i == len(head)-1 {
			return false // the LF may still come
		}
		if head[i+1] != '\n' {
			return true
		}
		head = head[i+2:]
	}
}

// hasLineOfSpaces finds what ends a head for Ruby.
func hasLineOfSpaces(head []byte) bool {
	for line := range bytes.SplitSeq(head[:bytes.LastIndexByte(head, '\n')+1], []byte("\n")) {
		if len(line) > 0 && line[0] != '\r' && len(bytes.TrimSpace(line)) == 0 {
			return true
		}
	}
	return false
}

func hasToken(values []string, token string) bool {
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// lengthOf reads Content-Length; ok is false when there is none that can be used.
func lengthOf(lengths []string) (n int, ok bool) {
	if len(lengths) == 0 {
		return 0, false
	}
	first := strings.TrimSpace(lengths[0])
	n, err := strconv.Atoi(first)
	return n, err == nil && n >= 0 && first[0] != '+'
}

func isChunked(encodings []string) bool {
	if len(encodings) == 0 {
		return false
	}
	parts := strings.Split(encodings[len(encodings)-1], ",")
	return strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "chunked")
}

func requestFraming(head []byte) framing {
	encodings, lengths := values(head, "transfer-encoding"), values(head, "content-length")
	n, ok := lengthOf(lengths)
	even := !isOdd(head, aboutLength...)
	switch {
	case isChunked(encodings):
		plain := len(encodings) == 1 && encodings[0] == "chunked"
		return framing{kind: chunked, clear: even && plain && len(lengths) == 0}
	case ok && n > 0:
		return framing{kind: fixedLength, left: n, clear: even && len(lengths) == 1 && len(encodings) == 0}
	}
	return framing{kind: noBody, done: true, clear: even && len(encodings) == 0 && (len(lengths) == 0 || ok && len(lengths) == 1)}
}

func responseFraming(head []byte, status int, method string) framing {
	encodings, lengths := values(head, "transfer-encoding"), values(head, "content-length")
	n, ok := lengthOf(lengths)
	for i := range lengths { // clients take the first or the last, so the longest leaves nothing out
		if other, valid := lengthOf(lengths[i:]); valid {
			n = max(n, other)
		}
	}
	differ := func(values []string, value string) bool {
		return slices.ContainsFunc(values, func(other string) bool { return !strings.EqualFold(other, value) })
	}
	if !differ(encodings, "identity") {
		encodings = nil
	}
	// After a 205, curl and browsers read no body.
	sure, plain := hasOneStatus(head), isPlain(head) && (status != 205 || ok && n == 0)
	switch {
	case method == "HEAD" || sure && (status == 204 || status == 304 || status < 200):
		// Python reads chunks here all the same, unless it has sent HEAD.
		return framing{kind: noBody, done: true, clear: sure && !hasLineOfSpaces(head) && (method == "HEAD" || len(encodings) == 0)}
	case isChunked(encodings):
		// Java goes by the length, Python sees no chunks if there is another coding, and Chrome sees
		// none in HTTP/1.0.
		clear := plain && len(lengths) == 0
		unseen := !clear || differ(encodings, "chunked") || !bytes.HasPrefix(head, []byte("HTTP/1.1 "))
		return framing{kind: chunked, clear: clear, unseen: unseen}
	case ok && !hasToken(encodings, "chunked"):
		return framing{kind: fixedLength, left: n, done: n == 0, clear: plain && len(encodings) == 0 && !differ(lengths, lengths[0])}
	}
	return framing{kind: untilClose, clear: plain && len(encodings)+len(lengths) == 0} // as it came, also with chunks
}

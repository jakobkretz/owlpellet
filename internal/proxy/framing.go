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
		if !f.endOfLine(line) {
			f.giveUp(line, content)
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
		} else if len(f.trailer) < headLimit {
			f.trailer = append(f.trailer, line...)
		}
	case chunkSize:
		size, extension, _ := strings.Cut(text, ";")
		n, err := strconv.ParseInt(strings.TrimSpace(size), 16, strconv.IntSize)
		if err != nil || n < 0 || f.unseen && extension != "" {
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

// values returns the values of a header in the order they were sent. Its name can have a space
// before the colon: browsers and some servers read it all the same.
func values(head []byte, name string) []string {
	var found []string
	ours := false
	_, lines, _ := bytes.Cut(head, []byte("\n"))
	for line := range bytes.SplitSeq(lines, []byte("\n")) {
		if goesOn(line) {
			if ours {
				found[len(found)-1] = strings.TrimSpace(found[len(found)-1] + " " + string(bytes.TrimSpace(line)))
			}
			continue
		}
		key, value, ok := bytes.Cut(line, []byte(":"))
		if ours = ok && strings.EqualFold(string(bytes.TrimSpace(key)), name); ours {
			found = append(found, string(bytes.TrimSpace(value)))
		}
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

// isPlain says that all programs find the same status and the same headers in the head of an
// answer. Python, for example, takes more than a space for the end of the version.
func isPlain(head []byte) bool {
	return statusLine.Match(head) && !hasLoneCR(head) && !bytes.Contains(head, []byte("\n ")) && !bytes.Contains(head, []byte("\n\t"))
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
	n, err := strconv.Atoi(lengths[0])
	return n, err == nil && n >= 0 && lengths[0][0] != '+'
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
	differ := func(values []string, value string) bool {
		return slices.ContainsFunc(values, func(other string) bool { return !strings.EqualFold(other, value) })
	}
	plain := isPlain(head) && status != 205 && !isOdd(head, aboutLength...) // after a 205, curl and browsers read no body
	switch {
	case method == "HEAD" || status == 204 || status == 304 || status < 200:
		return framing{kind: noBody, done: true}
	case isChunked(encodings) && !isOdd(head, "transfer-encoding"):
		// Python sees no chunks if there is another coding, and Chrome sees none in HTTP/1.0.
		unseen := differ(encodings, "chunked") || !bytes.HasPrefix(head, []byte("HTTP/1.1 "))
		return framing{kind: chunked, clear: plain && !unseen && len(lengths) == 0, unseen: unseen}
	case ok && !hasToken(encodings, "chunked"):
		return framing{kind: fixedLength, left: n, done: n == 0, clear: plain && len(encodings) == 0 && !differ(lengths, lengths[0])}
	}
	return framing{kind: untilClose, clear: plain && len(encodings)+len(lengths) == 0} // as it came, also with chunks
}

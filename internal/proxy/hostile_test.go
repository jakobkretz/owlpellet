package proxy

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/http2/hpack"
)

// What a target can do to hide or forge entries, or to use up the memory.

// recorded feeds the two sides in turns, the client first, and returns the entries.
func recorded(t *testing.T, reader func(*session) observer, turns ...string) []finished {
	t.Helper()
	out := &recorder{finished: make(chan finished, 100), sessions: map[*session]struct{}{}}
	s := out.session("", "h", 1, false)
	if reader != nil {
		s.reader = reader(s)
	}
	for i, turn := range turns {
		s.see(i%2 == 0, []byte(turn))
	}
	s.end(true, noteTargetLeft)
	close(out.finished)
	var found []finished
	for e := range out.finished {
		found = append(found, e)
	}
	return found
}

func TestARequestWithoutAReadableEndIsNotCalledIncomplete(t *testing.T) {
	const answer = "HTTP/1.1 400 Bad\r\nContent-Length: 0\r\n\r\n"
	for _, turns := range [][]string{
		{"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\nabc\r\n0\r\n\r\n", answer},
		{"GET / HTTP/1.1\r\nA: " + strings.Repeat("a", headLimit), "", "a\r\n\r\n", answer},
	} {
		found := recorded(t, nil, turns...)
		if len(found) != 1 || found[0].status != 400 || slices.Contains(found[0].notes, noteIncomplete) {
			t.Errorf("%.60q: %d entries, %q", turns[0], len(found), found[0].notes)
		}
	}
}

func TestAnUnaskedChangeOfProtocolHidesNothing(t *testing.T) {
	for _, protocol := range []string{"websocket", "h2c", "other"} {
		found := recorded(t, nil,
			"GET /1 HTTP/1.1\r\n\r\n", "HTTP/1.1 101 X\r\nUpgrade: "+protocol+"\r\n\r\n",
			"GET /2 HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
		if len(found) != 2 || found[1].path != "/2" || found[1].status != 200 {
			t.Errorf("%s: %+v", protocol, found)
		}
	}
}

func TestAChangeToHTTP2IsNoAnswer(t *testing.T) {
	found := recorded(t, nil, "GET / HTTP/1.1\r\nUpgrade: h2c\r\n\r\n", "HTTP/1.1 101 X\r\nUpgrade: h2c\r\n\r\n")
	if len(found) != 1 || !found[0].answerStart.IsZero() {
		t.Errorf("%+v", found)
	}
}

func TestAnAnswerThatBeginsTooEarlyBelongsToTheNextRequest(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n"
	found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", ok+"1HTTP/1.1 201 ", "GET /2 HTTP/1.1\r\n\r\n", "X\r\nContent-Length: 1\r\n\r\n2", "GET /3 HTTP/1.1\r\n\r\n", ok+"3")
	if len(found) != 3 {
		t.Fatalf("%+v", found)
	}
	for i, e := range found {
		if e.path != fmt.Sprintf("/%d", i+1) || string(e.answer.data) != fmt.Sprint(i+1) {
			t.Errorf("%s got %q", e.path, e.answer.data)
		}
	}
}

func frame(kind, flags byte, stream uint32, body []byte) string {
	n := len(body)
	return string([]byte{byte(n >> 16), byte(n >> 8), byte(n), kind, flags, byte(stream >> 24), byte(stream >> 16), byte(stream >> 8), byte(stream)}) + string(body)
}

func fields(pairs ...string) []byte {
	var out bytes.Buffer
	encoder := hpack.NewEncoder(&out)
	for i := 0; i < len(pairs); i += 2 {
		_ = encoder.WriteField(hpack.HeaderField{Name: pairs[i], Value: pairs[i+1]})
	}
	return out.Bytes()
}

func http2Reader(s *session) observer { return newHTTP2(s) }

func TestAPromiseCannotChangeARequest(t *testing.T) {
	forged := append([]byte{0, 0, 0, 1}, fields(":path", "/forged", "authorization", "forged")...)
	found := recorded(t, http2Reader,
		frame(frameHeaders, flagEndHeaders, 1, fields(":method", "POST", ":path", "/real")),
		frame(framePush, flagEndHeaders, 1, forged)+frame(frameHeaders, flagEndHeaders|flagEndStream, 1, fields(":status", "200")))
	if len(found) != 1 || found[0].path != "/real" || bytes.Contains(found[0].head, []byte("forged")) || found[0].requestDone {
		t.Errorf("%+v", found)
	}
}

func promise(stream uint32, pairs ...string) string {
	return frame(framePush, flagEndHeaders, 1, append(binary.BigEndian.AppendUint32(nil, stream), fields(pairs...)...))
}

func TestARequestThatTheTargetMakesUpIsNamed(t *testing.T) {
	reader := func(s *session) observer { s.agent = "recon"; return newHTTP2(s) }
	const settings = preface + "\x00\x00\x06\x04\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00"
	asked := frame(frameHeaders, flagEndHeaders|flagEndStream, 1, fields(":method", "GET", ":path", "/real"))
	answer := promise(2, ":method", "DELETE", ":path", "/made-up") + frame(frameHeaders, flagEndHeaders|flagEndStream, 1, fields(":status", "200"))
	for allowed, wanted := range map[string]int{"\x00": 1, "\x01": 2} {
		found := recorded(t, func(s *session) observer {
			h := reader(s).(*http2)
			h.client.skip = len(preface)
			return h
		}, settings+allowed+asked, answer)
		if len(found) != wanted || found[0].path != "/real" || found[0].from.agent != "recon" || len(found[0].notes) > 0 {
			t.Errorf("push %q: %+v", allowed, found)
		}
		if wanted == 2 && (found[1].path != "/made-up" || found[1].from.agent != "" || !strings.Contains(found[1].notes[0], "the target made up")) {
			t.Errorf("%+v %q", found[1], found[1].notes)
		}
	}
}

func TestPromisesDoNotFillTheHistory(t *testing.T) {
	answer := ""
	for i := range 90 { // a long header is sent once, and then stands for itself in one byte
		answer += promise(uint32(2*i+2), ":path", "/", "x", strings.Repeat("x", headLimit/20)) + frame(frameHeaders, flagEndHeaders|flagEndStream, uint32(2*i+2), fields(":status", "200"))
	}
	found := recorded(t, http2Reader, frame(frameHeaders, flagEndHeaders, 1, fields(":method", "GET", ":path", "/")), answer)
	if len(found) != 21 || !strings.Contains(strings.Join(found[19].notes, " "), "were not recorded") {
		t.Errorf("%d entries, the last promise with %q", len(found), found[len(found)-2].notes)
	}
	reset := []byte{0, 0, 0, 8}
	answer = ""
	for i := range 3 * maxPromises { // without any field
		answer += promise(uint32(2*i+2)) + frame(frameReset, 0, uint32(2*i+2), reset)
	}
	asked := frame(frameHeaders, flagEndHeaders, 1, fields(":method", "GET", ":path", "/"))
	out := &recorder{finished: make(chan finished, 4*maxPromises), sessions: map[*session]struct{}{}}
	s := out.session("", "h", 1, false)
	s.reader = newHTTP2(s)
	s.see(false, []byte(answer)) // before the client said what it takes
	early := len(out.finished)
	s.see(true, []byte(asked))
	s.see(false, []byte(answer))
	if early != 0 || len(out.finished) != maxPromises {
		t.Errorf("%d promises before the request and %d after it", early, len(out.finished))
	}
}

func TestAPromiseWithTooManyHeadersIsNamed(t *testing.T) {
	many := []string{":path", "/"}
	for i := range 380 {
		many = append(many, fmt.Sprint("x-", i), strings.Repeat("x", 3000))
	}
	block := append(binary.BigEndian.AppendUint32(nil, 2), fields(many...)...)
	answer := frame(framePush, 0, 1, block[:headLimit/2]) + frame(frameContinuation, flagEndHeaders, 1, block[headLimit/2:])
	found := recorded(t, http2Reader, frame(frameHeaders, flagEndHeaders, 1, fields(":method", "GET", ":path", "/")), answer)
	for _, e := range found {
		if named := strings.Contains(strings.Join(e.notes, " "), "beginning of the headers"); len(found) != 2 || named != e.pushed {
			t.Errorf("%d entries, pushed %v: %q", len(found), e.pushed, e.notes)
		}
	}
}

func TestALineThatGoesOnIsNoHeaderOfItsOwn(t *testing.T) {
	for _, head := range []string{"X: a\r\n Content-Length: 2", "X: a\r\n\tTransfer-Encoding: chunked"} {
		found := recorded(t, nil, "GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\n"+head+"\r\n\r\n2\r\nand what clients see, too")
		if len(found) != 1 || !strings.HasSuffix(string(found[0].answer.data), "too") || !strings.Contains(strings.Join(found[0].notes, ""), "different ends") {
			t.Errorf("%q: %+v", head, found)
		}
	}
	head := []byte("GET / HTTP/1.1\r\nA: 1\r\n  2 \r\n\tB: 3\r\nB : 4\r\na:5\r\n\r\n")
	if a, b := values(head, "a"), values(head, "b"); !slices.Equal(a, []string{"1 2 B: 3", "5"}) || !slices.Equal(b, []string{"4"}) {
		t.Errorf("%q %q", a, b)
	}
}

// Browsers take the length and go on after it. curl, Python and Go read to the end.
func TestALengthThatNotAllClientsSeeHidesNothing(t *testing.T) {
	for _, head := range []string{"Content-Length : 5", "Content-Length\t: 5", "Content-Length:\r\n 5"} {
		answer := "HTTP/1.1 200 OK\r\n" + head + "\r\n\r\n"
		found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", answer+"first", "GET /2 HTTP/1.1\r\n\r\n", answer+"secndand the rest")
		if len(found) != 3 {
			t.Fatalf("%q: %d entries", head, len(found))
		}
		for i, body := range []string{"first", "secnd", "and the rest"} {
			if string(found[i].answer.data) != body || !strings.Contains(strings.Join(found[i].notes, "; "), []string{"different ends", "different ends", "without a request"}[i]) {
				t.Errorf("%q: %q %q", head, found[i].answer.data, found[i].notes)
			}
		}
	}
}

// Clients do not agree on where these answers end. Tried with curl, Python and Chrome.
func TestAClientThatGoesOnHasSeenTheEnd(t *testing.T) {
	const length, chunks = "Content-Length", "Transfer-Encoding: chunked\r\n\r\n"
	for answer, noted := range map[string]bool{
		"200 OK\r\n" + length + " : 99999\r\n" + length + ": 5\r\n\r\nfirst":        true,
		"200 OK\r\nTransfer-Encoding : chunked\r\n" + length + ": 5\r\n\r\nfirst":   true,
		"200 OK\r\n" + length + ": 5\r\n Transfer-Encoding: chunked\r\n\r\nfirst":   true,
		"200 OK\r\nTransfer-Encoding : chunked\r\n\r\n5;a\r\nfirst\r\n0\r\n\r\n":    true,
		"200 OK\r\nTransfer-Encoding: identity\r\n" + length + ": 5\r\n\r\nfirst":   false,
		"200 OK\r\nTransfer-Encoding: x\r\n" + length + ": 99999\r\n\r\nfirst":      true,
		"200 OK\r\nTransfer-Encoding: gzip, chunked\r\n\r\n5\r\nfirst\r\n0\r\n\r\n": false,
		"HTTP/1.0 200 OK\r\n" + chunks + "5;a\r\nfirst\r\n0\r\n\r\n":                true,
		"200 OK\r\nTransfer-Encoding: x, chunked\r\n\r\n5;a\r\nfirst\r\n0\r\n\r\n":  true,
		"200 OK\r\n" + length + ": 99999\r\n" + length + ": 5\r\n\r\nfirst":         true,
		"200 OK\r\n" + length + ": 5 5\r\n\r\nfirst":                                true,
		"200 OK\r\nX: a\r" + length + ": 5\r\n" + length + ": 99999\r\n\r\nfirst":   true,
		"200 OK\r\n" + length + ": 99999\r\nX: a\r" + chunks + "5\r\nfirst":         true,
		"200 OK\r\n " + length + ": 5\r\n" + length + ": 99999\r\n\r\nfirst":        true,
		"HTTP/1.1\x1c204 200 OK\r\n" + length + ": 99999\r\n\r\n":                   true,
		"abcdHTTP/1.1 200 OK\r\n" + length + ": 5\r\n\r\nfirst":                     true,
		"200 OK\r\n" + length + ": 5\r\n\rX: y\r\nfirst\r\n\r\n":                    true,
		"200 OK\r\n" + length + ": 5\r\n\rX: y\r\nfirst":                            true,
		"205 Reset Content\r\n" + length + ": 99999\r\n\r\n":                        true,
		"200 OK\r\n" + chunks + "5 5\r\nfirst\r\n0\r\n\r\n":                         true,
		"200 OK\r\n" + chunks + "5\r\nfirstXX0\r\nffff\r\n\r\n":                     true,
		"200 OK\r\n" + chunks + "5\r\nfirst\n10000\r\n\r\n":                         true,
		"200 OK\r\n" + length + " : 99999\r\n\r\nfirst":                             true,
		"200 OK\r\nTransfer-Encoding: chunked\r\n" + length + ": 6\r\n\r\nffff\r\n": true,
		"200 OK\r\n" + length + ": 5\r\n\r\nfirst":                                  false,
		"200 OK\r\n" + chunks + "5\r\nfirst\r\n0\r\n\r\n":                           false,
		"204 No Content\r\n" + length + ": 99999\r\n\r\n":                           false,
	} {
		if !strings.Contains(answer, "HTTP/1") {
			answer = "HTTP/1.1 " + answer
		}
		found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", answer, "GET /2 HTTP/1.1\r\n\r\n", "HTTP/1.1 201 Made\r\nContent-Length: 5\r\n\r\nsecnd")
		if len(found) != 2 || found[0].path != "/1" || found[1].path != "/2" {
			t.Errorf("%q: %+v", answer, found)
			continue
		}
		first, second := found[0], found[1]
		if first.status == 201 || first.answerEnd.IsZero() || strings.Contains(string(first.answerHead)+string(first.answer.data), "secnd") {
			t.Errorf("%q: %d %q %q", answer, first.status, first.answerHead, first.answer.data)
		}
		if raw := string(first.answerHead) + string(first.answer.data); noted && !strings.Contains(answer, "1.1 200 OK\r\nTransfer-Encoding: chunked\r\n") && raw != answer {
			t.Errorf("%q: recorded as %q", answer, raw)
		}
		if said := strings.Contains(strings.Join(first.notes, "; "), noteGoesOn); said != noted {
			t.Errorf("%q: %q", answer, first.notes)
		}
		if second.status != 201 || string(second.answer.data) != "secnd" || len(second.notes) > 0 {
			t.Errorf("after %q: %d %q %q", answer, second.status, second.answer.data, second.notes)
		}
	}
}

// Some clients send the next request early, and still get the whole answer.
func TestARequestThatComesEarlyCutsNoAnswer(t *testing.T) {
	for _, parts := range [][2]string{
		{"Content-Length: 10\r\n\r\nfirst", "after"},
		{"Transfer-Encoding: Chunked\r\n\r\n5\r\nfirst\r\n5\r\n", "after\r\n0\r\n\r\n"},
		{"Content-Length: 10\r\nX: ", "y\r\n\r\nfirstafter"},
		{"Content-Length: 10\r\nX: y\r", "\n\r\nfirstafter"},
		{"Content-Length: 10\r\nContent-Length: 10\r\n\r\nfirst", "after"},
	} {
		found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\n"+parts[0], "GET /2 HTTP/1.1\r\n\r\n", parts[1]+"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nsecnd")
		if len(found) != 2 || string(found[0].answer.data) != "firstafter" || string(found[1].answer.data) != "secnd" || len(found[0].notes)+len(found[1].notes) > 0 {
			t.Errorf("%q: %+v", parts, found)
		}
	}
	for _, version := range []string{"1.0", "1.1"} { // an answer without a length ends with the connection
		found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", "HTTP/"+version+" 200 OK\r\nA: b\r\n\r\nfirst", "GET /2 HTTP/1.1\r\n\r\n", "after")
		if len(found) != 2 || string(found[0].answer.data) != "firstafter" || len(found[0].notes) > 0 || found[1].status != 0 {
			t.Errorf("%s: %+v", version, found)
		}
	}
	// With several requests on their way, one more says nothing.
	found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\nGET /2 HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\n\r\nfirst", "GET /3 HTTP/1.1\r\n\r\n", "after")
	if len(found) != 3 || string(found[0].answer.data) != "firstafter" || len(found[0].notes) > 0 {
		t.Errorf("%+v", found)
	}
}

func TestWhatIsNoSizeOfAChunkIsContent(t *testing.T) {
	for _, answer := range []string{
		"Transfer-Encoding : chunked\r\n\r\n482913", "Transfer-Encoding: chunked\r\n\r\nno size\nat all",
		"Transfer-Encoding: gzip, chunked\r\n\r\n5;what Python sees\r\nfirst\r\n0\r\n\r\n",
		"Transfer-Encoding: chunked\r\n\r\nno line at all", "Transfer-Encoding: chunked\r\n\r\n" + strings.Repeat("a", headLimit+1),
	} {
		_, body, _ := strings.Cut(answer, "\r\n\r\n")
		found := recorded(t, nil, "GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\n"+answer)
		if len(found) != 1 || string(found[0].answer.data) != body {
			t.Errorf("%.60q: %.60q", answer, found[0].answer.data)
		}
	}
	if found := recorded(t, nil, "GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\nX-End: 1\r\n"); string(found[0].trailer) != "X-End: 1\r\n" {
		t.Errorf("%+v", found)
	}
	// What is left of one answer is not a part of the next.
	found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\n0\r\nX-End: 1\r\nleft", "GET /2 HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nA: b")
	if len(found) != 2 || string(found[0].answer.data) != "aleft" || string(found[0].trailer) != "X-End: 1\r\n" || len(found[1].answer.data)+len(found[1].trailer) > 0 {
		t.Errorf("%+v", found)
	}
}

// curl and Python show it as a part of the answer before: they do not read this length.
func TestAnInterimAnswerIsTheWholeOneIfTheClientGoesOn(t *testing.T) {
	const early, ok = "HTTP/1.1 103 Early Hints\r\nX: s3cr3t\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n"
	one, two, three := "GET /1 HTTP/1.1\r\n\r\n", "GET /2 HTTP/1.1\r\n\r\n", "GET /3 HTTP/1.1\r\n\r\n"
	for i, turns := range [][]string{
		{one, early, two, ok + "2", three, ok + "3"},
		{one, early + "HTTP/1.1 2", two, "00 OK\r\n\r\n", three, ok + "3"}, // a target that is ahead of the client
	} {
		found := recorded(t, nil, turns...)
		if len(found) != 3 || found[0].status != 103 || string(found[0].answerHead) != early || found[0].answerStart.IsZero() || !slices.Contains(found[0].notes, noteGoesOn) {
			t.Errorf("%d: %+v", i, found)
			continue
		}
		if whole := string(found[0].answer.data) + string(found[1].answerHead) + string(found[1].answer.data); whole != strings.TrimPrefix(turns[1]+turns[3], early) {
			t.Errorf("%d: %q", i, whole)
		}
		if found[2].path != "/3" || string(found[2].answer.data) != "3" || len(found[2].notes) > 0 {
			t.Errorf("%d: %+v", i, found[2])
		}
	}
	for _, more := range []string{"", "HTTP/1.1 2"} {
		found := recorded(t, nil, one, early+more)
		if len(found) != 1 || found[0].status != 103 || string(found[0].answerHead) != early || string(found[0].answer.data) != more || !slices.Contains(found[0].notes, noteTargetLeft) {
			t.Errorf("%q: %+v", more, found)
		}
	}
	// Every client waits after a 100. And after the real answer, a 103 before it says nothing more.
	for i, turns := range [][]string{
		{one, "HTTP/1.1 100 Continue\r\n\r\n", two, ok + "1" + ok + "2"},
		{one, early + ok + "1", two, "", three, ok + "2" + ok + "3"},
		{one + two, early, three, ok + "1" + ok + "2" + ok + "3"},
	} {
		for n, e := range recorded(t, nil, turns...) {
			if string(e.answer.data) != fmt.Sprint(n+1) || e.path != fmt.Sprintf("/%d", n+1) || len(e.notes) > 0 {
				t.Errorf("%d: %+v", i, e)
			}
		}
	}
}

func TestAnotherProtocolIsNotSplit(t *testing.T) {
	found := recorded(t, nil, "EHLO a\r\nDATA\r\nSubject: x\r\n\r\n", "250 ok\r\n", "QUIT\r\n", "221 bye\r\n")
	if len(found) == 0 || string(found[0].answer.data) != "250 ok\r\n221 bye\r\n" || slices.Contains(found[0].notes, noteGoesOn) {
		t.Errorf("%+v", found)
	}
}

func TestAnInterimAnswerWithoutARequestIsRecorded(t *testing.T) {
	const interim = "HTTP/1.1 103 Early Hints\r\nX: s3cr3t\r\n\r\n"
	found := recorded(t, nil, "GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length : 5\r\n\r\nfirst"+interim)
	if len(found) != 2 || found[1].status != 103 || string(found[1].answerHead) != interim || !strings.Contains(strings.Join(found[1].notes, ""), "without a request") {
		t.Errorf("%+v", found)
	}
}

func TestOnlyALineAboutTheLengthMakesTheEndUnclear(t *testing.T) {
	for line, clear := range map[string]bool{
		"X-Long: one\r\n two": true, "X-Odd : 1": true, "no header at all": true, "Content-Length: 0": true,
		"Content-Length : 0": false, "X: a\r\n Content-Length: 0": false, "Transfer-Encoding:\r\n chunked": false, "transfer-encoding\t: chunked": false,
	} {
		if body := requestFraming([]byte("GET / HTTP/1.1\r\n" + line + "\r\n\r\n")); body.clear != clear {
			t.Errorf("%q: %v", line, body.clear)
		}
	}
}

func TestHeadersDoNotGrowWithoutLimit(t *testing.T) {
	var out bytes.Buffer
	encoder := hpack.NewEncoder(&out)
	for range 5000 { // after the first, one byte each
		_ = encoder.WriteField(hpack.HeaderField{Name: "a", Value: strings.Repeat("x", 3900)})
	}
	block := out.Bytes()
	answer := frame(frameHeaders, flagEndHeaders, 1, fields(":status", "200"))
	for i := range 50 {
		if i > 0 {
			block = block[len(block)-4000:]
		}
		answer += frame(frameHeaders, flagEndHeaders, 1, block)
	}
	found := recorded(t, http2Reader, frame(frameHeaders, flagEndHeaders|flagEndStream, 1, fields(":method", "GET", ":path", "/")), answer)
	if len(found) != 1 || len(found[0].answerHead) > 2*headLimit || !strings.Contains(strings.Join(found[0].notes, " "), "beginning of the headers") {
		t.Errorf("%d entries, a head of %d bytes, %v", len(found), len(found[0].answerHead), found[0].notes)
	}
	many := []string{":method", "GET", ":path", "/"} // most of what counts is not in these letters
	for range headLimit / 33 {
		many = append(many, "a", "")
	}
	found = recorded(t, http2Reader, frame(frameHeaders, flagEndHeaders|flagEndStream, 1, fields(append(many, "last", "1")...)))
	if notes := strings.Join(found[0].notes, " "); len(found[0].head) >= headLimit || !strings.Contains(notes, "beginning of the headers") {
		t.Errorf("a head of %d bytes, %q", len(found[0].head), notes)
	}
}

func TestAHugeMessageDoesNotHideTheNext(t *testing.T) {
	pack := packer()
	reader := func(s *session) observer { return newWebSocket(s, &exchange{status: 101}) }
	huge := pack(make([]byte, 20<<20))
	found := recorded(t, reader, "", string(message(0xc1, false, huge))+string(message(0xc1, false, pack([]byte("password=hunter2")))))
	if len(found) != 2 || string(found[1].answer.data) != "password=hunter2" || !found[0].answer.cut {
		t.Errorf("%d entries: %+v", len(found), found[len(found)-1])
	}
}

func TestAMessageTooLargeToUnpackDoesNotEndTheRecording(t *testing.T) {
	reader := func(s *session) observer { return newWebSocket(s, &exchange{status: 101}) }
	large := message(0xc2, false, make([]byte, packedLimit+1<<20))
	turns := []string{""}
	for len(large) > 0 { // in pieces, as they come from the network
		n := min(len(large), 32<<10)
		turns, large = append(turns, string(large[:n]), ""), large[n:]
	}
	found := recorded(t, reader, append(turns, string(message(0x81, false, []byte("password=hunter2"))))...)
	if len(found) != 2 || string(found[1].answer.data) != "password=hunter2" || !found[0].answer.cut {
		t.Errorf("%d entries, the last with %v", len(found), found[len(found)-1].notes)
	}
}

func TestATargetMaySpeakFirst(t *testing.T) {
	address := raw(t, func(c *net.TCPConn) {
		fmt.Fprint(c, "SSH-2.0-server\r\n")
		read(t, c, len("SSH-2.0-client\r\n"))
		fmt.Fprint(c, "more")
	})
	r := start(t)
	c := r.tunnel(address)
	read(t, c, len("SSH-2.0-server\r\n"))
	fmt.Fprint(c, "SSH-2.0-client\r\n")
	if rest, _ := io.ReadAll(c); string(rest) != "more" {
		t.Errorf("%q", rest)
	}
	c.Close()
	if e := r.entries(1)[0]; string(e.answer) != "SSH-2.0-server\r\nmore" || string(e.request) != "SSH-2.0-client\r\n" {
		t.Errorf("%+v", e)
	}
}

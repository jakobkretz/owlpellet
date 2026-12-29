package proxy

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func answering(t *testing.T, body string) string {
	t.Helper()
	return raw(t, func(c *net.TCPConn) {
		for r := bufio.NewReader(c); ; {
			request, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s%s", len(body)+len(request.URL.Path), body, request.URL.Path)
		}
	})
}

func bodies(t *testing.T, c net.Conn, n int) string {
	t.Helper()
	var all []string
	for r := bufio.NewReader(c); len(all) < n; {
		response, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Error(err)
			break
		}
		body, _ := io.ReadAll(response.Body)
		all = append(all, string(body))
	}
	return strings.Join(all, " ")
}

func TestSeveralRequestsAtOnceKeepTheirOrder(t *testing.T) {
	a, b := answering(t, "a"), answering(t, "b")
	r := start(t)
	c := r.dial()
	for i, address := range []string{a, a, b, a} {
		fmt.Fprintf(c, "GET http://%s/%d HTTP/1.1\r\nHost: x\r\n\r\n", address, i)
	}
	if got := bodies(t, c, 4); got != "a/0 a/1 b/2 a/3" {
		t.Error(got)
	}
	r.entries(4)
}

func TestClientsThatStopSendingGetTheirAnswer(t *testing.T) {
	address := answering(t, "a")
	r := start(t)
	plain, tunnel := r.dial(), r.tunnel(address)
	fmt.Fprintf(plain, "GET http://%s/1 HTTP/1.1\r\nHost: x\r\n\r\n", address)
	fmt.Fprint(tunnel, "GET /1 HTTP/1.1\r\nHost: x\r\n\r\n")
	for _, c := range []*net.TCPConn{plain, tunnel} {
		_ = c.CloseWrite()
		if got := bodies(t, c, 1); got != "a/1" {
			t.Error(got)
		}
	}
}

// A request must never reach the host of an earlier one, or its cookies would, too.
func TestRequestsAfterOddOnesReachTheirOwnHost(t *testing.T) {
	for _, odd := range []string{
		"Upgrade: h2c\r\n\r\n", "Transfer-Encoding: x\r\n\r\n", "Content-Length: 0\r\nContent-Length: 0\r\n\r\n",
		"Content-Length : 0\r\n\r\n", "X: a\r\n Content-Length: 0\r\n\r\n",
		"Transfer-Encoding: chunked\r\n\r\nno size\r\n", "Transfer-Encoding: chunked\r\n\r\n1\r\naXX\r\n",
	} {
		a := raw(t, func(c *net.TCPConn) {
			for r := bufio.NewReader(c); ; {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.Contains(line, "/2") {
					t.Error("the first host got the request for the second")
				}
				if line == "\r\n" {
					fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na")
				}
			}
		})
		b := answering(t, "b")
		c := start(t).dial()
		fmt.Fprintf(c, "GET http://%s/1 HTTP/1.1\r\nHost: x\r\n%s", a, odd)
		if got := bodies(t, c, 1); got != "a" {
			t.Error(got)
		}
		fmt.Fprintf(c, "GET http://%s/2 HTTP/1.1\r\nHost: x\r\n\r\n", b)
		if got := bodies(t, c, 1); got != "b/2" {
			t.Error(got)
		}
	}
}

// curl takes the last length and goes on. The client has seen the end of such an answer, so what the
// first target still sends would be the answer of the second one for it.
func TestNoTargetAnswersForTheNext(t *testing.T) {
	const twice = "HTTP/1.1 200 OK\r\nContent-Length: 99999\r\nContent-Length: 1\r\n\r\na"
	for _, test := range []struct {
		asks, answer, note string
		entries            int
	}{
		{"", twice, noteGoesOn, 2}, {"Upgrade: h2c\r\n", twice, noteGoesOn, 2},
		{"", "HTTP/1.1 200 OK\r\nContent-Length: 99999\r\nX: y\rContent-Length: 1\r\n\r\na", noteGoesOn, 2},
		{"", "HTTP/1.1\x1c200 100\r\nContent-Length: 0\r\n\r\n", noteEnds, 2}, // a 200 for Python
		// Two answers for curl, and here for Ruby.
		{"", "HTTP/1.1 100 Continue\r\n\rx\r\nHTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", noteEnds, 2},
		{"", "HTTP/1.1 100 Continue\r\n \r\nHTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", noteGoesOn, 2},
		// Python does not wait for the real one, and LWP does not after the second 100.
		{"", "HTTP/1.1 103 Early Hints\r\n\r\n", noteGoesOn, 2}, {"Upgrade: x\r\n", "HTTP/1.1 103 Early Hints\r\n\r\n", noteGoesOn, 2},
		{"", "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 100 Continue\r\n\r\n", noteGoesOn, 2},
		{"", "HTTP/1.1 102 Processing\r\n\r\nHTTP/1.1 200 OK\r\n\r\na", noteGoesOn, 3},
		{"", "HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 99999\r\n\r\na", noteGoesOn, 3},
	} {
		next := make(chan struct{})
		a := raw(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 100))
			fmt.Fprint(c, test.answer)
			<-next
			for range 20 {
				fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na")
				time.Sleep(10 * time.Millisecond)
			}
		})
		b := raw(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 100))
			time.Sleep(100 * time.Millisecond)
			fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nb")
		})
		r := start(t)
		c := r.dial()
		fmt.Fprintf(c, "GET http://%s/1 HTTP/1.1\r\nHost: x\r\n%s\r\n", a, test.asks)
		read(t, c, len(test.answer))
		fmt.Fprintf(c, "GET http://%s/2 HTTP/1.1\r\nHost: x\r\n\r\n", b)
		time.Sleep(20 * time.Millisecond)
		close(next)
		if got := bodies(t, c, 1); got != "b" {
			t.Errorf("%v: %s", test, got)
		}
		c.Close()
		// The entry of an interim answer comes before that of its request.
		if found := r.entries(test.entries); !strings.Contains(found[test.entries-2].note, test.note) || found[test.entries-1].path != "/2" {
			t.Errorf("%v: %+v", test, found)
		}
	}
}

func TestTheNextTargetDoesNotCutAnAnswerWithoutALength(t *testing.T) {
	a := raw(t, func(c *net.TCPConn) {
		_, _ = c.Read(make([]byte, 100))
		fmt.Fprint(c, "HTTP/1.0 200 OK\r\n\r\none ")
		time.Sleep(100 * time.Millisecond)
		fmt.Fprint(c, "two")
	})
	c := start(t).dial()
	fmt.Fprintf(c, "GET http://%s/1 HTTP/1.1\r\nHost: x\r\n\r\n", a)
	read(t, c, len("HTTP/1.0 200 OK\r\n\r\none "))
	fmt.Fprintf(c, "GET http://%s/2 HTTP/1.1\r\nHost: x\r\n\r\n", answering(t, "b"))
	if rest, _ := io.ReadAll(c); string(rest) != "two" {
		t.Errorf("%q", rest)
	}
}

// A target that closes ends the connection of the client, too. A client that asks for another target
// at that moment gets no answer and asks again, so that target would get the request twice.
func TestNothingIsSentForAClientThatGetsNoAnswer(t *testing.T) {
	for _, next := range []string{"POST http://%s/2 HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", "CONNECT %s HTTP/1.1\r\n\r\n"} {
		a := raw(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 100))
			fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na")
		})
		asked := make(chan struct{}, 1)
		b := raw(t, func(*net.TCPConn) { asked <- struct{}{} })
		r := start(t)
		c := r.dial()
		fmt.Fprintf(c, "GET http://%s/1 HTTP/1.1\r\nHost: x\r\n\r\n", a)
		_, _ = io.ReadAll(c)
		fmt.Fprintf(c, next, b)
		select {
		case <-asked:
			t.Errorf("%q reached the target", next)
		case <-time.After(50 * time.Millisecond):
		}
		r.entries(1)
	}
}

func TestARefusalComesAfterTheAnswerBefore(t *testing.T) {
	for _, next := range []string{"GET http:// HTTP/1.1\r\n\r\n", "GET http://x/ HTTP/1.1\r\nA: " + strings.Repeat("a", headLimit+1)} {
		a := raw(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 100))
			time.Sleep(50 * time.Millisecond)
			fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na")
			_, _ = c.Read(make([]byte, 100))
		})
		c := start(t).dial()
		go fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: x\r\n\r\n%s", a, next)
		if got, _ := io.ReadAll(c); !strings.HasPrefix(string(got), "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\naHTTP/1.1 4") {
			t.Errorf("%.40q: %q", next, got)
		}
	}
}

// Only the head of the answer says how to read what the client sends next.
func TestAChangeOfProtocolIsWaitedFor(t *testing.T) {
	const changed = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"
	hi := string(message(0x81, true, []byte("hi"))) // not a line, so nobody may wait for the end of one
	for _, test := range []struct {
		before string // a request
		parts  []string
	}{
		{"", []string{changed[:20], changed[20:]}},
		{"", []string{"HTTP/1.1 103 Early Hints\r\n\r\n", changed[:20], changed[20:]}},
		{"GET http://%s/ HTTP/1.1\r\nHost: x\r\n\r\n", []string{"HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n", "a" + changed[:20], changed[20:]}},
	} {
		address := raw(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 500))
			for _, part := range test.parts {
				time.Sleep(20 * time.Millisecond)
				fmt.Fprint(c, part)
			}
			for whole := ""; !strings.HasSuffix(whole, hi); { // the second request can come before it
				whole += read(t, c, 1)
			}
			fmt.Fprint(c, hi)
		})
		c := start(t).dial()
		asks := strings.ReplaceAll(test.before+"GET http://%s/ HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\n\r\n", "%s", address)
		fmt.Fprint(c, asks)
		read(t, c, len(strings.Join(test.parts, "")))
		fmt.Fprint(c, hi)
		if got := read(t, c, len(hi)); got != hi {
			t.Errorf("%q: %q", test, got)
		}
	}
}

// The first target could take what follows for a part of its own protocol.
func TestARequestBehindAnUpgradeWaitsForTheAnswer(t *testing.T) {
	a := raw(t, func(c *net.TCPConn) {
		_, _ = c.Read(make([]byte, 500))
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na")
		if more, _ := io.ReadAll(c); len(more) > 0 {
			t.Errorf("the first target also got %q", more)
		}
	})
	c := start(t).dial()
	fmt.Fprintf(c, "GET http://%s/1 HTTP/1.1\r\nHost: x\r\nUpgrade: x\r\n\r\nGET http://%s/2 HTTP/1.1\r\nHost: x\r\n\r\n", a, answering(t, "b"))
	if got := bodies(t, c, 2); got != "a b/2" {
		t.Error(got)
	}
}

// A target can answer before it has the whole body, and a body can look like a request.
func TestABodyAfterTheAnswerIsNoRequest(t *testing.T) {
	const head, body, ok = "Content-Length: 26\r\n\r\n", "GET http://x/ HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"
	got := make(chan string, 1)
	a := raw(t, func(c *net.TCPConn) {
		read(t, c, len("POST / HTTP/1.1\r\n"+head))
		fmt.Fprint(c, ok)
		got <- read(t, c, len(body))
	})
	c := start(t).dial()
	fmt.Fprintf(c, "POST http://%s/ HTTP/1.1\r\n%s", a, head)
	read(t, c, len(ok))
	fmt.Fprint(c, body)
	select {
	case found := <-got:
		if found != body {
			t.Errorf("%q", found)
		}
	case <-time.After(2 * time.Second):
		t.Error("the target did not get the body")
	}
}

// For the target, what comes at once behind an odd request can be a part of it.
func TestNoOtherHostGetsWhatFollowsAnOddRequest(t *testing.T) {
	for _, odd := range []string{"Content-Length : 0\r\n\r\n", "Content-Length : 3\r\n\r\nabc", "Transfer-Encoding : chunked\r\n\r\n0\r\n\r\n"} {
		got := make(chan struct{}, 1)
		a := raw(t, func(c *net.TCPConn) {
			for r := bufio.NewReader(c); ; {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.Contains(line, "/next") {
					got <- struct{}{}
				}
			}
		})
		fmt.Fprintf(start(t).dial(), "POST http://%s/ HTTP/1.1\r\n%sGET http://%s/next HTTP/1.1\r\nCookie: s=1\r\n\r\n", a, odd, unused(t))
		select {
		case <-got:
		case <-time.After(2 * time.Second):
			t.Errorf("%q: the next request went to another host", odd)
		}
	}
}

func TestAnUnfinishedHeadReachesTheTarget(t *testing.T) {
	for _, half := range []bool{false, true} {
		seen := make(chan string, 1)
		address := raw(t, func(c *net.TCPConn) {
			b := make([]byte, 100)
			n, _ := io.ReadAtLeast(c, b, 5)
			seen <- string(b[:n])
			fmt.Fprint(c, "old")
		})
		c := start(t).dial()
		fmt.Fprintf(c, "GET http://%s/\r\n", address)
		if half {
			_ = c.CloseWrite()
		}
		if got := <-seen; got != "GET /\r\n" {
			t.Errorf("%q", got)
		}
		if got, _ := io.ReadAll(c); string(got) != "old" {
			t.Errorf("%q", got)
		}
	}
}

func TestAnEarlyAnswerIsNotLostInAReset(t *testing.T) {
	address := raw(t, func(c *net.TCPConn) {
		read(t, c, 10)
		fmt.Fprint(c, "HTTP/1.1 413 Too large\r\nContent-Length: 2\r\nConnection: close\r\n\r\nno")
		_ = c.CloseWrite()
		_, _ = io.Copy(io.Discard, c)
	})
	r := start(t)
	for range 10 {
		c := r.dial()
		fmt.Fprintf(c, "POST http://%s/ HTTP/1.1\r\nContent-Length: 5000000\r\n\r\n", address)
		go func() { _, _ = c.Write(make([]byte, 5000000)) }()
		time.Sleep(20 * time.Millisecond)
		if got, err := io.ReadAll(c); !strings.HasSuffix(string(got), "\r\n\r\nno") || err != nil {
			t.Errorf("%q %v", got, err)
		}
	}
}

func TestASlowAnswerIsNotCutAfterTheClientStopsSending(t *testing.T) {
	address := raw(t, func(c *net.TCPConn) {
		read(t, c, 10)
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\n\r\n")
		for range 10 {
			fmt.Fprint(c, "x")
			time.Sleep(100 * time.Millisecond)
		}
	})
	r := startWith(t, func(p *proxy) { p.linger = 300 * time.Millisecond })
	plain, tunnel := r.dial(), r.tunnel(address)
	fmt.Fprintf(plain, "GET http://%s/ HTTP/1.1\r\n\r\n", address)
	fmt.Fprint(tunnel, "GET / HTTP/1.1\r\n\r\n")
	for _, c := range []*net.TCPConn{plain, tunnel} {
		_ = c.CloseWrite()
	}
	for _, c := range []*net.TCPConn{plain, tunnel} {
		if got, _ := io.ReadAll(c); !strings.HasSuffix(string(got), "xxxxxxxxxx") {
			t.Errorf("%q", got)
		}
	}
	r.entries(2)
}

func TestAnEmptyLineAfterAnAnswer(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nx\r\n"
	found := recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\n", ok, "GET /2 HTTP/1.1\r\n\r\n", ok)
	if len(found) != 2 || found[1].status != 200 || len(found[1].notes) > 0 {
		t.Errorf("%+v", found)
	}
}

// refusing is a target that takes nothing, but whose answer still comes, piece by piece.
type refusing struct {
	answer io.Reader
	closed atomic.Bool
}

func (c *refusing) Read(b []byte) (int, error) {
	time.Sleep(time.Millisecond)
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	return c.answer.Read(b[:min(len(b), 100)])
}
func (c *refusing) Write([]byte) (int, error)       { return 0, syscall.EPIPE }
func (c *refusing) Close() error                    { c.closed.Store(true); return nil }
func (c *refusing) CloseWrite() error               { return nil }
func (c *refusing) SetReadDeadline(time.Time) error { return nil }

// instant is a target that has answered before Write returns.
type instant struct {
	refusing
	s *session
}

func (c *instant) Write(b []byte) (int, error) {
	c.s.see(false, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	return len(b), nil
}

func TestARequestIsRecordedBeforeItIsSent(t *testing.T) {
	for _, plain := range []bool{true, false} {
		out := &recorder{finished: make(chan finished, 9), sessions: map[*session]struct{}{}}
		s := out.session("", "h", 1, false)
		to := &instant{s: s}
		for _, request := range []string{"GET /1 HTTP/1.1\r\n\r\n", "GET /2 HTTP/1.1\r\n\r\n"} {
			if plain {
				(&plainTarget{conn: &patient{halfCloser: to}, s: s}).send([]byte(request))
			} else {
				_, _ = newProxy(nil, out, 0).pass(s, true, to, strings.NewReader(request))
			}
		}
		s.end(true, noteTargetLeft)
		if len(out.finished) != 2 {
			t.Fatalf("plain %v: %d entries", plain, len(out.finished))
		}
		for _, path := range []string{"/1", "/2"} {
			if e := <-out.finished; e.path != path || e.status != 200 || len(e.notes) > 0 {
				t.Errorf("plain %v: %q %d %v", plain, e.path, e.status, e.notes)
			}
		}
	}
}

func TestAnAnswerArrivesWholeWhenTheTargetStopsReading(t *testing.T) {
	answer := "HTTP/1.1 413 Too large\r\nContent-Length: 5000\r\n\r\n" + strings.Repeat("x", 5000)
	const request = "POST / HTTP/1.1\r\nContent-Length: 9\r\n\r\n"
	r := start(t)
	p := newProxy(nil, r.out, 0)
	for _, plain := range []bool{false, true} {
		sides := make(chan *net.TCPConn, 1)
		c, err := net.Dial("tcp", raw(t, func(c *net.TCPConn) { sides <- c; time.Sleep(5 * time.Second) }))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(c, request)
		side := peeked{<-sides, nil}
		side.r = bufio.NewReader(side.TCPConn)
		target, s := &refusing{answer: strings.NewReader(answer)}, r.out.session("", "h", 1, false)
		go func() {
			if !plain {
				p.relay(s, side, target)
				return
			}
			to := &plainTarget{conn: &patient{halfCloser: target, linger: p.linger}, s: s, gone: make(chan struct{})}
			go p.answers(to, side.TCPConn)
			if p.passOn(side, to, []byte(request)) {
				t.Error("the request counts as sent")
			}
		}()
		if got := read(t, c, len(answer)); got != answer {
			t.Errorf("plain %v: %.80q", plain, got)
		}
		c.Close()
	}
	for _, e := range r.entries(2) {
		if string(e.answer) != answer {
			t.Errorf("recorded %d bytes, %q", len(e.answer), e.note)
		}
	}
}

func TestASlowClientThatStopsSendingGetsTheWholeAnswer(t *testing.T) {
	var p *proxy
	startWith(t, func(made *proxy) { p = made })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	narrow := net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 1<<10) })
	}}
	c, err := narrow.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	served, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = served.(*net.TCPConn).SetWriteBuffer(1 << 10)
	go p.serve(served.(*net.TCPConn))
	const size = 25_000 // it is recorded to its end while the last piece still waits for room
	fmt.Fprintf(c, "GET http://%s HTTP/1.1\r\nHost: a\r\n\r\n", answering(t, strings.Repeat("x", size-1)))
	time.Sleep(150 * time.Millisecond)
	_ = c.(*net.TCPConn).CloseWrite()
	time.Sleep(50 * time.Millisecond)
	if got := bodies(t, c, 1); len(got) != size {
		t.Errorf("%d of %d bytes came", len(got), size)
	}
}

func TestAfterARefusalTheNextRequestReachesItsOwnHost(t *testing.T) {
	const head, refusal = "Expect: 100-continue\r\nContent-Length: 5\r\n\r\n", "HTTP/1.1 401 No\r\nContent-Length: 0\r\n\r\n"
	for i, late := range []string{"", "hello"} { // Go sends the body all the same
		got := make(chan string, 1)
		refusing := raw(t, func(c *net.TCPConn) {
			read(t, c, len("POST / HTTP/1.1\r\n"+head))
			fmt.Fprint(c, refusal)
			more, _ := io.ReadAll(c)
			got <- string(more)
		})
		r := start(t)
		c := r.dial()
		fmt.Fprintf(c, "POST http://%s/ HTTP/1.1\r\n%s%s", refusing, credentials, head)
		read(t, c, len(refusal))
		fmt.Fprint(c, late)
		fmt.Fprintf(c, "GET http://%s/next HTTP/1.1\r\nHost: b\r\n%s\r\n", answering(t, "b"), credentials)
		if answer := bodies(t, c, 1); answer != "b/next" {
			t.Errorf("%q: %q", late, answer)
		}
		if more := <-got; more != late {
			t.Errorf("the target that refused also got %q", more)
		}
		if e := r.entries(2 + i)[1+i]; e.path != "/next" || e.status != 200 || e.note != "" {
			t.Errorf("%q: %+v", late, e)
		}
	}
}

func TestAfterTheStopNothingIsSentUnrecorded(t *testing.T) {
	got := make(chan string, 9)
	address := raw(t, func(c *net.TCPConn) {
		for b := make([]byte, 1000); ; {
			n, err := c.Read(b)
			if err != nil {
				return
			}
			got <- string(b[:n])
		}
	})
	r := start(t)
	clients := []*net.TCPConn{r.dial(), r.tunnel(address)}
	for _, c := range clients {
		fmt.Fprintf(c, "GET http://%s/1 HTTP/1.1\r\n\r\n", address)
		<-got
	}
	r.closed = true
	if err := r.out.close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	for _, c := range clients {
		fmt.Fprintf(c, "GET http://%s/2 HTTP/1.1\r\n\r\n", address)
	}
	select {
	case sent := <-got:
		t.Errorf("%q", sent)
	case <-time.After(200 * time.Millisecond):
	}
}

// Between the stop and the end of a connection, a request is still recorded, so it is sent.
func TestWhatIsRecordedDuringTheStopIsSent(t *testing.T) {
	const request = "GET / HTTP/1.1\r\n\r\n"
	for _, over := range []bool{false, true} {
		out := &recorder{finished: make(chan finished, 9), sessions: map[*session]struct{}{}}
		s := out.session("", "h", 1, false)
		out.stopped.Store(true)
		if over {
			s.end(false, noteStopped)
		}
		var tunnel bytes.Buffer
		_, _ = newProxy(nil, out, 0).pass(s, true, &tunnel, strings.NewReader(request))
		plain := (&plainTarget{conn: &patient{halfCloser: &instant{s: s}}, s: s}).send([]byte(request))
		if (tunnel.Len() == 0) != over || plain == over {
			t.Errorf("over %v: sent %q and %v", over, tunnel.String(), plain)
		}
	}
}

func TestAClientThatStopsWithinABodyGetsItsAnswer(t *testing.T) {
	address := raw(t, func(c *net.TCPConn) {
		_, _ = io.Copy(io.Discard, c)
		fmt.Fprint(c, "HTTP/1.1 400 Bad\r\nContent-Length: 3\r\n\r\nbad")
	})
	r := start(t)
	for _, rest := range []string{"Content-Length: 100\r\n\r\nabc", "Transfer-Encoding: chunked\r\n\r\nzz\r\nabc", "Transfer-Encoding: chunked\r\n\r\n5\r\nab", "Expect: 100-continue\r\nContent-Length: 5\r\n\r\n"} {
		plain, tunnel := r.dial(), r.tunnel(address)
		fmt.Fprintf(plain, "POST http://%s/ HTTP/1.1\r\n%s", address, rest)
		fmt.Fprintf(tunnel, "POST / HTTP/1.1\r\n%s", rest)
		for _, c := range []*net.TCPConn{plain, tunnel} {
			_ = c.CloseWrite()
			if got, err := io.ReadAll(c); !strings.HasSuffix(string(got), "\r\n\r\nbad") || err != nil {
				t.Errorf("%q: %q %v", rest, got, err)
			}
		}
	}
	for _, e := range r.entries(8) {
		note := noteBroken
		if strings.Contains(string(e.request), "zz") { // nobody can say where it ends
			note = ""
		}
		if e.status != 400 || e.note != note {
			t.Errorf("%q: %d %q", e.request, e.status, e.note)
		}
	}
}

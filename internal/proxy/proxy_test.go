package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	framing2 "golang.org/x/net/http2"
)

type rig struct {
	t       *testing.T
	address string
	out     *recorder
	closed  bool
}

type entry struct {
	method, path, query, protocol, note string
	port, status                        int
	isTLS                               bool
	request, answer                     []byte
}

func start(t *testing.T) *rig { t.Helper(); return startWith(t, func(*proxy) {}) }

func startWith(t *testing.T, change func(*proxy)) *rig {
	t.Helper()
	ca, err := openAuthority(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := openRecorder(filepath.Join(t.TempDir(), "a #?%.db"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := newProxy(ca, out, l.Addr().(*net.TCPAddr).Port)
	change(p)
	go accept(l, p)
	r := &rig{t: t, address: l.Addr().String(), out: out}
	t.Cleanup(func() {
		l.Close()
		if !r.closed {
			r.out.close(5 * time.Second)
		}
	})
	return r
}

func (r *rig) waitForStart() {
	for range 100 {
		if c, err := net.Dial("tcp", r.address); err == nil {
			c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.t.Fatal("the proxy did not start")
}

// entries waits for n of them and fails when there are more.
func (r *rig) entries(n int) []entry {
	r.t.Helper()
	var found []entry
	for range 100 {
		found = nil
		rows, err := r.out.db.Query("SELECT method, path, query, protocol, ifnull(error, ''), port, ifnull(status, -1), is_tls, request_raw, ifnull(response_raw, x'') FROM exchanges ORDER BY created_at, id")
		if err != nil {
			r.t.Fatal(err)
		}
		for rows.Next() {
			var e entry
			if err := rows.Scan(&e.method, &e.path, &e.query, &e.protocol, &e.note, &e.port, &e.status, &e.isTLS, &e.request, &e.answer); err != nil {
				r.t.Fatal(err)
			}
			found = append(found, e)
		}
		rows.Close()
		if len(found) >= n {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(found) != n {
		r.t.Fatalf("%d entries instead of %d: %+v", len(found), n, found)
	}
	return found
}

func (r *rig) dial() *net.TCPConn {
	r.t.Helper()
	c, err := net.Dial("tcp", r.address)
	if err != nil {
		r.t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	r.t.Cleanup(func() { c.Close() })
	return c.(*net.TCPConn)
}

func (r *rig) tunnel(address string) *net.TCPConn {
	r.t.Helper()
	c := r.dial()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\n\r\n", address)
	answer := make([]byte, len("HTTP/1.1 200 Connection established\r\n\r\n"))
	if _, err := io.ReadFull(c, answer); err != nil || !bytes.HasPrefix(answer, []byte("HTTP/1.1 200")) {
		r.t.Fatalf("%v %q", err, answer)
	}
	return c
}

// raw is a target that gives fixed answers, one for each time it is told to read n bytes.
func raw(t *testing.T, serve func(*net.TCPConn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); serve(c.(*net.TCPConn)) }()
		}
	}()
	return l.Addr().String()
}

func read(t *testing.T, r io.Reader, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		t.Errorf("%v after %q", err, b)
	}
	return string(b)
}

func client(r *rig, change func(*http.Transport)) *http.Client {
	proxy, _ := url.Parse("http://" + r.address)
	transport := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	if change != nil {
		change(transport)
	}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

func TestOddRequestsPassUnchanged(t *testing.T) {
	requests := []string{
		"GET /a HTTP/1.1\r\nhOsT:  x  \r\nEmpty:\r\nX : y\r\n\r\n",
		"GET /\xff\x01 HTTP/1.1\nHost: x\n\n",
		"POST /b HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: xchunked\r\nContent-Length: 3\r\n\r\nabc",
		"POST /c HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nContent-Length: 4\r\n\r\n1;ext=1\r\na\r\n0\r\nTrailer: 1\r\n\r\nGET /smuggled HTTP/1.1\r\nX: ",
		"FOO  /d  HTTP/9.9\r\n\r\n",
		"POST /e HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\nContent-Length: 3\r\n\r\nabc",
		"POST /f HTTP/1.1\r\nHost: x\r\n Content-Length: 3\r\n\r\nabc",
	}
	r := start(t)
	for _, request := range requests {
		seen := make(chan string, 2)
		address := raw(t, func(c *net.TCPConn) {
			b := make([]byte, len(request))
			n, _ := io.ReadFull(c, b)
			seen <- string(b[:n])
			fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		})
		fmt.Fprint(r.tunnel(address), request)
		if got := <-seen; got != request {
			t.Errorf("in a tunnel: %q instead of %q", got, request)
		}
		space := strings.IndexByte(request, ' ') + 1
		path := request[space:]
		if strings.HasPrefix(path, " ") {
			continue // no address can be put before this path
		}
		fmt.Fprint(r.dial(), request[:space]+"http://"+address+path)
		if got := <-seen; got != request {
			t.Errorf("over plain HTTP: %q instead of %q", got, request)
		}
	}
}

func TestRecordsExactRequestAndReadableAnswer(t *testing.T) {
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	fmt.Fprint(z, "readable")
	z.Close()
	head := "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nTransfer-Encoding: chunked\r\n\r\n"
	request := "POST /a.b/c.php?x=1 HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n2;e\r\nab\r\n0\r\n\r\n"
	address := raw(t, func(c *net.TCPConn) {
		for range 2 {
			read(t, c, len(request))
			// Byte by byte, so that every border between two reads is tried.
			for _, b := range []byte(fmt.Sprintf("HTTP/1.1 100 Continue\r\n\r\n%s%x\r\n%s\r\n0\r\nX-End: 1\r\n\r\n", head, packed.Len(), packed.Bytes())) {
				_, _ = c.Write([]byte{b})
			}
		}
	})
	r := start(t)
	c := r.tunnel(address)
	for i := range 2 {
		for _, b := range []byte(request) {
			_, _ = c.Write([]byte{b})
		}
		for _, e := range r.entries(i + 1) {
			if string(e.request) != request || e.method != "POST" || e.path != "/a.b/c.php" || e.query != "x=1" || e.note != "" {
				t.Errorf("%+v", e)
			}
			if want := head[:len(head)-2] + "X-End: 1\r\n\r\nreadable"; string(e.answer) != want || e.status != 200 {
				t.Errorf("%q instead of %q", e.answer, want)
			}
		}
	}
}

func TestPlainRequestsGoToTheirOwnHosts(t *testing.T) {
	answer := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			fmt.Fprint(w, name, r.URL, string(body), r.Header["Proxy-Connection"])
		}))
	}
	one, two := answer("one"), answer("two")
	defer one.Close()
	defer two.Close()
	r := start(t)
	c := r.dial()
	reader := bufio.NewReader(c)
	for i, server := range []*httptest.Server{one, one, two, one} {
		fmt.Fprintf(c, "POST %s?q HTTP/1.1\r\nHost: x\r\nProxy-Connection: keep-alive\r\nContent-Length: 2\r\n\r\nhi", server.URL)
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(i, err)
		}
		body, _ := io.ReadAll(response.Body)
		want := map[*httptest.Server]string{one: "one/?qhi[]", two: "two/?qhi[]"}[server]
		if string(body) != want {
			t.Errorf("%q instead of %q", body, want)
		}
	}
	for _, e := range r.entries(4) {
		if e.status != 200 || e.note != "" || bytes.Contains(e.request, []byte("Proxy-")) {
			t.Errorf("%+v", e)
		}
	}
}

func TestHTTP2WithAndWithoutTLS(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Trailer", "Grpc-Status")
		fmt.Fprintf(w, "%s %d", r.Proto, len(body))
		w.Header().Set("Grpc-Status", "0")
	})
	for _, withTLS := range []bool{true, false} {
		target := httptest.NewUnstartedServer(handler)
		target.Config.Protocols = new(http.Protocols)
		target.Config.Protocols.SetHTTP2(withTLS)
		target.Config.Protocols.SetUnencryptedHTTP2(!withTLS)
		target.EnableHTTP2 = true
		r := start(t)
		var c *http.Client
		if withTLS {
			target.StartTLS()
			c = client(r, func(t *http.Transport) { t.ForceAttemptHTTP2 = true })
		} else {
			target.Start()
			c = client(r, func(t *http.Transport) {
				t.Proxy = nil
				t.Protocols = new(http.Protocols)
				t.Protocols.SetUnencryptedHTTP2(true)
				t.DialContext = func(_ context.Context, _, address string) (net.Conn, error) { return r.tunnel(address), nil }
			})
		}
		var all sync.WaitGroup
		for range 20 {
			all.Go(func() {
				response, err := c.Post(target.URL+"/p?q=1", "text/x", strings.NewReader(strings.Repeat("x", 100_000)))
				if err != nil {
					t.Error(err)
					return
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				if string(body) != "HTTP/2.0 100000" {
					t.Errorf("%q", body)
				}
			})
		}
		all.Wait()
		for _, e := range r.entries(20) {
			head, body, _ := strings.Cut(string(e.request), "\r\n\r\n")
			if e.protocol != "http2" || e.isTLS != withTLS || e.status != 200 || e.note != "" || e.path != "/p" || len(body) != 100_000 || !strings.HasPrefix(head, "POST /p?q=1 HTTP/2.0\r\nhost: 127.0.0.1") {
				t.Errorf("%s %+v", head, e.note)
			}
			if !strings.Contains(string(e.answer), "grpc-status: 0\r\n\r\nHTTP/2.0 100000") {
				t.Errorf("%q", e.answer)
			}
		}
		target.Close()
	}
}

// Browsers send the priority, and some servers pad what they send.
func TestHTTP2PriorityAndPaddingAreNoContent(t *testing.T) {
	var client, target bytes.Buffer
	c, s := framing2.NewFramer(&client, nil), framing2.NewFramer(&target, nil)
	_ = c.WriteHeaders(framing2.HeadersFrameParam{StreamID: 1, BlockFragment: fields(":method", "POST", ":path", "/a", "x-a", "b"), EndHeaders: true, PadLength: 5, Priority: framing2.PriorityParam{Exclusive: true, Weight: 255}})
	_ = c.WriteDataPadded(1, false, []byte("hel"), make([]byte, 9))
	_ = c.WriteDataPadded(1, true, []byte("lo"), nil)
	_ = s.WriteHeaders(framing2.HeadersFrameParam{StreamID: 1, BlockFragment: fields(":status", "200"), EndHeaders: true, PadLength: 3})
	_ = s.WriteDataPadded(1, true, []byte("answer"), make([]byte, 200))
	for _, size := range []int{1, 7, 1000} {
		var turns []string
		for part := range slices.Chunk(client.Bytes(), size) {
			turns = append(turns, string(part), "")
		}
		for part := range slices.Chunk(target.Bytes(), size) {
			turns = append(turns, "", string(part))
		}
		found := recorded(t, http2Reader, turns...)
		if len(found) != 1 || string(found[0].head) != "POST /a HTTP/2.0\r\nx-a: b\r\n\r\n" || string(found[0].request.data) != "hello" || string(found[0].answer.data) != "answer" || len(found[0].notes) > 0 {
			t.Errorf("in pieces of %d: %+v", size, found)
		}
	}
}

func TestTheDurationIsTheWaitForTheAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(200)
		_ = http.NewResponseController(w).Flush()
		time.Sleep(300 * time.Millisecond)
	}))
	defer server.Close()
	r := start(t)
	body, slow := io.Pipe()
	go func() { time.Sleep(300 * time.Millisecond); fmt.Fprint(slow, "body"); slow.Close() }()
	answer, err := client(r, func(*http.Transport) {}).Post(server.URL, "text/plain", body)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, answer.Body)
	answer.Body.Close()
	r.entries(1)
	var ms int
	if err := r.out.db.QueryRow("SELECT roundtrip_ms FROM exchanges").Scan(&ms); err != nil || ms < 190 || ms > 450 {
		t.Errorf("%d ms, %v", ms, err)
	}
}

func TestTargetProblemsReachTheClientAndTheHistory(t *testing.T) {
	r := start(t)
	c := r.dial()
	fmt.Fprint(c, "GET http://127.0.0.1:1/y HTTP/1.1\r\n\r\n")
	if got, _ := io.ReadAll(c); !strings.HasPrefix(string(got), "HTTP/1.1 502") {
		t.Errorf("%q", got)
	}
	c = r.dial()
	fmt.Fprint(c, "POST http://127.0.0.1:1/body HTTP/1.1\r\nContent-Length: 3\r\n\r\na=1")
	if got, _ := io.ReadAll(c); !strings.HasPrefix(string(got), "HTTP/1.1 502") || strings.Contains(string(got), "recorded") {
		t.Errorf("%q", got)
	}
	r.entries(2)
	c = r.dial()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\n\r\n", r.address)
	if got, _ := io.ReadAll(c); !strings.Contains(string(got), "does not connect to itself") {
		t.Errorf("%q", got)
	}
	for i, want := range []string{"GET /y dial.*refused", "POST /body dial.*refused; " + noteIncomplete, "CONNECT " + r.address + " the proxy.*itself"} {
		e := r.entries(3)[i]
		if got := e.method + " " + e.path + " " + e.note; !regexp.MustCompile("^"+want+"$").MatchString(got) || e.status != -1 {
			t.Errorf("%q instead of %q", got, want)
		}
	}
}

func TestUnfinishedAndOddAnswersAreRecorded(t *testing.T) {
	cases := []struct{ request, answer, wantNote, wantBody string }{
		{"GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\n\r\nto the end", "", "to the end"},
		{"HEAD / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n", "", ""},
		{"GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 50\r\n\r\npart", noteTargetLeft, "part"},
		{"GET / HTTP/1.1\r\n\r\n", "SSH-2.0-x\r\n", "the answer is not HTTP", "SSH-2.0-x\r\n"},
		{"GET / HTTP/1.1\r\nno end", "HTTP/1.1 408 Too slow\r\nContent-Length: 0\r\n\r\n", noteTargetLeft + "; " + noteIncomplete, ""},
		{"GET / HTTP/1.1\r\n\r\n", "", noteTargetLeft, ""},
		{"GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 100 Continue\r\n\r\n", noteTargetLeft, ""},
	}
	for _, c := range cases {
		r := start(t)
		address := raw(t, func(conn *net.TCPConn) { read(t, conn, len(c.request)); fmt.Fprint(conn, c.answer) })
		tunnel := r.tunnel(address)
		fmt.Fprint(tunnel, c.request)
		if got, _ := io.ReadAll(tunnel); string(got) != c.answer {
			t.Errorf("%q instead of %q", got, c.answer)
		}
		tunnel.Close()
		t.Logf("%q", c.request+c.answer)
		e := r.entries(1)[0]
		if e.note != c.wantNote || !bytes.HasSuffix(e.answer, []byte(c.wantBody)) || string(e.request) != c.request {
			t.Errorf("%q: %+v %q", c.answer, e.note, e.answer)
		}
		if final := c.answer != "" && !strings.HasPrefix(c.answer, "HTTP/1.1 100"); final != (e.status >= 0) {
			t.Errorf("%q: status %d", c.answer, e.status)
		}
	}
}

func TestMoreAnswersThanRequests(t *testing.T) {
	const request = "POST / HTTP/1.1\r\nContent-Length: 3\r\n\r\nabc"
	const answer = "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n"
	address := raw(t, func(c *net.TCPConn) { read(t, c, len(request)); fmt.Fprint(c, answer+"1"+answer+"2") })
	r := start(t)
	c := r.tunnel(address)
	fmt.Fprint(c, request)
	_, _ = io.ReadAll(c)
	found := r.entries(2)
	if !strings.Contains(found[1].note, "without a request") || !bytes.HasSuffix(found[1].answer, []byte("2")) {
		t.Errorf("%+v", found[1])
	}
}

// Ruby and curl go on without a body that was refused. The request can come in pieces.
func TestAfterARefusalTheNextRequestIsNoBody(t *testing.T) {
	const refusal = "HTTP/1.1 401 No\r\nContent-Length: 0\r\n\r\n"
	for _, length := range []string{"Content-Length: 99", "Transfer-Encoding: chunked"} {
		for _, pieces := range [][]string{{"GET /2 HTTP/1.1\r\n\r\n"}, {"GET /", "2 HTTP/1.1\r\n", "\r\n"}, {"\r\nDELETE /2 b HTTP/1.1\r\n\r\n"}, {"OPTIONS * HTTP/1.1\r\n\r\n"}, {"GET  /2 HTTP/1.1\r\n\r\n"}} {
			if len(length) < 20 && strings.HasPrefix(pieces[0], "GET  ") {
				continue // this can only be a body
			}
			turns := []string{"POST /1 HTTP/1.1\r\nExpect: 100-continue\r\n" + length + "\r\n\r\n", refusal}
			for _, piece := range pieces {
				turns = append(turns, piece, "")
			}
			found := recorded(t, nil, append(turns, "", refusal, "GET /3 HTTP/1.1\r\n\r\n", refusal)...)
			if len(found) != 3 || found[0].path != "/1" || !strings.HasSuffix(strings.Join(pieces, ""), string(found[1].head)) || found[1].status != 401 || len(found[1].notes) > 0 || found[2].path != "/3" || found[2].status != 401 {
				t.Errorf("%s %q: %+v", length, pieces, found)
			}
		}
	}
}

func TestRefusedBodyDoesNotSwallowTheNextRequest(t *testing.T) {
	const first = "POST /1 HTTP/1.1\r\nExpect: 100-continue\r\nContent-Length: 9\r\n\r\n"
	const second = "GET /2 HTTP/1.1\r\n\r\n"
	const answer = "HTTP/1.1 417 No\r\nContent-Length: 0\r\n\r\n"
	address := raw(t, func(c *net.TCPConn) {
		read(t, c, len(first))
		fmt.Fprint(c, answer)
		read(t, c, len(second))
		fmt.Fprint(c, answer)
	})
	r := start(t)
	c := r.tunnel(address)
	fmt.Fprint(c, first)
	read(t, c, len(answer))
	fmt.Fprint(c, second)
	read(t, c, len(answer))
	if found := r.entries(2); found[0].path != "/1" || found[0].note != noteIncomplete || found[1].path != "/2" || found[1].status != 417 || found[1].note != "" {
		t.Errorf("%+v", found)
	}
}

// Go sends a body that the target has refused all the same.
func TestABodyAfterItsRefusalIsNoRequest(t *testing.T) {
	const next, refusal = "GET /2 HTTP/1.1\r\n\r\n", "HTTP/1.1 401 No\r\nContent-Length: 0\r\n\r\n"
	for _, test := range []struct {
		length string
		pieces []string
	}{
		{"Content-Length: 10", []string{"0123456789"}},
		{"Content-Length: 10", []string{"01234"}}, // the client leaves within it
		{"Content-Length: 21", []string{"0", "GET / HTTP/1.1\r\n\r\nab"}},
		{"Content-Length: 10", []string{"\r\n{\"a\": 1}"}},
		{"Transfer-Encoding: chunked", []string{"a\r\n01234", "56789\r\n0\r\n\r\n"}},
	} {
		t.Run(fmt.Sprintf("%.6q", test.pieces), func(t *testing.T) {
			turns := []string{"POST /1?a HTTP/1.1\r\nExpect: 100-continue\r\n" + test.length + "\r\n\r\n", refusal}
			for _, piece := range test.pieces {
				turns = append(turns, piece, "")
			}
			body, entries, notes := strings.Join(test.pieces, ""), 3, []string{noteLateBody}
			if body == "01234" {
				entries, notes = 2, []string{noteLateBody, noteTargetLeft, noteIncomplete}
			} else {
				turns = append(turns, next[:5], "", next[5:], refusal)
			}
			found := recorded(t, nil, turns...)
			if len(found) != entries {
				t.Fatalf("%+v", found)
			}
			if e := found[0]; e.method != "POST" || e.status != 401 || !slices.Equal(e.notes, []string{noteIncomplete}) {
				t.Errorf("%+v", e)
			}
			if e := found[1]; e.method != "" || e.path != "/1?a" || e.status != 0 || len(e.head) > 0 || string(e.request.data) != body || !slices.Equal(e.notes, notes) || !found[0].created.Before(e.created) {
				t.Errorf("%+v", e)
			}
			if e := found[entries-1]; entries == 3 && (e.method != "GET" || e.path != "/2" || e.status != 401 || len(e.notes) > 0 || !found[1].created.Before(e.created)) {
				t.Errorf("%+v", e)
			}
		})
	}
}

func TestABodyAfterAnEarlySuccessBelongsToItsRequest(t *testing.T) {
	const head = "POST /1 HTTP/1.1\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n"
	const answer = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"
	address := raw(t, func(c *net.TCPConn) {
		read(t, c, len(head))
		fmt.Fprint(c, answer)
		read(t, c, len("hello"))
	})
	r := start(t)
	c := r.tunnel(address)
	fmt.Fprint(c, head)
	read(t, c, len(answer))
	fmt.Fprint(c, "hello")
	if e := r.entries(1)[0]; e.status != 200 || string(e.request) != head+"hello" {
		t.Errorf("%+v", e)
	}
}

func TestOneBrokenHandshakeDoesNotMakeATargetOld(t *testing.T) {
	t.Run("a reset, as from a busy server", func(t *testing.T) { brokenOnce(t, func(c *net.TCPConn) { _ = c.SetLinger(0) }) })
	t.Run("the alert internal_error", func(t *testing.T) {
		brokenOnce(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 5000))
			fmt.Fprint(c, "\x15\x03\x03\x00\x02\x02\x50")
		})
	})
}

func brokenOnce(t *testing.T, breaks func(*net.TCPConn)) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	defer target.Close()
	var tries atomic.Int32
	address := raw(t, func(c *net.TCPConn) {
		if tries.Add(1) == 1 {
			breaks(c)
			return
		}
		to, err := net.Dial("tcp", target.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer to.Close()
		go func() { _, _ = io.Copy(to, c) }()
		_, _ = io.Copy(c, to)
	})
	var used *proxy
	r := startWith(t, func(p *proxy) { used = p })
	if response, err := client(r, nil).Get("https://" + address + "/"); err == nil {
		response.Body.Close()
	}
	if _, old := used.old.Load(address); old {
		t.Error("the target counts as one that only OpenSSL can talk to")
	}
}

func TestLargeAndEndlessBodiesAreCut(t *testing.T) {
	address := raw(t, func(c *net.TCPConn) {
		read(t, c, len("GET / HTTP/1.1\r\n\r\n"))
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\n\r\n")
		for block := make([]byte, 1<<20); ; {
			if _, err := c.Write(block); err != nil {
				return
			}
		}
	})
	r := start(t)
	c := r.tunnel(address)
	fmt.Fprint(c, "GET / HTTP/1.1\r\n\r\n")
	if n, err := io.CopyN(io.Discard, c, 50<<20); err != nil {
		t.Fatal(n, err)
	}
	_ = c.SetLinger(0)
	c.Close()
	e := r.entries(1)[0]
	if len(e.answer) > bodyLimit+100 || !strings.Contains(e.note, noteClientLeft) || !strings.Contains(e.note, "only the beginning") {
		t.Errorf("%d %q", len(e.answer), e.note)
	}
}

func TestStopRecordsWhatIsOpen(t *testing.T) {
	r := start(t)
	c := r.tunnel(raw(t, func(c *net.TCPConn) { _, _ = io.ReadAll(c) }))
	fmt.Fprint(c, "GET /open HTTP/1.1\r\n\r\n")
	time.Sleep(100 * time.Millisecond)
	path := ""
	if err := r.out.db.QueryRow("SELECT file FROM pragma_database_list").Scan(&path); err != nil {
		t.Fatal(err)
	}
	r.out.close(5 * time.Second)
	r.closed = true
	again, err := openRecorder(path)
	if err != nil {
		t.Fatal(err)
	}
	r.out, r.closed = again, false
	if e := r.entries(1)[0]; e.path != "/open" || e.note != noteStopped {
		t.Errorf("%+v", e)
	}
}

func TestCertificatesAreTrustedWithTheAuthority(t *testing.T) {
	folder := t.TempDir()
	folder = filepath.Join(folder, "made", "too")
	first, err := openAuthority(folder)
	if err != nil {
		t.Fatal(err)
	}
	second, err := openAuthority(folder)
	if err != nil || !first.cert.Equal(second.cert) {
		t.Fatal("the authority is not kept", err)
	}
	for _, name := range []string{"example.test", "10.0.0.1", "::1", "with_underscore.test"} {
		made, err := second.config(name, "")
		if err != nil {
			t.Fatal(name, err)
		}
		cert, err := x509.ParseCertificate(made.Certificates[0].Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(second.cert)
		if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil {
			t.Error(err)
		}
	}
}

// Whatever the proxy cannot open, the client reaches as if there were no proxy.
func TestTLSThatCannotBeOpenedPassesUnread(t *testing.T) {
	r := start(t)
	hello := "\x16\x03\x01\x00\x05nonsense"
	address := raw(t, func(c *net.TCPConn) {
		b := make([]byte, 1000)
		n, _ := c.Read(b)
		if string(b[:n]) == hello {
			fmt.Fprint(c, "the target's own answer")
		}
	})
	c := r.tunnel(address)
	fmt.Fprint(c, hello)
	if got, _ := io.ReadAll(c); string(got) != "the target's own answer" {
		t.Errorf("%q", got)
	}
	c.Close()
	r.entries(1)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c = r.tunnel(l.Addr().String())
	l.Close() // so the second connection, the unread one, fails
	fmt.Fprint(c, hello)
	_, _ = io.ReadAll(c)
	for i, want := range []string{"was passed on unread", "could not be passed on: dial tcp"} {
		if e := r.entries(2)[i]; e.method != "CONNECT" || !strings.Contains(e.note, want) {
			t.Errorf("%+v", e)
		}
	}
	var unmarked int
	if err := r.out.db.QueryRow("SELECT count(*) FROM exchanges WHERE NOT is_tls").Scan(&unmarked); err != nil || unmarked > 0 {
		t.Errorf("%d entries say that there was no TLS, %v", unmarked, err)
	}
}

// oldServer has nothing but what Go does not speak.
func oldServer(t *testing.T, options ...string) (address string) {
	t.Helper()
	if err := exec.Command("openssl", "s_client", "-help").Run(); err != nil {
		t.Skip("no OpenSSL here")
	}
	folder := t.TempDir()
	key, cert := filepath.Join(folder, "k"), filepath.Join(folder, "c")
	if out, err := exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert, "-subj", "/CN=old").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	address = unused(t)
	server := exec.Command("openssl", append([]string{"s_server", "-accept", address, "-key", key, "-cert", cert, "-tls1_2", "-cipher", "DHE-RSA-AES128-SHA:@SECLEVEL=0"}, options...)...)
	if _, err := server.StdinPipe(); err != nil { // without one, it ends at once
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	for range 50 {
		if c, err := net.Dial("tcp", address); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return address
}

func unused(t *testing.T) (address string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// relayed says on the channel when the connection to the server ended on the side of the proxy.
func relayed(t *testing.T, server string) (address string, ended chan struct{}) {
	ended = make(chan struct{}, 9)
	return raw(t, func(c *net.TCPConn) {
		to, err := net.Dial("tcp", server)
		if err != nil {
			t.Error(err)
			return
		}
		defer to.Close()
		go func() { _, _ = io.Copy(c, to) }()
		_, _ = io.Copy(to, c)
		ended <- struct{}{}
	}), ended
}

func TestAnAnswerThatOpenSSLCouldNotFinishIsNotWhole(t *testing.T) {
	server := oldServer(t)
	for how, want := range map[string]error{"closed": io.EOF, "reset": io.ErrUnexpectedEOF, "killed": io.ErrUnexpectedEOF} {
		end := make(chan struct{})
		address := raw(t, func(c *net.TCPConn) {
			to, err := net.Dial("tcp", server)
			if err != nil {
				t.Error(err)
				return
			}
			defer to.Close()
			go func() { _, _ = io.Copy(to, c) }()
			go func() { _, _ = io.Copy(c, to) }()
			<-end
			if how == "reset" {
				_ = c.SetLinger(0)
			}
		})
		conn, _, err := newProxy(nil, nil, 0).openSSL(address, &tls.ClientHelloInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if how == "killed" {
			_ = conn.(*child).process.Process.Signal(syscall.SIGTERM)
		} else {
			close(end)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Read(make([]byte, 100)); !errors.Is(err, want) {
			t.Errorf("%s: %v", how, err)
		}
		if how == "killed" {
			close(end)
		}
		conn.Close()
	}
}

func TestOpenSSLEndsWithTheProxy(t *testing.T) {
	server, ended := relayed(t, oldServer(t))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	folder, own, done := t.TempDir(), unused(t), make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Listen: own, History: filepath.Join(folder, "h.db"), Authority: filepath.Join(folder, "ca")})
	}()
	r := &rig{t: t, address: own}
	r.waitForStart()
	c := tls.Client(r.tunnel(server), &tls.Config{InsecureSkipVerify: true})
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	<-ended // the first try, without OpenSSL
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("OpenSSL goes on without the proxy")
	}
}

func TestAStopEndsAHandshakeOfOpenSSL(t *testing.T) {
	if err := exec.Command("openssl", "s_client", "-help").Run(); err != nil {
		t.Skip("no OpenSSL here")
	}
	silent := raw(t, func(c *net.TCPConn) {
		if n, _ := c.Read(make([]byte, 1000)); n == 0 {
			return // the connection before that of OpenSSL
		}
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) // would end this test, too
		_, _ = io.Copy(io.Discard, c)
	})
	begun := time.Now()
	found, entries := sentTo(t, silent, true, "GET / HTTP/1.1\r\n\r\n", connectTime, func(p *proxy) { p.old.Store(silent, true) })
	if found.Error != "TLS with the target failed: OpenSSL: stopped within the handshake" || found.Stopped != syscall.SIGTERM || len(entries) != 1 || time.Since(begun) > connectTime/2 {
		t.Errorf("%+v after %v", found, time.Since(begun))
	}
}

func TestOldServersAreReachedWithOpenSSL(t *testing.T) {
	address := oldServer(t, "-www")
	r := start(t)
	for range 2 {
		response, err := client(r, func(t *http.Transport) { t.DisableKeepAlives = true }).Get("https://" + address + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 || !strings.Contains(string(body), "DHE-RSA-AES128-SHA") {
			t.Errorf("%d %.200q", response.StatusCode, body)
		}
	}
	var through atomic.Int32
	tunnel := raw(t, func(c *net.TCPConn) {
		through.Add(1)
		reader := bufio.NewReader(c)
		asked, err := http.ReadRequest(reader)
		if err != nil || asked.Method != "CONNECT" {
			t.Errorf("the upstream proxy was asked %+v %v", asked, err)
			return
		}
		behind, err := net.Dial("tcp", asked.Host)
		if err != nil {
			t.Error(err)
			return
		}
		defer behind.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(behind, reader) }()
		_, _ = io.Copy(c, behind)
	})
	found, _ := sentTo(t, address, true, "GET / HTTP/1.1\r\nHost: a\r\n\r\n", 5*time.Second, func(p *proxy) { p.upstream = tunnel })
	if !strings.Contains(string(found.Response), "DHE-RSA") || through.Load() < 2 {
		t.Errorf("with an upstream proxy, which was used %d times: %.200s %s", through.Load(), found.Response, found.Error)
	}
	for _, e := range r.entries(2) {
		if e.status != 200 || e.note != "" || !bytes.Contains(e.answer, []byte("DHE-RSA")) {
			t.Errorf("%+v", e)
		}
	}
}

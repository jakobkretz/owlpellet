package proxy

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	framing2 "golang.org/x/net/http2"
)

// sentTo sends a request and returns the outcome together with what the history holds.
func sentTo(t *testing.T, address string, isTLS bool, request string, limit time.Duration, change func(*proxy)) (Outcome, []entry) {
	t.Helper()
	r := &rig{t: t, out: newCollector()}
	db, err := openHistory(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := newProxy(nil, r.out, 1)
	if change != nil {
		change(p)
	}
	host, port, err := splitAddress(address, 0)
	if err != nil {
		t.Fatal(err)
	}
	exchanges, left, elapsed, release := p.send(host, port, isTLS, []byte(request), limit)
	defer release()
	found, err := keep(db, exchanges, left, origin{})
	if err != nil {
		t.Fatal(err)
	}
	found.ElapsedMS = elapsed.Milliseconds()
	found.Stopped = release()
	r.out.db = db
	var n int
	if err := db.QueryRow("SELECT count(*) FROM exchanges WHERE source = 'replay'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return found, r.entries(n)
}

func TestSendsExactlyTheseBytes(t *testing.T) {
	for name, request := range map[string]string{
		"odd head":            "GeT /a/../%2e/\"x\" HTTP/1.1\nhost:  shop.test\r\nX-A:1\r\nx-a : 2\r\n\r\n",
		"wrong length":        "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 2\r\n\r\nabcdef",
		"binary":              "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 4\r\n\r\n\x00\xff\r\n",
		"two length headers":  "POST / HTTP/1.1\r\nContent-Length: 0\r\nContent-Length: 5\r\n\r\nhello",
		"chunks and a length": "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\nContent-Length: 5\r\n\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan string, 1)
			target := raw(t, func(c *net.TCPConn) {
				got <- read(t, c, len(request))
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			})
			found, entries := sentTo(t, target, false, request, 5*time.Second, nil)
			if sent := <-got; sent != request {
				t.Errorf("sent %q, not %q", sent, request)
			}
			if !strings.HasSuffix(string(found.Response), "ok") || found.ID != 1 || found.Error != "" {
				t.Errorf("outcome %+v", found)
			}
			if len(entries) == 0 || entries[0].status != 200 {
				t.Errorf("history %+v", entries)
			}
		})
	}
}

func TestSendOverTLSAndHTTP2(t *testing.T) {
	big := strings.Repeat("x", 300_000) // more than the target allows at first
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Seen", r.Proto+" "+r.Host+" "+strconv.Itoa(len(body)))
		w.Header().Set("Trailer", "Grpc-Status")
		_, _ = w.Write(bytes.Repeat([]byte("y"), 200_000))
		w.Header().Set("Grpc-Status", "0")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	address := server.Listener.Addr().String()
	for version, wanted := range map[string]string{"HTTP/2.0": "http2", "HTTP/1.1": "http1"} {
		head := "POST /a?b=1 " + version + "\r\nhost: shop.test\r\ncontent-length: 300000\r\nx-long: " + strings.Repeat("h", 60_000) + "\r\n\r\n"
		found, entries := sentTo(t, address, true, head+big, 10*time.Second, nil)
		if !strings.Contains(strings.ToLower(string(found.Response)), "x-seen: "+strings.ToLower(version)+" shop.test 300000") {
			t.Errorf("%s: %+.300s %s", version, found.Response, found.Error)
		}
		if len(entries) != 1 || entries[0].protocol != wanted || entries[0].status != 200 || entries[0].path != "/a" || entries[0].query != "b=1" {
			t.Errorf("%s: history %+.300v", version, entries)
		}
		if !strings.Contains(strings.ToLower(string(found.Response)), "grpc-status: 0") {
			t.Errorf("%s: the trailer is missing", version)
		}
		if !bytes.HasSuffix(entries[0].request, []byte(big)) {
			t.Errorf("%s: the request body was not recorded", version)
		}
	}
}

func TestSendHTTP2WithoutTLSAndToAnHTTP1Target(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	request := "GET / HTTP/2.0\r\nhost: a\r\n\r\n"
	if found, _ := sentTo(t, server.Listener.Addr().String(), false, request, 5*time.Second, nil); !strings.HasSuffix(string(found.Response), "HTTP/2.0") {
		t.Errorf("without TLS: %+v", found)
	}
	old := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }))
	defer old.Close()
	found, entries := sentTo(t, old.Listener.Addr().String(), true, request, 5*time.Second, nil)
	if !strings.HasSuffix(string(found.Response), "HTTP/1.1") || string(entries[0].request) != "GET / HTTP/1.1\r\nhost: a\r\n\r\n" {
		t.Errorf("target without HTTP/2: %+v %q", found, entries[0].request)
	}
	found, entries = sentTo(t, old.Listener.Addr().String(), true, "GET / HTTP/2\nhost: a\n\n", 5*time.Second, nil)
	if !strings.HasSuffix(string(found.Response), "HTTP/1.1") || string(entries[0].request) != "GET / HTTP/1.1\r\nhost: a\n\n" {
		t.Errorf("target without HTTP/2, short line: %+v %q", found, entries[0].request)
	}
}

func TestSendShowsAnswersNobodyAskedFor(t *testing.T) {
	target := raw(t, func(c *net.TCPConn) {
		_, _ = bufio.NewReader(c).ReadString('\n')
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na")
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 1\r\n\r\nb")
		_, _ = io.Copy(io.Discard, c)
	})
	found, entries := sentTo(t, target, false, "GET /%0d%0aX: HTTP/1.1\r\nHost: a\r\n\r\n", 5*time.Second, nil)
	if len(entries) != 2 || entries[1].status != 404 || !strings.Contains(found.Note, "history entries 2") {
		t.Errorf("%+v %+v", found, entries)
	}
	if found.ElapsedMS > 150 {
		t.Errorf("the time after the answer was counted: %d ms", found.ElapsedMS)
	}
}

func TestSendReportsWhyNoAnswerCame(t *testing.T) {
	silent := raw(t, func(c *net.TCPConn) { _, _ = io.Copy(io.Discard, c) })
	request := "GET / HTTP/1.1\r\nHost: a\r\n\r\n"
	found, entries := sentTo(t, silent, false, request, 300*time.Millisecond, nil)
	if !strings.Contains(found.Error, "no complete answer within 300ms") || found.Response != nil || len(entries) != 1 || string(entries[0].request) != request {
		t.Errorf("silent: %+v", found)
	}
	gone := raw(t, func(c *net.TCPConn) { _, _ = bufio.NewReader(c).ReadString('\n'); c.Close() })
	if found, _ = sentTo(t, gone, false, request, 5*time.Second, nil); found.Error == "" || found.ElapsedMS > 2000 {
		t.Errorf("closed: %+v", found)
	}
	interim := raw(t, func(c *net.TCPConn) { _, _ = io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\n") })
	if found, entries = sentTo(t, interim, false, request, 5*time.Second, nil); found.Error == "" || found.Response != nil || entries[0].status != -1 {
		t.Errorf("only an interim answer: %+v", found)
	}
	half := raw(t, func(c *net.TCPConn) {
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\npart")
		_, _ = io.Copy(io.Discard, c)
	})
	if found, _ = sentTo(t, half, false, request, 300*time.Millisecond, nil); !strings.HasSuffix(string(found.Response), "part") || !strings.Contains(found.Note, "no complete answer") {
		t.Errorf("half an answer: %+v", found)
	}
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	free.Close()
	if found, entries = sentTo(t, free.Addr().String(), true, request, time.Second, nil); !strings.Contains(found.Error, "refused") || len(entries) != 1 || !entries[0].isTLS {
		t.Errorf("closed port: %+v", found)
	}
	if found, _ = sentTo(t, "127.0.0.1:1", false, request, time.Second, nil); !strings.Contains(found.Error, "itself") && !strings.Contains(found.Error, "refused") {
		t.Errorf("the proxy itself: %+v", found)
	}
}

func TestASendThatIsStoppedLeavesAnEntry(t *testing.T) {
	for _, version := range []string{"HTTP/1.1", "HTTP/2"} {
		request := "GET /slow " + version + "\r\nhost: a\r\n\r\n"
		target := raw(t, func(c *net.TCPConn) {
			if version == "HTTP/1.1" {
				read(t, c, len(request))
			} else {
				read(t, c, len(preface))
				for frames := framing2.NewFramer(nil, c); ; {
					if one, err := frames.ReadFrame(); err != nil || one.Header().Type == framing2.FrameHeaders {
						break
					}
				}
			}
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) // send waits, so this ends only that
			_, _ = io.Copy(io.Discard, c)
		})
		found, entries := sentTo(t, target, false, request, 5*time.Second, nil)
		if found.Error != "stopped before the answer was complete; the request may have reached the target" || found.Stopped != syscall.SIGTERM || found.ElapsedMS > 3000 {
			t.Errorf("%s: %+v", version, found)
		}
		if len(entries) != 1 || entries[0].path != "/slow" {
			t.Errorf("%s: %+v", version, entries)
		}
	}
}

func TestASendIsNotStoppedBeforeTheEntryIsStored(t *testing.T) {
	file := filepath.Join(t.TempDir(), "history.db")
	other, err := openHistory(file)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	target := raw(t, func(c *net.TCPConn) {
		_, _ = c.Read(make([]byte, 100))
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
		time.Sleep(200 * time.Millisecond)
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) // would end this test, too
		time.Sleep(200 * time.Millisecond)
		_ = lock.Rollback()
	})
	found, err := Send([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n"), SendOptions{History: file, Target: target, Limit: 5 * time.Second})
	if err != nil || found.ID != 1 || len(found.Response) == 0 || found.Stopped != syscall.SIGTERM {
		t.Errorf("%+v %v", found, err)
	}
	if found, err = Send([]byte("GET /"), SendOptions{History: file, Target: unused(t), Limit: time.Second}); err != nil || found.Stopped != nil {
		t.Errorf("%+v %v", found, err)
	}
}

// A test may leave out the end of a request on purpose. The entry has all that was sent.
func TestAShortRequestIsNotCalledIncomplete(t *testing.T) {
	target := raw(t, func(c *net.TCPConn) {
		_, _ = c.Read(make([]byte, 100))
		fmt.Fprint(c, "HTTP/1.1 400 Bad\r\nContent-Length: 0\r\n\r\n")
		_, _ = io.Copy(io.Discard, c)
	})
	found, entries := sentTo(t, target, false, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\nabc", 5*time.Second, nil)
	if len(entries) != 1 || len(found.Response) == 0 || found.Note != "" {
		t.Errorf("%+v, %d entries", found, len(entries))
	}
}

func TestWhatWasNotSentIsOneWholeEntry(t *testing.T) {
	nobody := unused(t)
	for _, request := range []string{
		"POST /a HTTP/2.0\r\nHost: a\r\n\r\nno length",
		"POST /a HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\nabc",
		"GET /a HTTP/1.1\r\nHost: a\r\n\r\nGET /b HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET /a HTTP/1.1\r\nHost",
	} {
		found, entries := sentTo(t, nobody, false, request, 5*time.Second, nil)
		if len(entries) != 1 || entries[0].path != "/a" || string(entries[0].request) != request || !strings.HasPrefix(found.Error, "dial tcp") || strings.Contains(found.Error, noteIncomplete) {
			t.Errorf("%q: %+v, %d entries", request, found, len(entries))
		}
	}
}

func TestATargetThatClosesAtOnceLeavesAnEntry(t *testing.T) {
	target := raw(t, func(c *net.TCPConn) { _ = c.SetLinger(0) })
	body := strings.Repeat("x", 100_000)
	for i := range 60 {
		request := []string{"GET /a HTTP/2\r\nHost: a\r\n\r\n", "GET /a HTTP/1.1\r\nHost: a\r\n\r\n", "\r\n\r\n", "POST /a HTTP/2\r\nHost: a\r\n\r\n" + body}[i%4]
		found, entries := sentTo(t, target, false, request, 5*time.Second, nil)
		if len(entries) != 1 || found.ID == 0 || found.Error == "" || i%4 != 2 && entries[0].path != "/a" {
			t.Fatalf("%.40q: %+v, %d entries", request, found, len(entries))
		}
		if i%4 == 3 && (!strings.HasSuffix(string(entries[0].request), "\r\n\r\n"+body) || strings.Contains(found.Error, noteIncomplete)) {
			t.Fatalf("%d bytes, %q", len(entries[0].request), found.Error)
		}
	}
}

// A target may take a body in small parts, or not at all. The entry has all of it.
func TestABodyThatIsNotTakenIsInTheEntry(t *testing.T) {
	body := strings.Repeat("x", 100_000)
	for name, ends := range map[string]func(*framing2.Framer) error{
		"answers early": func(f *framing2.Framer) error {
			return f.WriteHeaders(framing2.HeadersFrameParam{StreamID: 1, BlockFragment: fields(":status", "413"), EndStream: true, EndHeaders: true})
		},
		"resets the stream": func(f *framing2.Framer) error { return f.WriteRSTStream(1, framing2.ErrCodeRefusedStream) },
		"waits":             func(*framing2.Framer) error { return nil },
	} {
		target := raw(t, func(c *net.TCPConn) {
			read(t, c, len(preface))
			frames := framing2.NewFramer(c, c)
			_ = frames.WriteSettings()
			for got := 0; got < 65535; {
				one, err := frames.ReadFrame()
				if err != nil {
					return
				}
				if data, ok := one.(*framing2.DataFrame); ok {
					got += len(data.Data())
				}
			}
			_ = ends(frames)
			_, _ = io.Copy(io.Discard, c)
		})
		found, entries := sentTo(t, target, false, "POST /a HTTP/2\r\nHost: a\r\n\r\n"+body, 500*time.Millisecond, nil)
		if len(entries) != 1 || !strings.HasSuffix(string(entries[0].request), "\r\n\r\n"+body) || !strings.Contains(entries[0].note, "only the first 65535 of the 100000 bytes of the body were sent") || strings.Contains(entries[0].note, noteIncomplete) {
			t.Errorf("%s: %+v, %d entries, %q", name, found, len(entries), entries[0].note)
		}
	}
}

func TestTheAnswerToTheRequestComesFirst(t *testing.T) {
	target := raw(t, func(c *net.TCPConn) {
		_, _ = bufio.NewReader(c).ReadString('\n')
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 2\r\n\r\nno"+strings.Repeat("HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nforged", maxExchanges+1))
		_, _ = io.Copy(io.Discard, c)
	})
	// The body is not complete, so this exchange ends after the answers that nobody asked for.
	found, entries := sentTo(t, target, false, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\nabc", 5*time.Second, nil)
	if !strings.HasPrefix(string(found.Response), "HTTP/1.1 403") || len(entries) != maxExchanges || entries[0].status != 403 || !strings.Contains(found.Note, "; 2 more were not recorded") {
		t.Errorf("%+v, %d entries", found, len(entries))
	}
}

func TestSendTakesMoreThanFitsIntoTheRoom(t *testing.T) {
	const size, times = 9 << 20, 8
	target := raw(t, func(c *net.TCPConn) {
		_, _ = c.Read(make([]byte, 5000))
		for range times {
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", size)
			_, _ = c.Write(make([]byte, size))
		}
	})
	found, entries := sentTo(t, target, false, strings.Repeat("GET / HTTP/1.1\r\n\r\n", times), 10*time.Second, nil)
	if len(entries) != times || found.Error != "" {
		t.Errorf("%d entries, %q %q", len(entries), found.Error, found.Note)
	}
}

func TestAnUpstreamProxyIsTheOnlyWayOut(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "reached") }))
	defer server.Close()
	upstream := start(t)
	use := func(p *proxy) { p.upstream = upstream.address }
	found, _ := sentTo(t, server.Listener.Addr().String(), true, "GET / HTTP/1.1\r\nHost: a\r\n\r\n", 5*time.Second, use)
	if !strings.HasSuffix(string(found.Response), "reached") {
		t.Errorf("%+v", found)
	}
	upstream.entries(1)
	refusing := raw(t, func(c *net.TCPConn) {
		_, _ = bufio.NewReader(c).ReadString('\n')
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
	})
	found, _ = sentTo(t, server.Listener.Addr().String(), true, "GET / HTTP/1.1\r\n\r\n", 5*time.Second, func(p *proxy) { p.upstream = refusing })
	if !strings.Contains(found.Error, "refused to connect, with status 403") {
		t.Errorf("%+v", found)
	}
}

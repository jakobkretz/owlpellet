package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAFullDiskIsNamedAndLosesNothing(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 10_000))
	}))
	defer target.Close()
	r := start(t)
	ask := func() (int, string) {
		c := r.dial() // each on a connection of its own
		fmt.Fprintf(c, "GET %s/ HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n", target.URL)
		answer, _ := io.ReadAll(c)
		var status int
		_, _ = fmt.Sscanf(string(answer), "HTTP/1.1 %d", &status)
		return status, string(answer)
	}
	limit := func(pages int) {
		if _, err := r.out.db.Exec(fmt.Sprintf("PRAGMA max_page_count = %d", pages)); err != nil {
			t.Fatal(err)
		}
	}
	limit(1) // the file cannot grow any more
	answered := 0
	status, said := ask()
	for ; status == 200 && answered < 1000; status, said = ask() {
		answered++
		time.Sleep(time.Millisecond)
	}
	if status != 502 || !strings.Contains(said, "the history cannot be written: ") || !strings.Contains(said, "full") {
		t.Fatalf("after %d answers: %q", answered, said)
	}
	limit(1 << 30)
	r.entries(answered)
	if status, said = ask(); status != 200 {
		t.Errorf("with room again: %q", said)
	}
	r.entries(answered + 1)
}

func TestAStopWithoutRoomIsAnError(t *testing.T) {
	r := start(t)
	r.closed = true
	if _, err := r.out.db.Exec("PRAGMA query_only = 1"); err != nil {
		t.Fatal(err)
	}
	r.out.session("", "a", 1, false).finish(&exchange{method: "GET", path: "/"})
	if err := r.out.close(200 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "could not be recorded: ") {
		t.Errorf("%v", err)
	}
}

func TestWhatComesInOnePacketKeepsItsOrder(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"
	head := fields(":method", "GET", ":path", "/")
	sockets := func(s *session) observer { return newWebSocket(s, &exchange{status: 101}) }
	hello := string(message(0x81, false, []byte("hello")))
	for name, found := range map[string][]finished{
		"HTTP/1":     recorded(t, nil, "GET /1 HTTP/1.1\r\n\r\nGET /2 HTTP/1.1\r\n\r\n", ok+ok+ok+ok),
		"HTTP/2":     recorded(t, http2Reader, frame(frameHeaders, flagEndHeaders, 1, head)+frame(frameHeaders, flagEndHeaders, 3, head)),
		"WebSockets": recorded(t, sockets, hello+hello, hello+hello),
	} {
		seen := map[int64]bool{}
		for _, e := range found {
			seen[e.created.UnixMicro()] = true
		}
		if len(found) < 2 || len(seen) != len(found) {
			t.Errorf("%s: %d entries have %d times", name, len(found), len(seen))
		}
		if name != "HTTP/2" && !found[0].created.Before(found[1].created) {
			t.Errorf("%s: the second is before the first", name)
		}
	}
}

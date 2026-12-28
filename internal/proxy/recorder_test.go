package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAHistoryIsPrivateAndHasLargePages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := openHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if found, err := os.Stat(path); err != nil || found.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", found.Mode(), err)
	}
	for name, wanted := range map[string]string{"page_size": "16384", "journal_mode": "wal", "journal_size_limit": "67108864"} {
		var found string
		if err := db.QueryRow("PRAGMA " + name).Scan(&found); err != nil || found != wanted {
			t.Errorf("%s: %s %v", name, found, err)
		}
	}
}

func TestLargeBodiesMakeTheTrafficWait(t *testing.T) {
	file := filepath.Join(t.TempDir(), "history.db")
	r, err := openRecorder(file)
	if err != nil {
		t.Fatal(err)
	}
	other, err := openHistory(file)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock, err := other.Begin() // nothing can be stored
	if err != nil {
		t.Fatal(err)
	}
	const all, fits = 14, 2 * (roomBytes / bodyLimit)
	s := r.session("", "h", 1, false)
	taken := make(chan bool, all)
	for range all {
		go func() {
			s.finish(&exchange{method: "POST", path: "/", request: kept{data: make([]byte, bodyLimit)}})
			taken <- true
		}()
	}
	for i := 0; i < 1000 && len(taken) < fits; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if len(taken) != fits {
		t.Errorf("%d did not wait instead of %d", len(taken), fits)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range all {
		select {
		case <-taken:
		case <-time.After(10 * time.Second):
			t.Fatal("the room is not given back")
		}
	}
	var n int
	if err := errors.Join(r.close(20*time.Second), other.QueryRow("SELECT count(*) FROM exchanges").Scan(&n)); err != nil || n != all {
		t.Errorf("%d entries, %v", n, err)
	}
}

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

func TestAProxyThatEndsWithoutRoomSaysSo(t *testing.T) {
	defer func(before time.Duration) { endTime = before }(endTime)
	endTime = 300 * time.Millisecond
	folder, own, done := t.TempDir(), unused(t), make(chan error, 1)
	file := filepath.Join(folder, "h.db")
	other, err := openHistory(file)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() { done <- Run(ctx, Options{Listen: own, History: file, Authority: folder}) }()
	r := &rig{t: t, address: own}
	r.waitForStart()
	lock, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	c := r.dial()
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\n\r\n", unused(t))
	if got, _ := io.ReadAll(c); !strings.HasPrefix(string(got), "HTTP/1.1 502") {
		t.Errorf("%q", got)
	}
	stop()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "could not be recorded") {
		t.Errorf("%v", err)
	}
}

func TestARefusedEntryDoesNotStopTheOthers(t *testing.T) {
	r := start(t)
	if _, err := r.out.db.Exec("CREATE TRIGGER refuses BEFORE INSERT ON exchanges WHEN NEW.path = '/bad' BEGIN SELECT RAISE(ABORT, 'no'); END"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/bad", "/good"} {
		r.out.session("", "a", 1, false).finish(&exchange{method: "GET", path: path, requestDone: true})
	}
	if e := r.entries(1)[0]; e.path != "/good" || r.out.trouble.Load() != nil {
		t.Errorf("%+v %v", e, r.out.trouble.Load())
	}
}

func TestAProgramCanOutliveItsTerminal(t *testing.T) {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP) // nohup may run this test itself
	signal.Reset(syscall.SIGHUP)
	for ignored := range 2 {
		if ignored == 1 {
			signal.Ignore(syscall.SIGHUP) // as nohup does
			defer signal.Reset(syscall.SIGHUP)
			defer signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP) // Reset alone leaves it ignored
		}
		ctx, release := UntilStopped()
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGHUP)
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
		if goesOn := ctx.Err() == nil; goesOn != (ignored == 1) {
			t.Errorf("ignored: %d, goes on: %v", ignored, goesOn)
		}
		release()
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

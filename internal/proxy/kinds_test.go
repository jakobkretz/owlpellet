package proxy

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// about is the kind of an entry, and whether its request and its answer are complete.
func about(e finished) string {
	r := e.record()
	said := func(complete *bool) string {
		if complete == nil {
			return "?"
		}
		return map[bool]string{true: "yes", false: "no"}[*complete]
	}
	return strings.TrimSpace(r.kind + " " + said(r.request) + " " + said(r.answer))
}

func TestAnEntrySaysWhatItIsAndWhetherItIsComplete(t *testing.T) {
	const get, ok = "GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n"
	const early, open = "HTTP/1.1 103 Early Hints\r\n\r\n", "HTTP/1.1 200 OK\r\n\r\n"
	const asks = "POST / HTTP/1.1\r\nExpect: 100-continue\r\nContent-Length: 4\r\n\r\n"
	const refusal = "HTTP/1.1 401 No\r\nContent-Length: 0\r\n\r\n"
	change := func(protocol string) []string {
		return []string{"GET / HTTP/1.1\r\nUpgrade: " + protocol + "\r\n\r\n", "HTTP/1.1 101 X\r\nUpgrade: " + protocol + "\r\n\r\n"}
	}
	packed := string(packedWith(packers()["gzip"], bytes.Repeat([]byte("ab"), 9999)))
	encoded := func(encoding, body string) string {
		return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n%s", encoding, len(body), body)
	}
	// The two ways to end a packed message: with an empty block that is left out, or as in RFC 7692, 7.2.3.4.
	first, last := []byte("\xf2\x48\xcd\xc9\xc9\x07\x00"), []byte("\xf3\x48\xcd\xc9\xc9\x07\x00\x00")
	for name, test := range map[string]struct {
		turns, want []string
	}{
		"whole":                        {[]string{get, ok + "ok"}, []string{"yes yes"}},
		"until the target closes":      {[]string{get, open + "ok"}, []string{"yes yes"}},
		"no HTTP":                      {[]string{get, "220 mail"}, []string{"yes yes"}},
		"no answer":                    {[]string{get, ""}, []string{"yes ?"}},
		"half an answer":               {[]string{get, ok + "o"}, []string{"yes no"}},
		"half a head":                  {[]string{get, ok[:9]}, []string{"yes no"}},
		"not packed as it says":        {[]string{get, encoded("gzip", "abc")}, []string{"yes yes"}},
		"a head without an end":        {[]string{get, "HTTP/1.1 200 OK\r\nA: " + strings.Repeat("a", headLimit)}, []string{"yes ?"}},
		"half a chunk":                 {[]string{get, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nab"}, []string{"yes no"}},
		"cut":                          {[]string{get, open + strings.Repeat("a", bodyLimit+1)}, []string{"yes no"}},
		"unpacked":                     {[]string{get, encoded("gzip", packed)}, []string{"yes yes"}},
		"half of it can be unpacked":   {[]string{get, encoded("gzip", packed[:len(packed)-12])}, []string{"yes no"}},
		"stays packed":                 {[]string{get, encoded("x-other", packed)}, []string{"yes yes"}},
		"stays packed, and is cut":     {[]string{get, encoded("x-other", strings.Repeat("a", bodyLimit+1))}, []string{"yes no"}},
		"half of what stays packed":    {[]string{get, encoded("x-other", packed)[:120]}, []string{"yes no"}},
		"half of it, and a second":     {[]string{get, encoded("x-other, gzip", packed[:len(packed)-12])}, []string{"yes no"}},
		"clients see other ends":       {[]string{get, "HTTP/1.1 200 OK\r\nContent-Length : 2\r\n\r\nok"}, []string{"yes yes"}},
		"the client goes on":           {[]string{get, "HTTP/1.1 200 OK\r\nContent-Length: 9\r\nContent-Length: 2\r\n\r\nok", get, ok + "ok"}, []string{"yes ?", "yes yes"}},
		"it goes on, and is cut":       {[]string{get, "HTTP/1.1 200 OK\r\nContent-Length: 99999999\r\nContent-Length: 2\r\n\r\n" + strings.Repeat("a", bodyLimit+1), get, ok + "ok"}, []string{"yes no", "yes yes"}},
		"half a request":               {[]string{"POST / HTTP/1.1\r\nContent-Length: 9\r\n\r\nab"}, []string{"no ?"}},
		"answered before its end":      {[]string{"POST / HTTP/1.1\r\nContent-Length: 9\r\n\r\nab", ok + "ok"}, []string{"no yes"}},
		"half a line":                  {[]string{"GE"}, []string{"request no ?"}},
		"no method":                    {[]string{" / HTTP/1.1\r\n\r\n", ok + "ok"}, []string{"request yes yes"}},
		"a request without an end":     {[]string{"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\nab", ok + "ok"}, []string{"? yes"}},
		"a request that is cut":        {[]string{fmt.Sprintf("POST / HTTP/1.1\r\nContent-Length: %d\r\n\r\n", bodyLimit+1) + strings.Repeat("a", bodyLimit+1), ok + "ok"}, []string{"no yes"}},
		"interim":                      {[]string{get, early + early + ok + "ok"}, []string{"yes yes", "interim ? yes"}},
		"interim and half an answer":   {[]string{get, early + ok + "o"}, []string{"yes no", "interim ? yes"}},
		"only interim":                 {[]string{get, early}, []string{"yes no"}},
		"only interim, and it goes on": {[]string{get, early, get, ok + "ok"}, []string{"yes ?", "yes yes"}},
		"unasked":                      {[]string{get, ok + "ok" + ok + "ok"}, []string{"yes yes", "unasked ? yes"}},
		"unasked and half":             {[]string{get, ok + "ok" + ok + "o"}, []string{"yes yes", "unasked ? no"}},
		"what is left of an answer":    {[]string{get, ok + "ok left", get, ok + "ok"}, []string{"yes yes", "unasked ? ?", "yes yes"}},
		"answered before it was asked": {[]string{get, ok + "ok" + ok, get, "ok"}, []string{"yes yes", "yes yes"}},
		"refused":                      {[]string{asks, refusal}, []string{"no yes"}},
		"a late body":                  {[]string{asks, refusal, "body"}, []string{"no yes", "late_body yes ?"}},
		"half a late body":             {[]string{asks, refusal, "bo"}, []string{"no yes", "late_body no ?"}},
		"another protocol":             {append(change("x"), "said", "heard"), []string{"yes yes", "other_protocol ? yes"}},
		"only the target speaks it":    {append(change("x"), "", "heard"), []string{"yes yes", "other_protocol ? yes"}},
		"WebSocket": {append(change("websocket"), string(message(0x81, true, nil)), string(message(0x81, false, []byte("hi"))), string(message(0x01, true, []byte("h"))), string(message(0x01, false, []byte("h")))),
			[]string{"yes yes", "yes ?", "? yes", "no ?", "? no"}},
		"WebSocket that stays packed": {append(change("websocket"), string(message(0xc1, true, []byte("\xff\xff\xff"))), string(message(0xc1, false, []byte("\xff\xff\xff")))),
			[]string{"yes yes", "yes ?, packed", "? yes, packed"}},
		"WebSocket that is packed":   {append(change("websocket"), string(message(0xc1, true, first)), string(message(0xc1, false, last))), []string{"yes yes", "yes ?", "? yes"}},
		"more after its end":         {append(change("websocket"), "", string(message(0xc1, false, slices.Concat(last, last)))), []string{"yes yes", "? yes, packed"}},
		"too much that stays packed": {append(change("websocket"), "", string(message(0xc1, false, bytes.Repeat([]byte{0xff}, packedLimit+1)))), []string{"yes yes", "? no, packed"}},
		"half of one that stays packed": {append(change("websocket"), string(message(0x41, true, []byte("\xff\xff\xff"))), string(message(0xc1, false, []byte("\xff\xff\xff"))[:4])),
			[]string{"yes yes", "no ?, packed", "? no, packed"}},
		"a ping within half a message": {append(change("websocket"), "", string(message(0x01, false, []byte("h")))+string(message(0x89, false, nil))), []string{"yes yes", "? no"}},
	} {
		var got []string
		for _, e := range recorded(t, nil, test.turns...) {
			said := about(e)
			if e.protocol == "websocket" && slices.Contains(e.notes, "the message could not be unpacked") {
				said += ", packed"
			}
			got = append(got, said)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: %q instead of %q", name, got, test.want)
		}
	}
}

func TestAnEntryOfHTTP2SaysWhetherItIsComplete(t *testing.T) {
	const whole, more = flagEndHeaders | flagEndStream, flagEndHeaders
	asked := frame(frameHeaders, whole, 1, fields(":method", "GET", ":path", "/"))
	asking := frame(frameHeaders, more, 1, fields(":method", "POST", ":path", "/"))
	answer := frame(frameHeaders, whole, 1, fields(":status", "200"))
	begins := frame(frameHeaders, more, 1, fields(":status", "200"))
	reset := func(code byte) string { return frame(frameReset, 0, 1, []byte{0, 0, 0, code}) }
	early := frame(frameHeaders, more, 1, fields(":status", "103"))
	long := make([]string, 0, 8<<10)
	for range cap(long) / 2 {
		long = append(long, "a", strings.Repeat("b", headLimit/(4<<10)))
	}
	// Fields that need several frames.
	split := func(kind, flags byte, before []byte, names ...string) (all string) {
		block := append(before, fields(names...)...)
		for i := 0; i < len(block); i += 16000 {
			if i > 0 {
				kind, flags = frameContinuation, 0
			}
			if i+16000 >= len(block) {
				flags |= flagEndHeaders
			}
			all += frame(kind, flags, 1, block[i:min(i+16000, len(block))])
		}
		return all
	}
	large := split(frameHeaders, flagEndStream, nil, append([]string{":method", "GET", ":path", "/", ":status", "200"}, long...)...)
	pushed := split(framePush, 0, []byte{0, 0, 0, 2}, append([]string{":method", "GET", ":path", "/2"}, long...)...)
	most := long[:len(long)/3*2]
	twice := func(first ...string) string {
		return split(frameHeaders, 0, nil, append(first, most...)...) + split(frameHeaders, flagEndStream, nil, most...)
	}
	for name, test := range map[string]struct {
		turns, want []string
	}{
		"whole":                      {[]string{asked, answer}, []string{"yes yes"}},
		"no answer":                  {[]string{asked, ""}, []string{"yes ?"}},
		"half an answer":             {[]string{asked, begins}, []string{"yes no"}},
		"the target breaks off":      {[]string{asked, begins + reset(2)}, []string{"yes no"}},
		"the client breaks off":      {[]string{asked, begins, reset(8)}, []string{"yes no"}},
		"answered before its end":    {[]string{asking, answer + reset(0)}, []string{"no yes"}},
		"interim":                    {[]string{asked, early + answer}, []string{"yes yes", "interim ? yes"}},
		"only interim":               {[]string{asked, early}, []string{"yes no"}},
		"only interim, by intention": {[]string{asked, frame(frameHeaders, whole, 1, fields(":status", "103"))}, []string{"yes yes"}},
		"made up by the target":      {[]string{asked, promise(2, ":method", "GET", ":path", "/2") + answer}, []string{"yes yes", "unasked yes ?"}},
		"a head that is too long":    {[]string{large, answer}, []string{"no yes"}},
		"an answer's is too long":    {[]string{asked, large}, []string{"yes no"}},
		"made up, and too long":      {[]string{asked, pushed + answer}, []string{"yes yes", "unasked no ?"}},
		"too long with its trailer":  {[]string{twice(":method", "POST", ":path", "/"), answer}, []string{"no yes"}},
		"an answer's, with it":       {[]string{asked, twice(":status", "200")}, []string{"yes no"}},
		"what comes cannot be read":  {[]string{asked, frame(frameHeaders, whole, 1, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})}, []string{"? ?", "yes ?"}},
		"a request that is not read": {[]string{asking + frame(frameHeaders, whole, 1, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})}, []string{"? ?", "no ?"}},
	} {
		var got []string
		for _, e := range recorded(t, http2Reader, test.turns...) {
			got = append(got, about(e))
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: %q instead of %q", name, got, test.want)
		}
	}
}

func TestARequestThatStopsIsOnlyIncompleteIfItWasNotMeantTo(t *testing.T) {
	for request, want := range map[string][2]string{
		"POST / HTTP/1.1\r\nContent-Length: 9\r\n\r\nab":                {"no yes", "yes yes"},
		"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\nab": {"? yes", "yes yes"},
		"GET / HTTP/1.1\r\n\r\n":                                        {"yes yes", "yes yes"},
	} {
		for i, notes := range [][]string{{noteBroken}, nil} {
			out := &recorder{finished: make(chan finished, 9), sessions: map[*session]struct{}{}}
			s := out.session("", "h", 1, false)
			s.see(true, []byte(request))
			s.clientStopped(notes...)
			s.see(false, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
			s.end(true, noteTargetLeft)
			if got := about(<-out.finished); got != want[i] {
				t.Errorf("%q %q: %q instead of %q", request, notes, got, want[i])
			}
		}
	}
}

// Several entries are made ready at once, so a small one is ready before a large one that came first.
func TestWhatBelongsToAnEntryNamesIt(t *testing.T) {
	r, err := openRecorder(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	const many = 100
	large := packedWith(packers()["gzip"], bytes.Repeat([]byte("0123456789"), 1<<18))
	var sessions sync.WaitGroup
	for n := range many {
		sessions.Go(func() {
			s := r.session("", fmt.Sprintf("h%d", n), 80, false)
			defer s.end(true, noteTargetLeft)
			ask := func(head, answer string) {
				s.see(true, []byte(head+"\r\n\r\n"))
				s.see(false, []byte("HTTP/1.1 103 Early Hints\r\n\r\n"+answer))
			}
			ask("GET /large HTTP/1.1", fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n%s", len(large), large))
			ask("POST /refused HTTP/1.1\r\nExpect: 100-continue\r\nContent-Length: 4", "HTTP/1.1 401 No\r\nContent-Length: 0\r\n\r\n")
			s.see(true, []byte("late"))
			ask("GET /ws HTTP/1.1\r\nUpgrade: websocket", "HTTP/1.1 101 X\r\nUpgrade: websocket\r\n\r\n")
			for range 3 {
				s.see(true, message(0x81, true, []byte("hi")))
				s.see(false, message(0x81, false, []byte("hi")))
			}
			other := r.session("", fmt.Sprintf("h%d", n), 80, false)
			defer other.end(true, noteTargetLeft)
			other.see(true, []byte("GET /other HTTP/1.1\r\nUpgrade: x\r\n\r\n"))
			other.see(false, []byte("HTTP/1.1 101 X\r\nUpgrade: x\r\n\r\nheard"))
		})
	}
	sessions.Wait()
	file := ""
	if err := r.db.QueryRow("SELECT file FROM pragma_database_list").Scan(&file); err != nil {
		t.Fatal(err)
	}
	if err := r.close(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	db, err := openHistory(file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(where string) (n int) {
		t.Helper()
		if err := db.QueryRow("SELECT count(*) FROM exchanges AS e JOIN origins AS o ON o.exchange_id = e.id LEFT JOIN exchanges AS p ON p.id = o.part_of WHERE " + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for where, want := range map[string]int{
		"1":                                15 * many,
		"o.part_of IS NULL":                4 * many,
		"o.kind = 'interim'":               3 * many,
		"o.kind = 'late_body'":             many,
		"o.kind = 'other_protocol'":        many,
		"e.protocol='websocket'":           6 * many,
		"o.part_of IS NOT NULL":            11 * many,
		"e.method = '' AND o.kind IS NULL": 0,
		"p.host = e.host AND p.path = e.path AND p.id < e.id AND p.created_at < e.created_at AND p.method IN ('GET', 'POST')": 11 * many,
	} {
		if got := count(where); got != want {
			t.Errorf("%s: %d entries instead of %d", where, got, want)
		}
	}
}

// When a batch fails, its entries are stored one by one, and get other ids.
func TestABadEntryDoesNotMixUpWhatBelongsTogether(t *testing.T) {
	file := filepath.Join(t.TempDir(), "history.db")
	r, err := openRecorder(file)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(path string, self, partOf *parent) record {
		return finished{host: "a", port: 80, exchange: &exchange{method: "GET", path: path, self: self, partOf: partOf}}.record()
	}
	bad := func(self *parent) record { return record{row: []any{"not a row"}, self: self} }
	one, none, two := &parent{}, &parent{}, &parent{}
	for _, e := range []record{bad(nil), entry("/one", one, nil), bad(none), entry("/of-none", nil, none), entry("/two", two, nil), entry("/of-one", nil, one), entry("/of-two", nil, two)} {
		r.rows <- e
	}
	time.Sleep(50 * time.Millisecond)
	r.rows <- entry("/of-one", nil, one) // in a later batch
	if err := r.close(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	db, err := openHistory(file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT e.path, ifnull(p.path, '') FROM exchanges AS e JOIN origins ON exchange_id = e.id LEFT JOIN exchanges AS p ON p.id = part_of ORDER BY e.id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var path, of string
		if err := rows.Scan(&path, &of); err != nil {
			t.Fatal(err)
		}
		got = append(got, path+" "+of)
	}
	if want := []string{"/one ", "/of-none ", "/two ", "/of-one /one", "/of-two /two", "/of-one /one"}; !slices.Equal(got, want) {
		t.Errorf("%q instead of %q", got, want)
	}
}

func TestWhatIsLeftOfADeletedEntryCostsNoOther(t *testing.T) {
	db, err := openHistory(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("INSERT INTO origins (exchange_id, agent, kind) VALUES (1, 'gone', 'interim')"); err != nil {
		t.Fatal(err)
	}
	e := finished{host: "a", port: 80, exchange: &exchange{method: "GET", path: "/"}, from: origin{agent: "recon"}}
	if ids, err := store(db, []record{e.record()}); err != nil || !slices.Equal(ids, []int64{1}) {
		t.Fatal(ids, err)
	}
	var agent string
	if err := db.QueryRow("SELECT agent FROM origins WHERE kind IS NULL").Scan(&agent); err != nil || agent != "recon" {
		t.Errorf("%q %v", agent, err)
	}
}

func TestAnOlderHistoryGetsTheNewColumns(t *testing.T) {
	const before = "CREATE TABLE origins (exchange_id INTEGER PRIMARY KEY, agent TEXT, repeats INTEGER); INSERT INTO origins VALUES (1, 'recon', NULL)"
	for range 5 {
		file := filepath.Join(t.TempDir(), "history.db")
		old, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = old.Exec(before); err != nil {
			t.Fatal(err)
		}
		old.Close()
		var openers sync.WaitGroup
		for range 8 {
			openers.Go(func() {
				db, err := openHistory(file)
				if err != nil {
					t.Error(err)
					return
				}
				defer db.Close()
				var agent string
				var kind sql.NullString
				if err := db.QueryRow("SELECT agent, kind FROM origins WHERE part_of IS NULL AND request_complete IS NULL AND response_complete IS NULL").Scan(&agent, &kind); err != nil || agent != "recon" || kind.Valid {
					t.Errorf("%q %v %v", agent, kind, err)
				}
			})
		}
		openers.Wait()
	}
}

func TestTheOutcomeSaysWhatIsComplete(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n"
	yes, no := new(true), new(false)
	for name, test := range map[string]struct {
		request, answer     string
		requested, answered *bool
	}{
		"whole":               {"GET / HTTP/1.1\r\n\r\n", ok + "ok", yes, yes},
		"odd":                 {"GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length : 2\r\n\r\nok", yes, yes},
		"half an answer":      {"GET / HTTP/1.1\r\n\r\n", ok + "o", yes, no},
		"no answer":           {"GET / HTTP/1.1\r\n\r\n", "", yes, nil},
		"interim":             {"GET / HTTP/1.1\r\n\r\n", "HTTP/1.1 103 X\r\n\r\n" + ok + "ok", yes, yes},
		"meant to be short":   {"POST / HTTP/1.1\r\nContent-Length: 9\r\n\r\nab", ok + "ok", yes, yes},
		"meant to be no HTTP": {"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n", ok + "ok", yes, yes},
	} {
		target := raw(t, func(c *net.TCPConn) {
			_, _ = c.Read(make([]byte, 100))
			_, _ = io.WriteString(c, test.answer)
		})
		found, _ := sentTo(t, target, false, test.request, 5*time.Second, nil)
		same := func(a, b *bool) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
		if !same(found.RequestComplete, test.requested) || !same(found.ResponseComplete, test.answered) {
			t.Errorf("%s: %+v", name, found)
		}
	}
}

// What comes after the answer is read for a moment, and has entries of its own.
func TestWhatFollowsASentRequestIsOnlyCompleteIfItEnded(t *testing.T) {
	change := func(protocol string) (string, string) {
		return "GET / HTTP/1.1\r\nConnection: upgrade\r\nUpgrade: " + protocol + "\r\n\r\n", "HTTP/1.1 101 X\r\nUpgrade: " + protocol + "\r\n\r\n"
	}
	upgrade, upgraded := change("websocket")
	other, changed := change("x")
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"
	for name, test := range map[string]struct {
		request, answer string
		stays           bool
		want            []string
	}{
		"a message":           {upgrade, upgraded + string(message(0x81, false, []byte("hi"))), true, []string{"yes yes", "? yes"}},
		"a part of a message": {upgrade, upgraded + string(message(0x01, false, []byte("hi"))), true, []string{"yes yes", "? no"}},
		"half a frame":        {upgrade, upgraded + string(message(0x81, false, []byte("hi"))[:3]), true, []string{"yes yes", "? no"}},
		"all of it":           {other, changed + "all", false, []string{"yes yes", "other_protocol ? yes"}},
		"more may come":       {other, changed + "all", true, []string{"yes yes", "other_protocol ? no"}},
		"a second answer":     {"GET / HTTP/1.1\r\nConnection: close\r\n\r\n", ok + "HTTP/1.1 200 OK\r\n\r\nall", false, []string{"yes yes", "unasked ? yes"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := raw(t, func(c *net.TCPConn) {
				_, _ = c.Read(make([]byte, 100))
				_, _ = io.WriteString(c, test.answer)
				if test.stays {
					_, _ = c.Read(make([]byte, 1))
				}
			})
			host, port, err := splitAddress(target, 0)
			if err != nil {
				t.Fatal(err)
			}
			exchanges, _, _, release := newProxy(nil, newCollector(), 1).send(host, port, false, []byte(test.request), 5*time.Second)
			release()
			var got []string
			for _, e := range exchanges {
				got = append(got, about(e))
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("%q instead of %q", got, test.want)
			}
		})
	}
}

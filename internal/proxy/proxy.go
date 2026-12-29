package proxy

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	connectTime = 30 * time.Second
	// headPause is how long a client may pause within a head before it is passed on as it is.
	headPause = time.Second
	// lingerTime is how long one side may stay silent after the other has closed.
	lingerTime = 60 * time.Second
)

var errTooLong = errors.New("the head of the request is too long")

type proxy struct {
	ca       *authority
	out      *recorder
	port     int    // its own
	upstream string // address of an HTTP proxy that is the only way out, or nothing
	linger   time.Duration
	sessions tls.ClientSessionCache
	buffers  sync.Pool
	old      sync.Map // addresses that only OpenSSL can talk to
	children sync.Map // the processes of OpenSSL that hold a connection
}

func newProxy(ca *authority, out *recorder, port int) *proxy {
	return &proxy{
		ca: ca, out: out, port: port, linger: lingerTime, sessions: tls.NewLRUClientSessionCache(1000),
		buffers: sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }},
	}
}

// halfCloser is a connection whose sending side can be closed alone.
type halfCloser interface {
	io.ReadWriteCloser
	CloseWrite() error
	SetReadDeadline(time.Time) error
}

// patient is a connection that may be silent for any time, until the other side has closed.
type patient struct {
	halfCloser
	linger  time.Duration
	limited atomic.Bool
}

func (c *patient) Read(b []byte) (int, error) {
	if c.limited.Load() {
		_ = c.SetReadDeadline(time.Now().Add(c.linger))
	}
	return c.halfCloser.Read(b)
}

func (c *patient) limit() {
	c.limited.Store(true)
	_ = c.SetReadDeadline(time.Now().Add(c.linger))
}

// peeked is a connection of which the first bytes were read already.
type peeked struct {
	*net.TCPConn
	r *bufio.Reader
}

func (p peeked) Read(b []byte) (int, error) { return p.r.Read(b) }

func (p *proxy) dial(host string, port int) (*net.TCPConn, error) {
	if problem := p.out.trouble.Load(); problem != nil {
		return nil, fmt.Errorf("the history cannot be written: %w", problem)
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))
	c, err := net.DialTimeout("tcp", cmp.Or(p.upstream, address), connectTime)
	if err != nil {
		return nil, err
	}
	if p.upstream != "" {
		if err := askUpstream(c, address); err != nil {
			c.Close()
			return nil, err
		}
		return c.(*net.TCPConn), nil
	}
	conn := c.(*net.TCPConn)
	to, from := conn.RemoteAddr().(*net.TCPAddr), conn.LocalAddr().(*net.TCPAddr)
	if to.Port == p.port && (to.IP.IsLoopback() || to.IP.Equal(from.IP)) {
		conn.Close()
		return nil, errors.New("the proxy does not connect to itself")
	}
	return conn, nil
}

// askUpstream has another proxy connect to the target.
func askUpstream(c net.Conn, address string) error {
	_ = c.SetDeadline(time.Now().Add(connectTime))
	defer c.SetDeadline(time.Time{}) //nolint:errcheck // the next read fails as well
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", address, address); err != nil {
		return err
	}
	var head []byte
	for one := make([]byte, 1); headEnd(head, len(head)-1) < 0; head = append(head, one[0]) {
		if len(head) > 64<<10 {
			return errors.New("the upstream proxy sent no answer that can be read")
		}
		if _, err := io.ReadFull(c, one); err != nil {
			return fmt.Errorf("the upstream proxy did not connect: %w", err)
		}
	}
	if status := statusOf(head); status < 200 || status > 299 {
		return fmt.Errorf("the upstream proxy refused to connect, with status %d", status)
	}
	return nil
}

// address is where a second connection to the same target goes.
func (p *proxy) address(target net.Conn, host string, port int) string {
	if p.upstream != "" {
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	return target.RemoteAddr().String()
}

func (p *proxy) serve(c *net.TCPConn) {
	client := peeked{c, bufio.NewReaderSize(c, 4<<10)}
	var to *plainTarget
	agent := ""
	defer func() {
		if to != nil {
			to.end(false, noteClientLeft)
			_ = c.SetWriteDeadline(time.Now().Add(p.linger))
			<-to.gone // the end of an answer may still be on its way to a slow client
		}
		hangUp(c)
	}()
	for {
		head, whole, err := readHead(client)
		if err != nil {
			if to != nil && errors.Is(err, io.EOF) {
				p.halfClosed(to)
			} else if errors.Is(err, errTooLong) && p.leave(to) {
				refuse(c, "431 Request Header Fields Too Large", err.Error())
			}
			return
		}
		if len(values(head, "proxy-authorization")) > 0 { // need not be said again on a connection
			agent = agentOf(head)
		}
		method, target := requestLine(head)
		if strings.EqualFold(method, "CONNECT") {
			if p.leave(to) {
				p.connect(client, agent, target, withoutProxyHeaders(head))
			}
			return
		}
		host, port, out, err := addressed(head)
		if err != nil {
			if p.leave(to) {
				refuse(c, "400 Bad Request", err.Error())
			}
			return
		}
		if to == nil || to.s.host != host || to.s.port != port || to.s.agent != agent {
			if !p.leave(to) {
				return
			}
			if to, err = p.plain(c, agent, host, port); err != nil {
				p.failed(agent, host, port, false, out, err)
				refuse(c, "502 Bad Gateway", err.Error())
				return
			}
		}
		if !p.passOn(client, to, out) || !p.passBody(client, to, out, whole) {
			return
		}
	}
}

// hangUp closes a connection so that the other side can still read what was sent to it:
// closing it with unread data would throw that away.
func hangUp(c *net.TCPConn) {
	_ = c.CloseWrite() // fails when it was done before
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.CopyN(io.Discard, c, 64<<20)
	c.Close()
}

// readHead reads up to the empty line after a head. When the client stops before it, as
// some tests do, whole is false and the target gets what there is.
func readHead(client peeked) (head []byte, whole bool, err error) {
	defer client.SetReadDeadline(time.Time{}) //nolint:errcheck // the next read fails as well
	for {
		line, err := client.r.ReadSlice('\n')
		if len(head) == 0 && len(bytes.Trim(line, "\r\n")) == 0 && err == nil {
			continue
		}
		head = append(head, line...)
		if len(head) > headLimit {
			return nil, false, errTooLong
		}
		if err == nil && (len(line) == 1 || len(line) == 2 && line[0] == '\r') && head[len(head)-len(line)-1] == '\n' {
			return head, true, nil
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if bytes.IndexByte(head, '\n') < 0 {
				return nil, false, err
			}
			return head, false, nil
		}
		if bytes.IndexByte(head, '\n') >= 0 {
			_ = client.SetReadDeadline(time.Now().Add(headPause))
		}
	}
}

// addressed turns "GET http://host/path" into "GET /path", as the client would have sent it
// without a proxy. Nothing else in the head changes, except that what is for the proxy goes.
func addressed(head []byte) (host string, port int, out []byte, err error) {
	const scheme = "http://"
	bad := errors.New("this is a proxy: a request needs an address like http://host/path")
	space := bytes.IndexByte(head, ' ')
	if space < 0 || len(head) < space+1+len(scheme) || !strings.EqualFold(string(head[space+1:space+1+len(scheme)]), scheme) {
		return "", 0, nil, bad
	}
	rest := head[space+1+len(scheme):]
	end := bytes.IndexAny(rest, "/?# \r\n")
	if end <= 0 {
		return "", 0, nil, bad
	}
	address := string(rest[:end])
	address = address[strings.LastIndexByte(address, '@')+1:]
	if host, port, err = splitAddress(address, 80); err != nil {
		return "", 0, nil, err
	}
	out = append(out, head[:space+1]...)
	if rest[end] != '/' {
		out = append(out, '/')
	}
	return host, port, append(out, withoutProxyHeaders(rest[end:])...), nil
}

// agentName is short and has no spaces: it is shown to other agents, and must not be a way
// to tell them something.
var agentName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// agentOf is the user name from the address of the proxy, as in http://name:x@127.0.0.1:48080.
// Any password will do: the name says who sends, it does not prove it.
func agentOf(head []byte) string {
	for _, value := range values(head, "proxy-authorization") {
		scheme, encoded, _ := strings.Cut(value, " ")
		plain, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if name, _, _ := strings.Cut(string(plain), ":"); err == nil && strings.EqualFold(scheme, "basic") && agentName.MatchString(name) {
			return name
		}
	}
	return ""
}

// withoutProxyHeaders leaves out the headers a client means for this proxy. The credentials
// among them must reach neither the target nor the history.
func withoutProxyHeaders(head []byte) []byte {
	out := make([]byte, 0, len(head))
	dropped := false
	for i, line := range bytes.SplitAfter(head, []byte("\n")) {
		if i == 0 || !goesOn(line) {
			name, _, found := strings.Cut(strings.ToLower(string(line)), ":")
			name = strings.TrimSpace(name) // as values reads it
			dropped = i > 0 && found && (name == "proxy-connection" || name == "proxy-authorization")
		}
		if !dropped {
			out = append(out, line...)
		}
	}
	return out
}

func splitAddress(address string, port int) (string, int, error) {
	host := address
	if i := strings.LastIndexByte(address, ':'); i > strings.LastIndexByte(address, ']') {
		n, err := strconv.ParseUint(address[i+1:], 10, 16)
		if err != nil || n == 0 {
			return "", 0, fmt.Errorf("%q is no address with a port", address)
		}
		host, port = address[:i], int(n)
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "" {
		return "", 0, fmt.Errorf("%q has no host", address)
	}
	return host, port, nil
}

func refuse(c net.Conn, status, problem string) {
	body := "owlpellet: " + problem + "\n"
	fmt.Fprintf(c, "HTTP/1.1 %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, len(body), body)
}

// failed records a request that did not reach its target.
func (p *proxy) failed(agent, host string, port int, isTLS bool, request []byte, problem error) {
	if p.out.trouble.Load() != nil {
		return // it would wait for the history, and the client with it
	}
	s := p.out.session(agent, host, port, isTLS)
	if len(request) > 0 {
		s.see(true, request)
	}
	s.end(false, problem.Error())
}

// --- plain HTTP, request by request ---

type plainTarget struct {
	conn  *patient
	s     *session
	ended atomic.Bool
	gone  chan struct{} // closed when nothing more goes to the client
}

func (p *proxy) plain(client *net.TCPConn, agent, host string, port int) (*plainTarget, error) {
	conn, err := p.dial(host, port)
	if err != nil {
		return nil, err
	}
	to := &plainTarget{conn: &patient{halfCloser: conn, linger: p.linger}, s: p.out.session(agent, host, port, false), gone: make(chan struct{})}
	go p.answers(to, client)
	return to, nil
}

// answers passes on what the target sends, until it ends.
func (p *proxy) answers(to *plainTarget, client *net.TCPConn) {
	defer close(to.gone)
	written, err := p.pass(to.s, false, client, to.conn)
	if to.end(err == nil, leaver(written)) {
		// The target ended it, not the change to another host.
		_ = client.CloseWrite()
		_ = client.SetReadDeadline(time.Now().Add(p.linger))
	}
}

func (t *plainTarget) send(b []byte) bool {
	if !t.s.see(true, b) && t.s.out.stopped.Load() {
		return false
	}
	_, err := t.conn.Write(b)
	return err == nil
}

// passOn sends bytes to the target. One that takes no more of them may have answered before it
// stopped, so the rest of its answer still goes to the client.
func (p *proxy) passOn(client peeked, to *plainTarget, b []byte) bool {
	if to.send(b) {
		return true
	}
	to.conn.limit()
	go discard(client)
	<-to.gone
	return false
}

// discard takes what nobody wants any more, until the connection closes: a client that
// cannot get rid of its request may not read the answer.
func discard(from io.Reader) { _, _ = io.Copy(io.Discard, from) }

// end reports whether this call was the one that ended it.
func (t *plainTarget) end(targetEnded bool, reason string) bool {
	first := t.ended.CompareAndSwap(false, true)
	t.s.end(targetEnded, reason)
	t.conn.Close()
	return first
}

// leave ends the connection to a target after its last answer, so that nothing else is
// written to the client at the same time. When the client has seen the end of that answer, it
// takes everything that still comes for the answer of the next target.
// It is false if the target was the first to end the connection: then the client gets no more
// answers and asks again over a new one, so what it has sent here must go nowhere.
func (p *proxy) leave(to *plainTarget) bool {
	if to == nil {
		return true
	}
	if !to.s.clientGoesOn() {
		to.settle(complete)
	}
	defer func() { <-to.gone }()
	return to.end(false, noteClientLeft)
}

// settle waits until the last request is that far, or the connection is no longer HTTP/1. A target
// that says nothing for long is treated like the second. It reports whether what the client sends
// next may be no request: after an interim answer, only the client can show whether it waits for
// the real one.
func (t *plainTarget) settle(enough progress) (open bool) {
	for {
		seen, switched := t.s.state()
		if switched || seen >= enough {
			return switched || seen == onlyInterim
		}
		select {
		case <-t.s.answered:
		case <-t.gone:
			return false
		case <-time.After(t.conn.linger):
			return true
		}
	}
}

// passBody passes what belongs to the request and reports whether another may follow.
func (p *proxy) passBody(client peeked, to *plainTarget, head []byte, whole bool) bool {
	body := requestFraming(head)
	if !whole || !body.clear {
		// The target may see another end of this request, so what follows is for it, too.
		return p.passRest(client, to)
	}
	for !body.done {
		if body.kind == untilClose { // its chunks cannot be read
			return p.passRest(client, to)
		}
		ready, err := buffered(client)
		if err != nil {
			if errors.Is(err, io.EOF) {
				p.halfClosed(to)
			}
			return false
		}
		if seen, _ := to.s.state(); seen == complete && !to.ended.Load() && asksForAddress(ready) {
			return true // the target refused the body before it was sent, so this is a new request
		}
		n := body.take(ready, func([]byte) {})
		if !p.passOn(client, to, ready[:n]) {
			return false
		}
		if _, err := client.r.Discard(n); err != nil {
			return false
		}
	}
	if len(values(head, "upgrade")) > 0 && to.settle(onlyInterim) { // the head says whether the protocol changes
		return p.passRest(client, to)
	}
	return true
}

func buffered(client peeked) ([]byte, error) {
	if _, err := client.r.Peek(1); err != nil {
		return nil, err
	}
	return client.r.Peek(client.r.Buffered())
}

// passRest passes everything on, until the client asks for an address again after the
// target has answered: that request may be for another target.
func (p *proxy) passRest(client peeked, to *plainTarget) bool {
	for {
		ready, err := buffered(client)
		if err != nil {
			if errors.Is(err, io.EOF) {
				p.halfClosed(to)
			}
			return false
		}
		if to.s.hasAnswered() && asksForAddress(ready) {
			return true
		}
		if !p.passOn(client, to, ready) {
			return false
		}
		if _, err := client.r.Discard(len(ready)); err != nil {
			return false
		}
	}
}

func asksForAddress(ready []byte) bool {
	line, _, _ := bytes.Cut(ready, []byte("\n"))
	method, target, _ := bytes.Cut(line, []byte(" "))
	return len(method) > 0 && len(bytes.Trim(method, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")) == 0 && bytes.HasPrefix(bytes.ToLower(target), []byte("http://"))
}

// halfClosed waits for the rest of the answers after the client has stopped sending.
func (p *proxy) halfClosed(to *plainTarget) {
	to.s.clientStopped(noteBroken)
	if seen, _ := to.s.state(); seen == complete || to.conn.CloseWrite() != nil {
		return
	}
	to.conn.limit()
	<-to.gone
}

// --- tunnels ---

func (p *proxy) connect(client peeked, agent, address string, head []byte) {
	host, port, err := splitAddress(address, 443)
	if err != nil {
		refuse(client, "400 Bad Request", err.Error())
		return
	}
	target, err := p.dial(host, port)
	if err != nil {
		p.failed(agent, host, port, false, head, err)
		refuse(client, "502 Bad Gateway", err.Error())
		return
	}
	defer target.Close()
	if _, err = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	early := peeked{target, bufio.NewReaderSize(target, 4<<10)}
	if tls, err := speaksTLS(client, early); err != nil {
		return
	} else if !tls {
		p.relay(p.out.session(agent, host, port, false), client, early)
		return
	}
	p.intercept(client, target, agent, host, port, head)
}

// speaksTLS looks at the first byte of the client. Where the target speaks first, as with
// SSH or SMTP, there is no TLS.
func speaksTLS(client, target peeked) (bool, error) {
	const wait = 100 * time.Millisecond
	defer func() { _, _ = client.SetReadDeadline(time.Time{}), target.SetReadDeadline(time.Time{}) }()
	for {
		_ = client.SetReadDeadline(time.Now().Add(wait))
		first, err := client.r.Peek(1)
		if err == nil {
			return first[0] == 0x16, nil
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return false, err
		}
		_ = target.SetReadDeadline(time.Now().Add(wait / 10))
		if _, err = target.r.Peek(1); err == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
			return false, nil
		}
	}
}

// intercept speaks TLS with both sides. The target chooses the protocol first, so the
// client gets exactly what it would have got without the proxy. When the proxy cannot
// open the connection it passes it on unread: it must not be what keeps a target away.
func (p *proxy) intercept(client peeked, target *net.TCPConn, agent, host string, port int, head []byte) {
	first := &opening{peeked: client}
	var toTarget halfCloser
	problem := errors.New("the client's TLS cannot be read")
	deadline := time.Now().Add(connectTime)
	_ = client.SetDeadline(deadline)
	protocol := ""
	toClient := tls.Server(first, &tls.Config{MinVersion: tls.VersionTLS10, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if toTarget, protocol, problem = p.secure(target, p.address(target, host, port), hello); problem != nil {
			return nil, problem
		}
		problem = errors.New("the client's TLS does not fit the proxy")
		name := hello.ServerName
		if name == "" {
			name = host
		}
		return p.ca.config(name, protocol)
	}})
	err := toClient.Handshake()
	_ = client.SetDeadline(time.Time{})
	if toTarget != nil {
		defer toTarget.Close()
	}
	if err != nil && !first.answered {
		p.passUnread(first, agent, host, port, head, problem)
		return
	}
	s := p.out.session(agent, host, port, true)
	if err != nil {
		s.end(false, "TLS with the client failed: "+err.Error())
		return
	}
	if protocol == "h2" {
		next := newHTTP2(s)
		next.client.skip = len(preface)
		s.mu.Lock()
		s.reader = next
		s.mu.Unlock()
	}
	p.relay(s, toClient, toTarget)
}

// opening keeps what the client said first, as long as it got no answer but a refusal.
type opening struct {
	peeked
	said     []byte
	answered bool
}

func (o *opening) Read(b []byte) (int, error) {
	n, err := o.peeked.Read(b)
	if !o.answered {
		o.said = append(o.said, b[:n]...)
	}
	return n, err
}

func (o *opening) Write(b []byte) (int, error) {
	const alert = 0x15
	if !o.answered {
		if len(b) > 0 && b[0] == alert {
			return len(b), nil
		}
		// Only written during the handshake: later, both directions run at the same time.
		o.answered, o.said = true, nil
	}
	return o.peeked.Write(b)
}

// passUnread connects the client with the target itself.
func (p *proxy) passUnread(client *opening, agent, host string, port int, head []byte, problem error) {
	said := client.said
	s := p.out.session(agent, host, port, true)
	s.mu.Lock()
	s.reader = &sealed{s: s, e: &exchange{
		protocol: "http1", method: "CONNECT", created: time.Now(), head: head, requestDone: true,
		notes: []string{problem.Error()},
	}}
	s.mu.Unlock()
	target, err := p.dial(host, port)
	if err != nil {
		s.end(false, err.Error())
		return
	}
	defer target.Close()
	if _, err = target.Write(said); err != nil {
		s.end(false, err.Error())
		return
	}
	s.see(true, said)
	p.relay(s, client.peeked, target)
}

// relay passes bytes in both directions until both sides are done.
func (p *proxy) relay(s *session, clientSide, targetSide halfCloser) {
	client, target := &patient{halfCloser: clientSide, linger: p.linger}, &patient{halfCloser: targetSide, linger: p.linger}
	over := make(chan struct{})
	go func() {
		defer close(over)
		written, err := p.pass(s, false, client, target)
		s.end(err == nil, leaver(written))
		// Closing at once would throw away what the client has not read yet.
		if !written || client.CloseWrite() != nil {
			client.Close()
			return
		}
		client.limit()
	}()
	written, err := p.pass(s, true, target, client)
	if err == nil {
		s.clientStopped(noteBroken) // before the target learns of it, as its answer can come at once
	}
	switch {
	case !written:
		// The target takes no more, but it may have answered before it stopped.
		target.limit()
		go discard(clientSide) // not the patient one, which would wait longer than hangUp
	case err == nil && target.CloseWrite() == nil:
		target.limit()
	default:
		s.end(false, noteClientLeft)
		target.Close()
	}
	<-over
}

// leaver names who ended the exchange when nothing more goes from the target to the client.
func leaver(written bool) string {
	if written {
		return noteTargetLeft
	}
	return noteClientLeft
}

// pass copies one direction. written is false when the receiver is gone; err is nil when
// the sender ended properly.
func (p *proxy) pass(s *session, fromClient bool, to io.Writer, from io.Reader) (written bool, err error) {
	buffer := p.buffers.Get().(*[]byte)
	defer p.buffers.Put(buffer)
	for {
		n, err := from.Read(*buffer)
		if n > 0 {
			// Recorded first: the answer to these bytes must not be seen before them.
			if !s.see(fromClient, (*buffer)[:n]) && fromClient && s.out.stopped.Load() {
				return false, net.ErrClosed
			}
			if _, writeErr := to.Write((*buffer)[:n]); writeErr != nil {
				return false, writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return true, err
		}
	}
}

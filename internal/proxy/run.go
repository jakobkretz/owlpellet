// Package proxy passes HTTP traffic on, byte for byte, and records a copy of it.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Options say where the proxy listens and where it keeps its files.
type Options struct {
	Listen    string // address to listen on
	History   string // SQLite file for the recorded traffic
	Authority string // folder with ca.crt and ca.key, made when they are missing
	Upstream  string // host:port of an HTTP proxy that is the way out, or nothing
	FirstID   int64  // lowest id that a new entry gets, or 0
}

// MaxFirstID leaves room for more entries than any history has, in the 18 digits that the
// Python side reads.
const MaxFirstID = 1e17

// endTime is how long the end waits for a history that cannot be written.
var endTime = 10 * time.Second

// Run passes traffic on until ctx ends, and then records what is still open.
func Run(ctx context.Context, options Options) error {
	ca, err := openAuthority(options.Authority)
	if err != nil {
		return fmt.Errorf("could not open the certificate authority: %w", err)
	}
	out, err := openRecorder(options.History)
	if err != nil {
		return fmt.Errorf("could not open the history: %w", err)
	}
	l, err := net.Listen("tcp", options.Listen)
	if err != nil {
		return err
	}
	// Not before Listen: a second start by mistake must not move the ids of the running proxy.
	if err := startAt(out.db, options.FirstID); err != nil {
		return fmt.Errorf("could not set the first id of the history: %w", errors.Join(err, l.Close()))
	}
	at := l.Addr().(*net.TCPAddr)
	if !at.IP.IsLoopback() {
		log.Printf("Warning: %s can be reached from other computers. Whoever reaches it can send requests from this one", at)
	}
	go func() { <-ctx.Done(); l.Close() }()
	p := newProxy(ca, out, at.Port)
	p.upstream = options.Upstream
	accept(l, p)
	defer p.children.Range(func(c, _ any) bool { c.(*child).Close(); return true }) // they would go on alone
	return out.close(endTime)
}

// UntilStopped is done when someone ends the program. Closing the terminal ends it too, unless
// it was started to go on, as with nohup. From release on, a signal ends it as usual. release
// returns the one that came before.
func UntilStopped() (stopped context.Context, release func() os.Signal) {
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGINT}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	stopped, stop := context.WithCancel(context.Background())
	arrived, read := make(chan os.Signal, 1), make(chan struct{})
	var came os.Signal
	signal.Notify(arrived, signals...)
	go func() {
		defer close(read)
		select {
		case came = <-arrived:
			stop()
		case <-stopped.Done():
		}
	}()
	return stopped, func() os.Signal {
		signal.Stop(arrived)
		stop()
		<-read
		select {
		case came = <-arrived:
		default:
		}
		return came
	}
}

// stoppedBy is the signal that ended a handshake.
type stoppedBy struct{ os.Signal }

func (stoppedBy) Error() string { return "stopped within the handshake" }

func accept(l net.Listener, p *proxy) {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // too many open files, for example
			log.Print(err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go p.serve(c.(*net.TCPConn))
	}
}

// Package proxy passes HTTP traffic on, byte for byte, and records a copy of it.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"time"
)

// Options say where the proxy listens and where it keeps its files.
type Options struct {
	Listen    string // address to listen on
	History   string // SQLite file for the recorded traffic
	Authority string // folder with ca.crt and ca.key, made when they are missing
	Upstream  string // host:port of an HTTP proxy that is the way out, or nothing
}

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
	at := l.Addr().(*net.TCPAddr)
	if !at.IP.IsLoopback() {
		log.Printf("Warning: %s can be reached from other computers. Whoever reaches it can send requests from this one", at)
	}
	go func() { <-ctx.Done(); l.Close() }()
	p := newProxy(ca, out, at.Port)
	p.upstream = options.Upstream
	accept(l, p)
	out.close(10 * time.Second)
	return nil
}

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

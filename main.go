//go:debug rsa1024min=0
//go:debug tlsdemote256ecc=0
//go:debug tlssha1=1
//go:debug x509negativeserial=1

// Command owlpellet passes HTTP traffic on, byte for byte, and records it.
//
//	owlpellet [-listen 127.0.0.1:48080] [-history FILE] [-ca FOLDER]
//	owlpellet send -target HOST:PORT [-tls] [-history FILE] < REQUEST
//
// The bytes go through unchanged; a copy of them is taken apart and written to the
// history, a SQLite file that python/owlpellet/history_store.py searches. An error in
// reading the copy therefore never changes the traffic.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"
)

// The go:debug lines above: targets have odd certificates, which Go no longer accepts by
// default (old versions and ciphers of TLS are allowed in certs.go and tls.go), and
// without tlsdemote256ecc=0 Go starts TLS with P-384, which costs half of the time of a
// new connection. "go install" ignores the same lines in go.mod, which are for the tests.

func main() {
	if len(os.Args) > 1 && os.Args[1] == "send" {
		if err := sendCommand(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	listen := flag.String("listen", "127.0.0.1:48080", "address to listen on")
	history := flag.String("history", "", "SQLite file for the recorded traffic (default ~/.owlpellet/history.db)")
	folder := flag.String("ca", "", "folder with ca.crt and ca.key, made when they are missing (default ~/.owlpellet)")
	upstream := flag.String("upstream", "", "host:port of an HTTP proxy that is the way out")
	version := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if *version {
		fmt.Println("owlpellet", built())
		return
	}
	if *folder == "" {
		*folder = privateFolder()
	}
	if *history == "" {
		*history = filepath.Join(privateFolder(), "history.db")
	}
	// A small live heap makes the collector run all the time while connections come and go.
	// The limit takes the room back when large bodies fill the memory.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(200)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(512 << 20)
	}
	ca, err := openAuthority(*folder)
	if err != nil {
		log.Fatalf("Could not open the certificate authority: %v", err)
	}
	out, err := openRecorder(*history)
	if err != nil {
		log.Fatalf("Could not open the history: %v", err)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	at := l.Addr().(*net.TCPAddr)
	if !at.IP.IsLoopback() {
		log.Printf("Warning: %s can be reached from other computers. Whoever reaches it can send requests from this one", at)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-stop; l.Close() }()
	p := newProxy(ca, out, at.Port)
	p.upstream = *upstream
	accept(l, p)
	out.close(10 * time.Second)
}

// built is the version that Go wrote into the program.
func built() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(unknown version)"
	}
	return info.Main.Version
}

// privateFolder is where everything goes that was given no place. Only its owner can read it.
func privateFolder() string {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	folder := filepath.Join(home, ".owlpellet")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		log.Fatal(err)
	}
	return folder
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

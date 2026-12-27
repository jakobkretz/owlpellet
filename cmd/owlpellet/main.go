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
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"

	"github.com/jakobkretz/owlpellet/internal/proxy"
)

// The go:debug lines above: targets have odd certificates, which Go no longer accepts by
// default (old versions and ciphers of TLS are allowed in internal/proxy), and
// without tlsdemote256ecc=0 Go starts TLS with P-384, which costs half of the time of a
// new connection. "go install" ignores the same lines in go.mod, which are for the tests.

func main() {
	if len(os.Args) > 1 && os.Args[1] == "send" {
		if err := send(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	listen := flag.String("listen", "127.0.0.1:48080", "address to listen on")
	history := flag.String("history", "", "SQLite file for the recorded traffic (default ~/.owlpellet/history.db)")
	folder := flag.String("ca", "", "folder with ca.crt and ca.key, made when they are missing (default ~/.owlpellet)")
	upstream := flag.String("upstream", "", "host:port of an HTTP proxy that is the way out")
	first := flag.Int64("first-id", 1, "lowest id that a new entry of the history gets")
	version := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if flag.NArg() > 0 || *first < 1 || *first > proxy.MaxFirstID {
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	options := proxy.Options{Listen: *listen, History: *history, Authority: *folder, Upstream: *upstream, FirstID: *first}
	if err := proxy.Run(ctx, options); err != nil {
		log.Fatal(err)
	}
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

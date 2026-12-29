package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jakobkretz/owlpellet/internal/proxy"
)

// send is "owlpellet send": it reads a request from stdin, sends exactly these bytes,
// records the exchange and prints the outcome as JSON.
func send(args []string) error {
	flags := flag.NewFlagSet("send", flag.ExitOnError)
	history := flags.String("history", "", "SQLite file for the recorded traffic (default ~/.owlpellet/history.db)")
	target := flags.String("target", "", "host:port to send to")
	isTLS := flags.Bool("tls", false, "speak TLS with the target")
	own := flags.Int("own-port", 48080, "port of the proxy, which is no target")
	upstream := flags.String("upstream", "", "host:port of an HTTP proxy that is the way out")
	limit := flags.Duration("limit", 30*time.Second, "how long to wait for the answer")
	agent := flags.String("agent", "", "name of who sends it, for the history")
	repeats := flags.Int64("repeats", 0, "id of the entry it was made from, for the history")
	_ = flags.Parse(args)
	if *target == "" {
		return errors.New("send needs -target HOST:PORT")
	}
	if *history == "" {
		*history = filepath.Join(privateFolder(), "history.db")
	}
	request, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	outcome, err := proxy.Send(request, proxy.SendOptions{
		History: *history, Target: *target, TLS: *isTLS, OwnPort: *own, Upstream: *upstream, Limit: *limit,
		Agent: *agent, Repeats: *repeats,
	})
	if err != nil {
		return err
	}
	err = json.NewEncoder(os.Stdout).Encode(outcome)
	if self, _ := os.FindProcess(os.Getpid()); outcome.Stopped != nil && self.Signal(outcome.Stopped) == nil {
		time.Sleep(time.Second) // the signal ends the program, so that a loop of the shell ends, too
	}
	return err
}

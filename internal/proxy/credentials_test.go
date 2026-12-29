package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
)

const credentials = "Proxy-Authorization: Basic c2VjcmV0\r\n"

// capturing is a target that answers each connection once and tells what it got.
func capturing(t *testing.T, length int) (address string, got chan string) {
	got = make(chan string, 1)
	return raw(t, func(c *net.TCPConn) {
		got <- read(t, c, length)
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
	}), got
}

func TestCredentialsForTheProxyStayInTheProxy(t *testing.T) {
	const kept = "Host: x\r\nX-Proxy-Authorization: a\r\nA: 1\r\n folded\r\nProxy-Authorizations: b\r\nProxy-Authenticate: c\r\nProxy-Connection\r\n\r\n"
	for name, line := range map[string]string{
		"plain":  credentials,
		"case":   "pROXY-aUTHORIZATION:Basic c2VjcmV0\r\n",
		"twice":  credentials + credentials,
		"spaced": "Proxy-Authorization : Basic c2VjcmV0\r\nProxy-Connection\t: close\r\n",
		"folded": "Proxy-Authorization: Basic\r\n c2VjcmV0\r\n\tc2VjcmV0\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			want := "GET /a HTTP/1.1\r\n" + kept
			address, got := capturing(t, len(want))
			r := start(t)
			c := r.dial()
			fmt.Fprintf(c, "GET http://%s/a HTTP/1.1\r\n%s%s", address, line, kept)
			if sent := <-got; sent != want {
				t.Errorf("%q instead of %q", sent, want)
			}
			if e := r.entries(1)[0]; string(e.request) != want {
				t.Errorf("%q instead of %q", e.request, want)
			}
		})
	}
}

func TestCredentialsForTheProxyAreNotRecordedWithAFailure(t *testing.T) {
	r := start(t)
	unread := raw(t, func(c *net.TCPConn) { _, _ = io.ReadFull(c, make([]byte, 5)) })
	for _, request := range []string{"GET http://127.0.0.1:1/", "CONNECT 127.0.0.1:1", "CONNECT " + unread} {
		c := r.dial()
		fmt.Fprintf(c, "%s HTTP/1.1\r\n%sX-Kept: 1\r\n\r\n", request, credentials)
		if strings.HasSuffix(request, unread) {
			read(t, c, len("HTTP/1.1 200 Connection established\r\n\r\n"))
			fmt.Fprint(c, "\x16\x03\x01\x00\x05nonsense")
		}
		_, _ = io.ReadAll(c)
	}
	for _, e := range r.entries(3) {
		if bytes.Contains(e.request, []byte("c2VjcmV0")) || !bytes.Contains(e.request, []byte("X-Kept: 1\r\n")) {
			t.Errorf("%q", e.request)
		}
	}
}

// What is inside a tunnel is for the target, even when it has the same name.
func TestARequestInATunnelKeepsItsCredentials(t *testing.T) {
	const request = "GET / HTTP/1.1\r\nHost: x\r\n" + credentials + "\r\n"
	address, got := capturing(t, len(request))
	r := start(t)
	c := r.tunnel(address)
	fmt.Fprint(c, request)
	if sent := <-got; sent != request {
		t.Errorf("%q", sent)
	}
	if e := r.entries(1)[0]; string(e.request) != request {
		t.Errorf("%q", e.request)
	}
}

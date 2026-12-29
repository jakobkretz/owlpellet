package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// secure speaks TLS with the target as the client would. What Go cannot do, such as the
// DHE key exchange of old servers, OpenSSL does.
func (p *proxy) secure(target *net.TCPConn, address string, hello *tls.ClientHelloInfo) (halfCloser, string, error) {
	var problem error
	if _, old := p.old.Load(address); !old {
		conn := tls.Client(target, &tls.Config{
			InsecureSkipVerify: true, // targets of a test often have bad certificates
			ServerName:         hello.ServerName,
			NextProtos:         hello.SupportedProtos,
			ClientSessionCache: p.sessions,
			MinVersion:         tls.VersionTLS10,
			CipherSuites:       allCiphers(),
			CurvePreferences:   curves,
			Renegotiation:      tls.RenegotiateFreelyAsClient,
		})
		_ = target.SetDeadline(time.Now().Add(connectTime))
		if problem = conn.Handshake(); problem == nil {
			_ = target.SetDeadline(time.Time{})
			return conn, conn.ConnectionState().NegotiatedProtocol, nil
		}
	}
	target.Close()
	conn, protocol, err := p.openSSL(address, hello)
	if err != nil {
		if problem != nil {
			err = fmt.Errorf("%w; %w", problem, err)
		}
		return nil, "", fmt.Errorf("TLS with the target failed: %w", err)
	}
	if !interrupted(problem) {
		p.old.Store(address, true)
	}
	return conn, protocol, nil
}

// interrupted says that a handshake failed for a reason that may be gone the next time.
func interrupted(problem error) bool {
	var said *net.OpError
	if errors.As(problem, &said) && said.Op == "remote error" { // an alert of the target
		return !strings.Contains(problem.Error(), "handshake failure") && !strings.Contains(problem.Error(), "protocol version")
	}
	for _, passing := range []error{io.EOF, io.ErrUnexpectedEOF, os.ErrDeadlineExceeded, syscall.ECONNRESET, syscall.EPIPE} {
		if errors.Is(problem, passing) {
			return true
		}
	}
	return false
}

// child is a TLS connection that another process holds.
type child struct {
	in, out *os.File
	process *exec.Cmd
	ended   chan struct{} // closed when it is gone
}

func (p *proxy) openSSL(address string, hello *tls.ClientHelloInfo) (halfCloser, string, error) {
	args := []string{
		"s_client", "-connect", address, "-quiet", "-brief", "-nocommands", "-min_protocol", "TLSv1",
		"-cipher", "ALL:COMPLEMENTOFALL:@SECLEVEL=0", "-legacy_server_connect", "-legacy_renegotiation",
	}
	if hello.ServerName != "" {
		args = append(args, "-servername", hello.ServerName)
	} else {
		args = append(args, "-noservername")
	}
	if p.upstream != "" {
		args = append(args, "-proxy", p.upstream)
	}
	protocol := ""
	if slices.Contains(hello.SupportedProtos, "http/1.1") {
		protocol = "http/1.1"
		args = append(args, "-alpn", protocol)
	}
	inRead, in, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	defer inRead.Close()
	out, outWrite, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil, "", err
	}
	defer outWrite.Close()
	c := &child{in, out, exec.Command("openssl", args...), make(chan struct{})} //nolint:gosec // no shell reads the arguments
	c.process.Stdin, c.process.Stdout = inRead, outWrite
	end := func() { _ = c.process.Process.Kill() }
	stopped, release := UntilStopped() // send does not wait for it yet, and would leave a process behind
	defer release()
	said, err := c.process.StderrPipe()
	if err == nil {
		err = c.process.Start()
	}
	if err != nil {
		in.Close()
		out.Close()
		return nil, "", fmt.Errorf("OpenSSL did not start: %w", err)
	}
	p.children.Store(c, nil)
	limit := time.AfterFunc(connectTime, end)
	defer limit.Stop()
	defer context.AfterFunc(stopped, end)()
	last := ""
	for lines := bufio.NewScanner(said); lines.Scan(); {
		if strings.HasPrefix(lines.Text(), "CONNECTION ESTABLISHED") {
			go func() { // it writes a few lines more, and has to be waited for
				for lines.Scan() {
				}
				_ = c.process.Wait()
				close(c.ended)
				p.children.Delete(c)
			}()
			return c, protocol, nil
		}
		last = lines.Text()
	}
	_ = c.Close()
	_ = c.process.Wait()
	p.children.Delete(c)
	switch {
	case !limit.Stop():
		last = fmt.Sprintf("no handshake within %s", connectTime)
	case c.process.ProcessState.ExitCode() < 0: // a signal
		return nil, "", fmt.Errorf("OpenSSL: %w", stoppedBy{release()})
	}
	return nil, "", fmt.Errorf("OpenSSL: %s", last)
}

func (c *child) Read(b []byte) (int, error) {
	n, err := c.out.Read(b)
	if errors.Is(err, io.EOF) {
		<-c.ended
		// 0 and 1 say that the target closed the connection. After a reset or a signal, a part
		// of the answer can be missing.
		if code := c.process.ProcessState.ExitCode(); code != 0 && code != 1 {
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, err
}

func (c *child) Write(b []byte) (int, error)       { return c.in.Write(b) }
func (c *child) CloseWrite() error                 { return c.in.Close() }
func (c *child) SetReadDeadline(t time.Time) error { return c.out.SetReadDeadline(t) }

func (c *child) Close() error {
	c.in.Close()
	_ = c.process.Process.Kill()
	return c.out.Close()
}

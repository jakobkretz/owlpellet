//go:build unix

package proxy

import "syscall"

// ownGroup is for OpenSSL. Ctrl-C ends all programs of a terminal, and if this one ended first,
// a part of an answer would look like all of it.
var ownGroup = &syscall.SysProcAttr{Setpgid: true}

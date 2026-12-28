//go:build !unix

package proxy

import "syscall"

var ownGroup *syscall.SysProcAttr

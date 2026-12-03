//go:build !windows

package web

import "syscall"

const finderArchiveReadFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

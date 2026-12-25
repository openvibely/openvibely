//go:build unix

package agenttools

import "syscall"

const regularReadFlags = syscall.O_NONBLOCK | syscall.O_NOCTTY

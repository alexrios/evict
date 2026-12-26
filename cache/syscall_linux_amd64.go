//go:build linux && amd64

package cache

import "syscall"

const sysNewFstatat = syscall.SYS_NEWFSTATAT

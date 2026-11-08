package sandbox

import (
	"syscall"
)

const sysNoFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

//go:build unix

package uploadstore

import (
	"os"
	"syscall"
)

// A FIFO substituted after Lstat must not block the verifier.
const imageReadFlags = os.O_RDONLY | syscall.O_NONBLOCK

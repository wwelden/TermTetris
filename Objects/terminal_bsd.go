//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package Objects

import "golang.org/x/sys/unix"

func discardUnread(fd int) {
	const fread = 1 // FREAD in sys/fcntl.h: the input queue
	_ = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, fread)
}

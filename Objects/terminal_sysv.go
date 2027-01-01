//go:build aix || linux || solaris

package Objects

import "golang.org/x/sys/unix"

func discardUnread(fd int) {
	_ = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}

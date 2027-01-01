package Objects

import (
	"os"

	"golang.org/x/sys/unix"
)

// suspendIgnoredWithoutProc asks the kernel. The ps of macOS can't print the
// ignored signals.
func suspendIgnoredWithoutProc() bool {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	return err == nil && info.Proc.P_sigignore&(1<<(uint(unix.SIGTSTP)-1)) != 0
}

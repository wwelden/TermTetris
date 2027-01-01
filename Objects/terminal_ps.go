//go:build unix && !darwin

package Objects

import (
	"os"
	"os/exec"
	"strconv"
)

func suspendIgnoredWithoutProc() bool {
	mask, _ := exec.Command("ps", "-o", "sigignore=", "-p", strconv.Itoa(os.Getpid())).Output()
	return hasSuspend(mask)
}

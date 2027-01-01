//go:build linux || darwin

package Objects

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Linux has two ways to find out, so it can check the one for the BSDs too.
func TestSuspendIgnored(t *testing.T) {
	if os.Getenv("TERMTETRIS_TEST_CHILD") == "1" {
		fmt.Println("ignored:", suspendIgnored(), suspendIgnoredWithoutProc())
		return
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip(err)
	}
	for trap, want := range map[string]string{
		"":               "ignored: false false\n",
		`trap "" TSTP; `: "ignored: true true\n",
		`trap "" TTIN; `: "ignored: false false\n",
	} {
		t.Run(fmt.Sprintf("%q", trap), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("sh", "-c", trap+`exec "$0" -test.run="^TestSuspendIgnored$"`, os.Args[0])
			cmd.Env = append(os.Environ(), "TERMTETRIS_TEST_CHILD=1")
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if got := string(out[:min(len(out), len(want))]); got != want {
				t.Errorf("the game says %q, want %q", got, want)
			}
		})
	}
}

// A suspend that comes while the game is ending must not stop it, or the shell
// would show a stopped job that is already done.
func TestEndedGameIsNotSuspended(t *testing.T) {
	if os.Getenv("TERMTETRIS_TEST_CHILD") == "1" {
		tty := terminal{out: io.Discard}
		if err := tty.startSignals(); err != nil {
			t.Fatal(err)
		}
		_ = tty.leave(closed, "")
		tty.suspendJob()
		go tty.watchSignals()
		time.Sleep(500 * time.Millisecond)
		return
	}
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "TERMTETRIS_TEST_CHILD=1")
	// In its own process group, it doesn't stop the test when it stops its job.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var status unix.WaitStatus
	_, err := unix.Wait4(cmd.Process.Pid, &status, unix.WUNTRACED, nil)
	for err == unix.EINTR {
		_, err = unix.Wait4(cmd.Process.Pid, &status, unix.WUNTRACED, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	if status.Stopped() {
		t.Errorf("the game was stopped by %v", status.StopSignal())
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	} else if status.ExitStatus() != 0 {
		t.Errorf("the child ended with status %d", status.ExitStatus())
	}
}

// On a 64-bit big-endian processor, the upper half of the int is written.
func TestProcessGroup(t *testing.T) {
	const group = 123456
	for _, read := range []int64{group, group << 32} {
		if got := processGroup(int(read)); int64(int(read)) == read && got != group {
			t.Errorf("processGroup(%#x) = %d, want %d", read, got, group)
		}
	}
}

// macOS answers for a pipe as if it were a terminal of process group 0.
func TestPipeIsNotInTheBackground(t *testing.T) {
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	os.Stdin = r
	if !inForeground() {
		t.Error("the game would stop instead of playing piped keys")
	}
}

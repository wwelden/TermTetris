//go:build unix

package Objects

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var errBackground = errors.New("the keyboard belongs to another job, and no shell can bring the game to the foreground")

// startSignals begins catching signals and waits until the game is in the
// foreground, where it may change the terminal.
func (t *terminal) startSignals() error {
	t.sigs = make(chan os.Signal, 8)
	t.cont = make(chan os.Signal, 1)
	t.neverSuspend = suspendIgnored()
	// A background process gets SIGTTIN for reading the keyboard. Its default
	// action would stop the game again before it could handle a fatal signal.
	signal.Notify(make(chan os.Signal), unix.SIGTTIN)
	signal.Notify(t.cont, unix.SIGCONT)
	t.catchSignals()
	return t.waitForForeground()
}

func (t *terminal) catchSignals() {
	signal.Notify(t.sigs, unix.SIGTERM, unix.SIGQUIT)
	if !t.neverSuspend {
		signal.Notify(t.sigs, unix.SIGTSTP)
	}
	for _, sig := range []os.Signal{unix.SIGINT, unix.SIGHUP} {
		if !signal.Ignored(sig) { // as under nohup
			signal.Notify(t.sigs, sig)
		}
	}
}

// watchSignals sets up the game's screen, now and whenever the game is resumed,
// and gives it back when a signal ends or suspends the game.
func (t *terminal) watchSignals() {
	for {
		t.untilFatal(t.enter)
		select {
		case sig := <-t.sigs:
			t.dieIfFatal(sig)
			for t.ending.Load() { // quitting goes on instead of a suspend
				t.dieIfFatal(<-t.sigs)
			}
			var err error
			t.untilFatal(func() { err = t.leave(suspended, "") })
			wholeJob := t.wholeJob.Swap(false)
			if err != nil {
				continue // the next write returns it too, which ends the game
			}
			t.stopProcess(wholeJob)
		case <-t.cont: // for example after SIGSTOP, which can't be caught
		}
		if err := t.waitForForeground(); err != nil { // resumed with bg
			t.untilFatal(func() {
				t.mu.Lock()
				defer t.mu.Unlock()
				t.fail(err)
			})
		}
	}
}

// waitForForeground stops the game for as long as it is in the background. It
// gives up if the system doesn't let it stop, because then there is no shell
// that could bring it to the foreground.
func (t *terminal) waitForForeground() error {
	for ignored := 0; ignored < 5; ignored++ {
		if soonInForeground() {
			return nil
		}
		if t.stopProcess(false) {
			ignored = -1
		}
	}
	return errBackground
}

// suspendJob does what Ctrl-Z does outside raw mode: it suspends everything
// the shell runs as this job, such as a script that started the game. The rest
// is stopped only after the game gave the terminal back, because the shell goes
// on as soon as the script has stopped.
func (t *terminal) suspendJob() {
	if t.neverSuspend {
		return
	}
	t.wholeJob.Store(true)
	select {
	case t.sigs <- unix.SIGTSTP:
	default: // others are waiting already
	}
}

func (t *terminal) dieIfFatal(sig os.Signal) {
	if sig != unix.SIGTSTP {
		_ = t.leaveForGood(stalledOutput, "")
		die(sig)
	}
}

// untilFatal waits for f, which a stalled terminal can block, but still lets a
// fatal signal end the game. A suspend has to wait until f is done.
func (t *terminal) untilFatal(f func()) {
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	suspend := false
	for {
		select {
		case <-done:
			if suspend {
				select {
				case t.sigs <- unix.SIGTSTP:
				default: // others are waiting already
				}
			}
			return
		case sig := <-t.sigs:
			t.dieIfFatal(sig)
			suspend = true
		}
	}
}

// stopProcess stops the game until it is resumed, and the rest of its job too
// if wholeJob is set. It does nothing if the job was resumed already, since
// nobody would resume it again. Fatal signals have their default action
// meanwhile, so that they work even if the game is resumed in the background,
// where it only stops again. It returns false if the game was not resumed
// because it did not stop.
func (t *terminal) stopProcess(wholeJob bool) bool {
	signal.Stop(t.sigs)
	defer t.catchSignals()
	for len(t.sigs) > 0 {
		t.dieIfFatal(<-t.sigs)
	}
	select {
	case <-t.cont:
		return true
	default:
	}
	if t.ending.Load() {
		return false
	}
	pid := unix.Getpid()
	if wholeJob {
		pid = 0
	}
	// Go keeps SIGTSTP's handler once it was caught, so that signal would no
	// longer stop the game. It would stop the others, and the shell could then
	// resume the job, or lose keys to the game, before the game has stopped
	// itself. SIGSTOP would stop all, but also where no shell could resume
	// them. The system ignores SIGTTOU there.
	_ = unix.Kill(pid, unix.SIGTTOU)
	select {
	case <-t.cont:
		return true
	case <-time.After(200 * time.Millisecond): // it was ignored
	}
	// Or it took that long until the game was resumed, and both are ready.
	select {
	case <-t.cont:
		return true
	case <-time.After(20 * time.Millisecond):
		return false
	}
}

// die ends the process with the signal's default action, so that the shell
// sees what killed it.
func die(sig os.Signal) {
	if sig == unix.SIGQUIT {
		// Go would print its stacks and exit with 2, but it would wait forever
		// for a stalled terminal.
		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		printed := make(chan struct{})
		go func() {
			fmt.Fprintf(os.Stderr, "SIGQUIT: quit\n\n%s", stacks)
			close(printed)
		}()
		select {
		case <-printed:
		case <-time.After(stalledOutput):
		}
		os.Exit(2)
	}
	signal.Reset(sig)
	_ = unix.Kill(unix.Getpid(), sig.(syscall.Signal))
	time.Sleep(time.Second)
	os.Exit(1)
}

// suspendIgnored reports whether the game was started with SIGTSTP ignored, as
// by a script that must not be suspended. Stopping only the game would hang it.
// Go can't tell, but Linux lists the ignored signals in a file.
func suspendIgnored() bool {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return suspendIgnoredWithoutProc()
	}
	_, rest, _ := bytes.Cut(status, []byte("\nSigIgn:"))
	mask, _, _ := bytes.Cut(rest, []byte("\n"))
	return hasSuspend(mask)
}

// hasSuspend reports whether SIGTSTP is in a hexadecimal mask of signals. The
// low 32 bits are enough for it, and some systems print more than 64.
func hasSuspend(mask []byte) bool {
	mask = bytes.TrimSpace(mask)
	signals, err := strconv.ParseUint(string(mask[max(0, len(mask)-8):]), 16, 32)
	return err == nil && signals&(1<<(uint(unix.SIGTSTP)-1)) != 0
}

// soonInForeground is inForeground for a process that was just started or
// resumed. Some shells only then put it in the foreground.
func soonInForeground() bool {
	for range 10 {
		if inForeground() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// inForeground reports whether the game may read keys and change the
// terminal's settings. The system stops background processes that try. Without
// a keyboard the game does neither, and drawing is allowed in the background.
func inForeground() bool {
	// Ask this first, because macOS has a process group for pipes too: 0.
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return true
	}
	own, err := unix.Getpgid(0)
	if err != nil {
		return true
	}
	pgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	return err != nil || processGroup(pgrp) == own
}

// hasUnread reports whether the terminal has input that the game had no time to
// read yet.
func hasUnread(fd int) bool {
	if !term.IsTerminal(fd) {
		return false
	}
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(poll, 0)
	return err == nil && n > 0 && poll[0].Revents&unix.POLLIN != 0
}

// processGroup fixes what IoctlGetInt returns. The system writes 32 bits, which
// are the upper half of an int on a 64-bit big-endian processor.
func processGroup(n int) int {
	return int(int32(n) | int32(int64(n)>>32))
}

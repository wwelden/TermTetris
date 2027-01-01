//go:build unix

package Objects

import (
	"bytes"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// startSignals begins catching signals and waits until the game is in the
// foreground, where it may change the terminal.
func (t *terminal) startSignals() {
	t.sigs = make(chan os.Signal, 8)
	t.cont = make(chan os.Signal, 1)
	t.neverSuspend = suspendIgnored()
	// A background process gets SIGTTIN for reading the keyboard. Its default
	// action would stop the game again before it could handle a fatal signal.
	signal.Notify(t.cont, unix.SIGCONT, unix.SIGTTIN)
	t.catchSignals()
	for !inForeground() {
		t.stopProcess()
	}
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
			t.untilFatal(func() { t.leave(suspended, "") })
			t.stopProcess()
		case <-t.cont: // for example after SIGSTOP, which can't be caught
		}
		for !inForeground() { // resumed with bg
			t.stopProcess()
		}
	}
}

func (t *terminal) dieIfFatal(sig os.Signal) {
	if sig != unix.SIGTSTP {
		t.leaveForGood(stalledOutput, "")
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

// stopProcess stops the game until it is resumed. Fatal signals have their
// default action meanwhile, so that they work even if the game is resumed in
// the background, where it only stops again.
func (t *terminal) stopProcess() {
	signal.Stop(t.sigs)
	defer t.catchSignals()
	for len(t.sigs) > 0 {
		t.dieIfFatal(<-t.sigs)
	}
	select {
	case <-t.cont:
	default:
	}
	// Go keeps SIGTSTP's handler once it was caught, so that signal would no
	// longer stop the process. SIGSTOP would, but also where no shell could
	// resume it. The system ignores SIGTTOU there.
	_ = unix.Kill(unix.Getpid(), unix.SIGTTOU)
	select {
	case <-t.cont:
	case <-time.After(200 * time.Millisecond): // it was ignored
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

// suspendJob does what Ctrl-Z does outside raw mode: it suspends everything
// the shell runs as this job, such as a script that started the game.
func suspendJob() {
	_ = unix.Kill(0, unix.SIGTSTP)
}

// suspendIgnored reports whether the game was started with SIGTSTP ignored, as
// by a script that must not be suspended. Stopping only the game would hang it.
// Go can't tell, but Linux lists the ignored signals as a hexadecimal mask.
func suspendIgnored() bool {
	status, _ := os.ReadFile("/proc/self/status")
	_, rest, _ := bytes.Cut(status, []byte("\nSigIgn:"))
	var ignored uint64
	_, _ = fmt.Sscanf(string(rest), "%x", &ignored)
	return ignored&(1<<(uint(unix.SIGTSTP)-1)) != 0
}

// inForeground reports whether the game may change the terminal. The system
// stops background processes that try.
func inForeground() bool {
	own, err := unix.Getpgid(0)
	if err != nil {
		return true
	}
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		pgrp, err := unix.IoctlGetInt(int(f.Fd()), unix.TIOCGPGRP)
		if err == nil && pgrp != own {
			return false
		}
	}
	return true
}

package Objects

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"
)

const (
	// The game draws on the alternate screen (DEC mode 1049), which leaves the
	// shell's screen and scrollback as they were.
	altScreenOn  = "\033[?1049h"
	altScreenOff = "\033[?1049l"
	clearScreen  = "\033[2J\033[H"
	hideCursor   = "\033[?25l"
	showCursor   = "\033[?25h"

	// How long a fatal signal waits for a terminal that takes no more output,
	// and quitting at least for the last line.
	stalledOutput = 500 * time.Millisecond
)

type screenState int

const (
	notStarted screenState = iota
	playing
	suspended
	closed
)

// terminal owns entering and leaving the game's screen. Every way out goes
// through leave, whichever goroutine notices it first. Everything the game
// prints is written with mu held, so a stalled terminal can keep mu locked. Only
// writeOutput, watchSignals and leaveForGood's goroutine may wait for it.
type terminal struct {
	mu    sync.Mutex
	out   io.Writer
	state screenState
	err   error // the first write or setup that failed, which ends the game

	// The shell's settings, nil if stdin is no terminal.
	saved atomic.Pointer[term.State]

	redraw atomic.Bool // the screen was cleared and no frame was drawn since

	sigs chan os.Signal // signals that kill or suspend the game
	cont chan os.Signal // the game was resumed or is in the background

	neverSuspend bool        // whoever started the game can't be suspended
	wholeJob     atomic.Bool // the next suspend is for everything in the job

	handedOver bool        // the shell got its settings back when the game was suspended
	ending     atomic.Bool // the game is over, so it can't be suspended anymore
}

// open remembers the terminal's settings and changes them for the game. It
// leaves the output to watchSignals, which begins with enter.
func (t *terminal) open(out io.Writer) error {
	t.out = out
	if err := t.startSignals(); err != nil {
		return err
	}
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		saved, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		t.saved.Store(saved)
	}
	go t.watchSignals()
	return nil
}

// hasKeyboard reports whether keys come from a terminal, not a pipe or file.
func (t *terminal) hasKeyboard() bool {
	return t.saved.Load() != nil
}

// enter switches to the game's screen and has the game drawn there. It also
// repairs the screen if something else changed the settings while the game was
// stopped. After an error, write fails too, which ends the game.
func (t *terminal) enter() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == closed {
		return
	}
	t.redraw.Store(true)
	if t.err != nil {
		return
	}
	if t.hasKeyboard() {
		previous, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err != nil {
			t.err = err
			return
		}
		if t.state == suspended && t.handedOver { // they can have changed meanwhile
			t.saved.Store(previous)
		}
	}
	out := clearScreen + hideCursor
	if t.state != playing {
		out = altScreenOn + out
	}
	t.state = playing
	_, t.err = io.WriteString(t.out, out)
}

// leave gives the terminal back to the shell and prints result there. Nothing
// is drawn afterwards until enter, and never again if next is closed. Calling
// it twice is safe. It returns the first error of the whole game.
func (t *terminal) leave(next screenState, result string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == closed {
		return nil
	}
	var restoreErr error
	restore := t.state != suspended
	if next == closed {
		t.ending.Store(true)
		if restore {
			// Settings first: unlike the output, this can't get stuck.
			_, restoreErr = t.restoreSettings()
		}
	}
	if t.state == playing {
		// The erase is for terminals without an alternate screen, where the
		// cursor is still on the frame's last line. On the shell's screen it
		// could erase what was printed before the game.
		result = syncEnd + wrapOn + showCursor + "\r\033[K" + altScreenOff + result
	}
	_, err := io.WriteString(t.out, result)
	if restore && next == suspended {
		// Settings last, so that q still works while the output is stuck.
		var restoreErr error
		t.handedOver, restoreErr = t.restoreSettings()
		if err == nil {
			err = restoreErr
		}
	}
	if err == nil || next == closed { // otherwise leaving for good tries again
		t.state = next
	}
	t.fail(err)
	if t.err != nil {
		return drawError(t.err)
	}
	return restoreErr
}

// fail has the next write return err, unless there was an error before. The
// caller holds mu.
func (t *terminal) fail(err error) {
	if t.err == nil {
		t.err = err
	}
}

// leaveForGood is leave for a process that is about to end. If a write to a
// stalled terminal holds it up for longer than wait, it only restores the
// settings.
func (t *terminal) leaveForGood(wait time.Duration, result string) error {
	left := make(chan error, 1)
	go func() { left <- t.leave(closed, result) }()
	select {
	case err := <-left:
		return err
	case <-time.After(wait):
		_, err := t.restoreSettings()
		return err
	}
}

// restoreSettings puts back the settings and discards unread input, so the
// shell doesn't get it. It reports whether it did: a background process must
// leave both to the shell.
func (t *terminal) restoreSettings() (bool, error) {
	saved := t.saved.Load()
	if saved == nil || !inForeground() {
		return false, nil
	}
	fd := int(os.Stdin.Fd())
	err := term.Restore(fd, saved)
	for tries := 1; errors.Is(err, syscall.EINTR) && tries < 10; tries++ {
		err = term.Restore(fd, saved)
	}
	discardUnread(fd)
	if err != nil {
		return false, fmt.Errorf("could not restore the terminal's settings: %w", err)
	}
	return true, nil
}

// write draws on the game's screen, or does nothing while the shell has it.
// A frame dropped here is not missed, because enter asks for a new one.
func (t *terminal) write(s string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err != nil || t.state != playing {
		return t.err
	}
	t.redraw.Store(false)
	_, err := io.WriteString(t.out, s)
	return err
}

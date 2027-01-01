package Objects

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/term"
)

func TestLeavingTwiceRestoresOnce(t *testing.T) {
	var out strings.Builder
	tty := terminal{out: &out}
	tty.enter()
	tty.leave(closed, "result")
	tty.leave(closed, "result")
	tty.leave(suspended, "") // must not reopen a closed screen
	tty.enter()
	if err := tty.write("late frame"); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), altScreenOn) != 1 || strings.Count(out.String(), altScreenOff) != 1 {
		t.Errorf("want one switch to the alternate screen and back, got %q", out.String())
	}
	if !strings.HasSuffix(out.String(), altScreenOff+"result") {
		t.Errorf("drew after leaving: %q", out.String())
	}
}

// brokenTerminal accepts some writes before it fails.
type brokenTerminal int

var errBroken = errors.New("input/output error")

func (b *brokenTerminal) Write(p []byte) (int, error) {
	if *b--; *b < 0 {
		return 0, errBroken
	}
	return len(p), nil
}

// Issue #23. The writer notices the error, and the loop has to hear of it.
func TestWriteErrorStopsTheGame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		place(g, single, 5, 0)
		broken := brokenTerminal(3) // the first frame and two falls
		ran := play(g, keyboard(t), &broken)
		if want := 3 * fallInterval; g.gameOver || ran < want || ran > want+2*tickDuration {
			t.Errorf("game ran for %v, want it to end at the failed write after %v", ran, want)
		}
		if !errors.Is(g.drawErr, errBroken) {
			t.Errorf("drawErr = %v, want %v", g.drawErr, errBroken)
		}
	})
}

// failOnce fails only its first write, as after a passing hardware error.
type failOnce struct {
	written strings.Builder
	failed  bool
}

func (f *failOnce) Write(p []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errBroken
	}
	return f.written.Write(p)
}

// The game ends with the error even if the next write works, and then it still
// has to leave its screen.
func TestFailedSuspendIsNotForgotten(t *testing.T) {
	var out failOnce
	tty := terminal{out: &out, state: playing}
	if err := tty.leave(suspended, ""); !errors.Is(err, errBroken) {
		t.Errorf("suspending returned %v, want %v", err, errBroken)
	}
	tty.enter()
	if err := tty.write("frame"); !errors.Is(err, errBroken) {
		t.Errorf("drawing returned %v, want %v", err, errBroken)
	}
	if err := tty.leave(closed, ""); !errors.Is(err, errBroken) {
		t.Errorf("leaving returned %v, want %v", err, errBroken)
	}
	if got := out.written.String(); !strings.HasSuffix(got, altScreenOff) || strings.Contains(got, "frame") {
		t.Errorf("wrote %q after the error", got)
	}
}

func TestFailedRestoreIsAnError(t *testing.T) {
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	r, w, err := os.Pipe() // has no settings to restore
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	os.Stdin = r
	tty := terminal{out: io.Discard, state: playing}
	tty.saved.Store(new(term.State))
	if err := tty.leaveForGood(time.Second, ""); err == nil {
		t.Error("there was no error")
	}

	// Ctrl-Z must not leave the shell in raw mode. The game ends instead, which
	// tries again.
	tty = terminal{out: io.Discard, state: playing}
	tty.saved.Store(new(term.State))
	if err := tty.leave(suspended, ""); err == nil {
		t.Error("there was no error for suspending")
	}
	if err := tty.write("frame"); err == nil {
		t.Error("the game goes on")
	}
	if tty.state != playing {
		t.Error("leaving for good would not restore the settings")
	}
}

func TestFailedResumeStopsTheGame(t *testing.T) {
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	r, w, err := os.Pipe() // can't be put into raw mode
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	os.Stdin = r

	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(8, 6)
		g.tty.saved.Store(new(term.State))
		g.tty.state = suspended
		if ran := play(g, keyboard(t, time.Second, io.EOF), io.Discard); ran > 2*tickDuration || g.drawErr == nil {
			t.Errorf("game ran for %v, drawErr = %v, want it stopped with an error", ran, g.drawErr)
		}
		time.Sleep(time.Second) // let the keyboard finish
	})
}

// stuckTerminal takes no output until it is closed.
type stuckTerminal chan struct{}

func (s stuckTerminal) Write(p []byte) (int, error) {
	<-s
	return len(p), nil
}

// The terminal can also stall after the last frame, while the game leaves.
func TestLeavingAStalledTerminalEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck := make(stuckTerminal)
		tty := terminal{out: stuck, state: playing}
		start := time.Now()
		tty.leaveForGood(exitTimeout, "Final score: 0\n")
		if took := time.Since(start); took != exitTimeout {
			t.Errorf("leaving took %v, want %v", took, exitTimeout)
		}
		close(stuck)
	})
}

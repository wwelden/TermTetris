package Objects

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// Resizes while the real loop and writer run. Render asks stdout for the window
// size, so these tests make stdout a terminal whose size they control. What the
// game writes still goes to the writer given to play.

// resizableStdout makes stdout a terminal until the test ends, and returns a
// function that resizes it.
func resizableStdout(t *testing.T) (resize func(width, height int)) {
	t.Helper()
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no terminal to test with:", err)
	}
	stdout := os.Stdout
	os.Stdout = ptmx // both ends of a pty report the same size
	t.Cleanup(func() {
		os.Stdout = stdout
		ptmx.Close()
	})
	fd := ptmx.Fd()
	return func(width, height int) {
		size := [4]uint16{uint16(height), uint16(width)}
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&size))); errno != 0 {
			t.Errorf("could not resize the terminal: %v", errno)
		}
	}
}

// Skipping unchanged frames must not hold back what a resize changes.
func TestEveryResizeIsDrawnAtOnce(t *testing.T) {
	resize := resizableStdout(t)
	synctest.Test(t, func(t *testing.T) { // no time passes between these frames
		g := newTestGame(12, 22)
		var latest string
		for _, size := range [][2]int{{80, 30}, {80, 20}, {80, 19}, {23, 30}, {24, 23}, {80, 20}, {80, 30}} {
			width, height := size[0], size[1]
			resize(width, height)
			g.Render()
			if len(g.frames) != 1 {
				t.Fatalf("%dx%d: no frame was drawn", width, height)
			}
			latest = <-g.frames
			s := newScreen(width, height, "x")
			s.write(t, strings.TrimSuffix(strings.TrimPrefix(latest, syncBegin), syncEnd))
			lines := s.lines()
			if width >= 24 && height >= 23 {
				if !slices.Equal(lines[1:23], boardLines()) {
					t.Errorf("%dx%d: the board is missing:\n%s", width, height, strings.Join(lines, "\n"))
				}
			} else if want := fmt.Sprintf("have %dx%d", width, height); !strings.Contains(strings.Join(lines, " "), want) {
				t.Errorf("%dx%d: the message does not say %q:\n%s", width, height, want, strings.Join(lines, "\n"))
			}
		}

		// A terminal that is busy meanwhile still gets the message in the end.
		resize(80, 20)
		for range 3 {
			g.Render()
		}
		if len(g.frames) != 1 || !strings.Contains(<-g.frames, "have 80x20") {
			t.Error("the message was lost while the terminal was busy")
		}
	})
}

// A piece neither moves while the game is paused nor makes up for it later.
func TestPieceDoesNotJumpAfterAPause(t *testing.T) {
	resize := resizableStdout(t)
	for _, tt := range []struct {
		afterPause time.Duration
		want       Position
	}{
		{2 * tickDuration, Position{5, 2}},
		{fallInterval, Position{5, 3}},
	} {
		resize(80, 30)
		synctest.Test(t, func(t *testing.T) {
			g := newTestGame(12, 22)
			place(g, single, 5, 0)
			play(g, keyboard(t,
				2*fallInterval+fallInterval/2, func() { resize(80, 20) },
				2*tickDuration, "aaws",
				100*fallInterval, "Ds", 2*tickDuration, func() { resize(24, 23) },
				tt.afterPause, "q"), io.Discard)
			if g.ActivePiece.Position != tt.want {
				t.Errorf("%v after the pause the piece is at %v, want %v", tt.afterPause, g.ActivePiece.Position, tt.want)
			}
		})
	}
}

func TestQuitWhilePaused(t *testing.T) {
	resize := resizableStdout(t)
	for name, quit := range map[string]any{"q": "q", "Q": "Q", "Ctrl-C": "\x03", "end of input": io.EOF} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const pause = 10*fallInterval + tickDuration/2
				resize(80, 20)
				g := newTestGame(12, 22)
				// A paused game never ends by itself, so grow the window later.
				ran := play(g, keyboard(t, pause, quit, time.Second, func() { resize(80, 30) }), io.Discard)
				time.Sleep(2 * time.Second) // let the keyboard finish
				if ran > pause+2*tickDuration {
					t.Errorf("game ran for %v, want it to end after %v", ran, pause)
				}
			})
		})
	}
}

package Objects

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// TestMain puts a pipe between the tests and stdout. Render asks stdout for the
// window size, so the tests would otherwise depend on the terminal they run in.
func TestMain(m *testing.M) {
	if os.Getenv("TERMTETRIS_TEST_CHILD") == "1" { // stdout is a pipe already
		os.Exit(m.Run())
	}
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	stdout, copied := os.Stdout, make(chan struct{})
	os.Stdout = w
	go func() {
		defer close(copied)
		io.Copy(stdout, r)
	}()
	code := m.Run()
	w.Close()
	<-copied
	os.Exit(code)
}

var single = Shape{Blocks: [][]string{{"X"}}}

// play runs the real input reader, loop and output writer against the given
// terminal and returns how long the game ran. Call it in a synctest bubble,
// where sleeping takes no real time: a game that misses its quit key then plays
// on until game over instead of hanging the test.
func play(g *Game, in io.Reader, out io.Writer) time.Duration {
	start := time.Now()
	written := make(chan struct{})
	go g.writeOutput(out, written)
	go g.readInput(in)
	g.loop()
	ran := time.Since(start)
	close(g.frames)
	<-written
	return ran
}

// keyboard returns input that stays open after the last key. Each key string is
// sent in one write, a time.Duration waits before the next one, a function is
// called, and an error such as io.EOF ends the input.
func keyboard(t *testing.T, steps ...any) io.Reader {
	r, w := io.Pipe()
	t.Cleanup(func() { r.Close() })
	go func() {
		for _, step := range steps {
			switch step := step.(type) {
			case string:
				io.WriteString(w, step)
			case time.Duration:
				time.Sleep(step)
			case func():
				step()
			case error:
				w.CloseWithError(step)
			}
		}
	}()
	return r
}

// Issue #11: a burst of input must not push out the keys at its end.
func TestBurstOfInputKeepsEveryKey(t *testing.T) {
	for _, tc := range []struct {
		name, keys string
		wantY      int
	}{
		{"q after ignored bytes", strings.Repeat("x", 1000) + "q", 0},
		{"Ctrl-C after ignored bytes", strings.Repeat("x", 1000) + "\x03", 0},
		{"19 soft drops, then q", strings.Repeat("s", 19) + "q", 19},
		{"more than the queue holds", strings.Repeat("x", 3*keyQueueSize) + "q", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newTestGame(12, 22)
				place(g, single, 5, 0)
				ran := play(g, keyboard(t, tc.keys), io.Discard)
				if g.gameOver || ran > 10*tickDuration {
					t.Fatalf("quit key was lost: game ran for %v, gameOver = %v", ran, g.gameOver)
				}
				if got := g.ActivePiece.Position.Y; got != tc.wantY {
					t.Errorf("piece is at row %d, want %d", got, tc.wantY)
				}
			})
		})
	}
}

// Issue #12: q must work while the terminal is not taking output. This runs the
// real Start with stdout already full, so the first write blocks. Until the game
// exits it reads the input after q too, which the shell would get otherwise.
func TestQuitWhileOutputIsStalled(t *testing.T) {
	t.Parallel() // only alongside tests that leave os.Stdin and os.Stdout alone
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// This write is too big for the pipe. It never finishes, and the game's
	// writes wait behind it. Once a byte arrives, it has started.
	go stdoutW.Write(make([]byte, 1<<20))
	if _, err := stdoutR.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdinR, stdoutW
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestGame(12, 22).Start()
	}()
	stdinW.WriteString(strings.Repeat("a", 20) + "q")
	inputRead := make(chan struct{})
	go func() {
		defer close(inputRead)
		// More than the pipe and the key queue hold, so the game has to read it.
		stdinW.Write(make([]byte, 1<<17))
	}()
	select {
	case <-inputRead:
	case <-time.After(exitTimeout):
		t.Error("input after q was left unread")
	}
	select {
	case <-done:
	case <-time.After(exitTimeout + 2*time.Second):
		t.Error("q did not quit while output was stalled")
	}
	stdinW.Close()
	stdoutR.Close() // unblocks anything still writing
	<-done
	os.Stdin, os.Stdout = oldIn, oldOut
}

// slowTerminal takes a fixed time to accept each write.
type slowTerminal time.Duration

func (s slowTerminal) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(s))
	return len(p), nil
}

// Issue #13: slow output must not slow down the falling piece.
func TestSlowOutputDoesNotSlowGravity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		place(g, single, 5, 0)
		// A frame takes about 140 ms at 57600 baud.
		play(g, keyboard(t, 10*fallInterval+tickDuration/2, "q"), slowTerminal(140*time.Millisecond))
		if got := g.ActivePiece.Position.Y; got != 10 {
			t.Errorf("piece fell %d rows in 10 intervals", got)
		}
	})
}

// countingTerminal counts writes and accepts them at once.
type countingTerminal int

func (c *countingTerminal) Write(p []byte) (int, error) {
	*c++
	return len(p), nil
}

// Issue #13: redrawing an unchanged screen keeps a slow terminal busy, so the
// player sees everything late.
func TestUnchangedFramesAreNotRedrawn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		place(g, single, 5, 0)
		var writes countingTerminal
		play(g, keyboard(t, 10*fallInterval+tickDuration/2, "aq"), &writes)
		// Setup and cleanup, the first frame, ten falls. The loop ends before
		// it can draw the last move.
		if writes != 13 {
			t.Errorf("game wrote %d times, want 13", writes)
		}
	})
}

// A screen that something else disturbed is redrawn even if nothing moves.
func TestUnchangedFrameIsRedrawnWhenNeeded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		g.Render()
		first := <-g.frames
		g.Render()
		if len(g.frames) != 0 {
			t.Error("unchanged frame was redrawn at once")
		}
		time.Sleep(fallInterval)
		g.Render()
		if len(g.frames) != 1 || <-g.frames != first {
			t.Error("unchanged frame was not redrawn later")
		}
		g.termHeight = 24 // stdout has no size here, so this looks like a resize
		g.Render()
		if len(g.frames) != 1 {
			t.Error("frame was not redrawn after a resize")
		}
	})
}

// Issue #13: frames that come late on a busy machine must not add up to slower
// falling, and a long pause must not make the piece plunge.
func TestGravityFollowsTheClock(t *testing.T) {
	now := time.Now()
	g := newTestGame(12, 22)
	g.lastFall = now
	place(g, single, 5, 0)
	for range 100 {
		now = now.Add(90 * time.Millisecond)
		g.applyGravity(now)
	}
	// 100 frames of 90 ms are 9 s, or 18.75 intervals.
	if got := g.ActivePiece.Position.Y; got != 18 {
		t.Errorf("piece fell %d rows in 9s, want 18", got)
	}

	place(g, single, 5, 0)
	g.lastFall = now
	now = now.Add(time.Hour)
	for range 10 {
		g.applyGravity(now)
		now = now.Add(tickDuration)
	}
	if got := g.ActivePiece.Position.Y; got != 1 {
		t.Errorf("piece fell %d rows right after a long pause, want 1", got)
	}
}

// Issue #15: bytes inside an escape sequence are not key presses, and the key
// after the sequence still works.
func TestSpecialKeysDoNothing(t *testing.T) {
	const pause = sequenceTimeout + tickDuration
	for name, seq := range map[string]string{
		"Left":                        "\x1b[D",
		"Left, application mode":      "\x1bOD",
		"Ctrl+Left":                   "\x1b[1;5D",
		"rxvt Shift+Left":             "\x1b[d",
		"rxvt Ctrl+Left":              "\x1bOd",
		"rxvt Shift+Up":               "\x1b[a",
		"rxvt Alt+Shift+Left":         "\x1b\x1b[d",
		"keypad 1, application mode":  "\x1bOq",
		"keypad 3, application mode":  "\x1bOs",
		"F1 on the Linux console":     "\x1b[[A",
		"F12 in PuTTY's VT100 mode":   "\x1bO[",
		"F14 in Contour":              "\x1b[O2Q",
		"F16 in Contour":              "\x1b[O2S",
		"focus lost":                  "\x1b[O",
		"F5":                          "\x1b[15~",
		"Alt+q":                       "\x1bq",
		"Alt+a":                       "\x1ba",
		"several sequences in a row":  "\x1b[d\x1bOq\x1bq",
		"text that is not in ASCII":   "é漢ñ",
		"Esc pressed on its own":      "\x1b",
		"Alt+[, which looks like CSI": "\x1b[",
		"rxvt Shift+Delete":           "\x1b[3$",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newTestGame(12, 22)
				place(g, single, 5, 5)
				ran := play(g, keyboard(t, seq, pause, "d", "q"), io.Discard)
				if ran < pause || ran > pause+10*tickDuration {
					t.Fatalf("game ran for %v, want it to end with q after %v", ran, pause)
				}
				if want := (Position{6, 5 + int(pause/fallInterval)}); g.ActivePiece.Position != want {
					t.Errorf("piece is at %v, want %v", g.ActivePiece.Position, want)
				}
			})
		})
	}
}

func TestKeysWorkRightAfterEscapeSequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		place(g, single, 5, 5)
		if ran := play(g, keyboard(t, "\x1b[1;5Da\x1bOqa\x1b[3$a\x1bO[d\x1b[[Ad\x1b[O2Q\x1b[O2S\x1b[Oa\x1b[3\x03"), io.Discard); ran > 10*tickDuration {
			t.Errorf("Ctrl-C inside a sequence did not quit: game ran for %v", ran)
		}
		if want := (Position{3, 5}); g.ActivePiece.Position != want {
			t.Errorf("piece is at %v, want %v", g.ActivePiece.Position, want)
		}
	})
}

// A slow connection can deliver a sequence in pieces, while q soon after the
// Esc key must still quit.
func TestEscapeSequenceTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		place(g, single, 5, 5)
		const gap = 3 * escTimeout
		ran := play(g, keyboard(t, "\x1b", escTimeout/2, "[", gap, "1;5", gap, "D", "\x1b", 2*escTimeout, "q"), io.Discard)
		if want := 2*gap + 5*escTimeout/2; g.gameOver || ran < want || ran > want+2*tickDuration {
			t.Fatalf("game ran for %v, want it to end with q after %v", ran, want)
		}
		if got := g.ActivePiece.Position.X; got != 5 {
			t.Errorf("Ctrl+Left in pieces moved the piece to column %d", got)
		}
	})
}

// Issue #17: q wins over a fall that is due in the same frame, and over the
// keys behind it.
func TestNothingHappensAfterQuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		for y := range 2 { // no room for another piece
			fillRow(g, y, RedCell)
			g.GameBoard.Brd[y][10] = EmptyCell
		}
		place(g, single, 5, 20) // on the floor, so the next fall locks it
		play(g, keyboard(t, fallInterval-tickDuration/2, "qd"), io.Discard)
		if g.gameOver || g.ActivePiece == nil {
			t.Fatal("the piece locked after q")
		}
		if want := (Position{5, 20}); g.ActivePiece.Position != want {
			t.Errorf("piece moved to %v after q, want %v", g.ActivePiece.Position, want)
		}
	})
}

// Issue #25: the game ends with its input, after the keys already read.
func TestGameEndsWhenInputEnds(t *testing.T) {
	for name, in := range map[string]io.Reader{
		"end of input": strings.NewReader("aas"),
		"read error":   io.MultiReader(strings.NewReader("aas"), iotest.ErrReader(errors.New("input/output error"))),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newTestGame(12, 22)
				place(g, single, 5, 5)
				if ran := play(g, in, io.Discard); g.gameOver || ran > 10*tickDuration {
					t.Fatalf("game kept running for %v", ran)
				}
				if want := (Position{3, 6}); g.ActivePiece.Position != want {
					t.Errorf("piece is at %v, want %v", g.ActivePiece.Position, want)
				}
			})
		})
	}
}

// The writer clears the screen first, and leaves the last frame, the score and
// a visible cursor.
func TestOutputEndsWithLastFrameAndScore(t *testing.T) {
	g := newTestGame(8, 6)
	g.Render()
	g.Score, g.gameOver = 300, true
	g.Render() // replaces the first frame, which was never written
	close(g.frames)

	var out strings.Builder
	g.writeOutput(&out, make(chan struct{}))
	want := "\033[2J\033[H\033[?25l" + syncBegin + g.DrawBuffer.String() + syncEnd +
		"\r\nGame Over!  Final score: 300\r\n\033[?25h"
	if out.String() != want {
		t.Errorf("wrote %q, want %q", out.String(), want)
	}
}

// Whatever follows the last frame starts below the board, even if the board
// reaches the last row of the window.
func TestExitOutputLandsBelowTheBoard(t *testing.T) {
	const score = "Game Over!  Final score: 0"
	for _, tt := range []struct {
		width, height int
		gameOver      bool
		want          []string // the screen's last lines, from the floor down
	}{
		{24, 23, false, []string{"$"}},
		{24, 23, true, []string{"", "Game Over!  Final score:", " 0", "$"}},
		{80, 23, true, []string{"", score, "$"}},
		{80, 24, false, []string{"$"}},
		{80, 24, true, []string{"", score, "$"}},
	} {
		g := sizedGame(0, tt.width, tt.height)
		g.gameOver = tt.gameOver
		g.renderFrame()
		g.frames <- g.DrawBuffer.String()
		close(g.frames)
		var out strings.Builder
		g.writeOutput(&out, make(chan struct{}))

		s := newScreen(tt.width, tt.height, " ")
		s.write(t, strings.NewReplacer("\033[2J", "", "\033[?25l", "", "\033[?25h", "").Replace(out.String())+"$ ")
		want := append([]string{strings.Repeat(WallCellSymbol, 12)}, tt.want...)
		if lines := s.lines(); !slices.Equal(lines[len(lines)-len(want):], want) {
			t.Errorf("%dx%d, game over %v: screen shows\n%s\nwant it to end with\n%s", tt.width, tt.height, tt.gameOver,
				strings.Join(lines, "\n"), strings.Join(want, "\n"))
		}
	}
}

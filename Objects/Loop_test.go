package Objects

import (
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"golang.org/x/term"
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
// terminal, whose screen is set up already, leaves it and returns how long the game ran. Call it in a synctest bubble,
// where sleeping takes no real time: a game that misses its quit key then plays
// on until game over instead of hanging the test.
func play(g *Game, in io.Reader, out io.Writer) time.Duration {
	g.tty.out = io.Discard
	g.tty.enter()
	g.tty.out = out
	start := time.Now()
	go g.writeOutput()
	go g.readInput(in)
	g.loop()
	ran := time.Since(start)
	close(g.frames)
	<-g.written
	g.tty.leave(closed, g.result())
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
		// Cleanup, the first frame, ten falls. The loop ends before it can
		// draw the last move.
		if writes != 12 {
			t.Errorf("game wrote %d times, want 12", writes)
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
		time.Sleep(2 * fallInterval)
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

// The screen is blank after resuming, and what was drawn meanwhile is lost.
func TestUnchangedFrameIsRedrawnAfterResuming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newTestGame(12, 22)
		var out strings.Builder
		g.tty.out = &out
		g.tty.enter()
		go g.writeOutput()
		defer close(g.frames)
		render := func() string { // what one frame puts on the terminal
			g.Render()
			synctest.Wait()
			defer out.Reset()
			return out.String()
		}
		first := strings.TrimPrefix(render(), altScreenOn+clearScreen+hideCursor)
		if !strings.HasPrefix(first, syncBegin) {
			t.Fatalf("the first frame is %q", first)
		}
		if again := render(); again != "" {
			t.Errorf("unchanged frame was redrawn: %q", again)
		}

		g.tty.leave(suspended, "")
		out.Reset()
		g.Score = 100 // a new frame, which the shell must not get
		if frame := render(); frame != "" {
			t.Errorf("drew while the shell had the terminal: %q", frame)
		}
		g.tty.enter()
		out.Reset()
		if frame := render(); !strings.Contains(frame, "Score: 100") {
			t.Errorf("drew %q after resuming, want the whole frame", frame)
		}
		if again := render(); again != "" {
			t.Errorf("unchanged frame was redrawn after the first one: %q", again)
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

// At the end the board stays until the player quits. That takes a q or the end
// of the input, and other keys do nothing.
func TestGameOverEndsWithQuitOrInput(t *testing.T) {
	for name, quit := range map[string]any{"q": "q", "Ctrl-C": "\x03", "end of input": io.EOF} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newTestGame(12, 22)
				fillRow(g, 0, RedCell)             // no room for a piece
				g.tty.saved.Store(new(term.State)) // there is a keyboard
				before, start := boardCopy(g), time.Now()
				g.spawnNext()
				if !g.gameOver {
					t.Fatal("a piece fit into a full row")
				}
				go g.readInput(keyboard(t, 10*fallInterval, "asdw", 10*fallInterval, quit))
				g.loop()
				if ran, want := time.Since(start), 20*fallInterval; ran < want || ran > want+2*tickDuration {
					t.Errorf("the final board stayed for %v, want %v", ran, want)
				}
				if !reflect.DeepEqual(g.GameBoard.Brd, before) {
					t.Error("the final board changed")
				}
			})
		})
	}
}

func TestCtrlZPassesTheEscapeFilter(t *testing.T) {
	g := newTestGame(12, 22)
	g.readInput(strings.NewReader("\x1a\x1b[1;5D\x1a\x1b[\x1a\x1b\x1a"))
	var got []byte
	for k := range g.PressedKey {
		got = append(got, k)
	}
	if string(got) != "\x1a\x1a\x1a\x1a" {
		t.Errorf("read %q, want four times Ctrl-Z", got)
	}
}

// Everything that arrives while the game ends is discarded, or the shell would
// get it. But neither a key that is held down nor endless input may keep the
// game open forever.
func TestDiscardInput(t *testing.T) {
	for _, tt := range []struct {
		name     string
		chunks   int
		chunk    string
		min, max time.Duration
	}{
		{"nothing", 0, "", inputQuiet, inputQuiet},
		{"slow paste", 400, strings.Repeat("echo pasted line\n", 10), 20*time.Second - 50*time.Millisecond, 20*time.Second + inputQuiet},
		{"slow paste of one character", 400, strings.Repeat("x", 170), 20*time.Second - 50*time.Millisecond, 20*time.Second + inputQuiet},
		{"held key", 1_000_000, "s", repeatLimit, repeatLimit + inputQuiet},
		{"held special key", 1_000_000, "\x1b[1;5A", repeatLimit, repeatLimit + inputQuiet},
		{"special key held for a second", 20, "\x1b[A", time.Second - 50*time.Millisecond, time.Second + inputQuiet},
		{"endless input", 1_000_000, "ab", discardLimit, discardLimit},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newTestGame(12, 22)
				g.tty.saved.Store(new(term.State)) // there is a keyboard
				in, paste := io.Pipe()
				go g.readInput(in)
				pasted := make(chan struct{})
				go func() {
					defer close(pasted)
					for range tt.chunks {
						if _, err := io.WriteString(paste, tt.chunk); err != nil {
							return
						}
						time.Sleep(50 * time.Millisecond)
					}
				}()
				close(g.written)
				start := time.Now()
				if !g.discardInput(g.written) {
					t.Error("the terminal counts as stalled")
				}
				if took := time.Since(start); took < tt.min || took > tt.max {
					t.Errorf("discarding took %v, want %v to %v", took, tt.min, tt.max)
				}
				in.Close()
				<-pasted
			})
		})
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

// The game switches to its own screen first, draws the last frame, and leaves
// the score and a visible cursor on the shell's screen.
func TestOutputEndsWithLastFrameAndScore(t *testing.T) {
	g := newTestGame(8, 6)
	var out strings.Builder
	g.tty.out = &out
	g.tty.enter()
	g.Render()
	g.Score, g.gameOver = 300, true
	g.Render() // replaces the first frame, which was never written
	close(g.frames)
	g.writeOutput()
	g.tty.leave(closed, g.result())

	side := WallCellSymbol + strings.Repeat(EmptyCellSymbol, 6) + WallCellSymbol + "\n"
	want := altScreenOn + "\033[2J\033[H\033[?25l" + syncBegin + g.DrawBuffer.String() + syncEnd +
		syncEnd + wrapOn + "\033[?25h" + "\r\033[K" + altScreenOff +
		strings.Repeat(side, 5) + strings.Repeat(WallCellSymbol, 8) + "\n" + // nobody can press q here
		"Game Over!  Final score: 300\n"
	if out.String() != want {
		t.Errorf("wrote %q, want %q", out.String(), want)
	}
}

// The score and the prompt follow what was on the shell's screen before the
// game, even on the same line, whatever size the window has and whatever the
// last frame showed.
func TestExitOutputLandsOnTheShellsScreen(t *testing.T) {
	for _, size := range [][2]int{{80, 30}, {80, 24}, {80, 23}, {24, 23}, {80, 20}, {24, 5}} {
		width, height := size[0], size[1]
		for _, gameOver := range []bool{false, true} {
			g := sizedGame(0, width, height)
			var out strings.Builder
			g.tty.out = &out
			g.tty.enter()
			g.gameOver = gameOver
			g.renderFrame()
			g.frames <- g.DrawBuffer.String()
			close(g.frames)
			g.writeOutput()
			g.gameOver = false // so that the board isn't printed, as if q was pressed
			g.tty.leave(closed, g.result())

			for start, line := range map[string]string{"": "Final score: 0", "BEFORE": "BEFOREFinal score: 0"} {
				s := newScreen(width, height, " ")
				s.write(t, "$ ls\r\nmain.go\r\n$ ./tt\r\n"+start+out.String()+"$ ")
				want := []string{"$ ls", "main.go", "$ ./tt", line, "$"}
				if lines := s.lines(); !slices.Equal(lines[:len(want)], want) || s.scrolled != 0 {
					t.Errorf("%dx%d, game over %v: screen scrolled %d rows and shows\n%s\nwant it to start with\n%s", width, height, gameOver,
						s.scrolled, strings.Join(lines, "\n"), strings.Join(want, "\n"))
				}
			}

			// Without an alternate screen the score is on a line of its own,
			// below the frame or on its last line.
			s := newScreen(width, height, " ")
			s.write(t, strings.NewReplacer(altScreenOn, "", altScreenOff, "").Replace(out.String())+"$ ")
			if lines := s.lines(); !slices.Contains(lines, "Final score: 0") || !slices.Contains(lines, "$") {
				t.Errorf("%dx%d, game over %v, no alternate screen: screen shows\n%s", width, height, gameOver, strings.Join(lines, "\n"))
			}
		}
	}
}

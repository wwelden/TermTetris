package Objects

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Issue #21: small windows hid part of the game, and every frame scrolled.

func sizedGame(score, width, height int) *Game {
	g := newTestGame(12, 22)
	g.Score, g.termWidth, g.termHeight = score, width, height
	return g
}

func (g *Game) drawOn(t *testing.T, s *screen) []string {
	t.Helper()
	g.renderFrame()
	s.write(t, g.DrawBuffer.String())
	return s.lines()
}

func boardLines() []string {
	lines := make([]string, 22)
	for i := range lines {
		lines[i] = WallCellSymbol + strings.Repeat(" ", 20) + WallCellSymbol
	}
	lines[21] = strings.Repeat(WallCellSymbol, 12)
	return lines
}

func TestFrameFitsTheWindowAtAnySize(t *testing.T) {
	for _, score := range []int{0, 98700} {
		for width := 1; width <= 80; width++ {
			for height := 1; height <= 26; height++ {
				g := sizedGame(score, width, height)
				s := newScreen(width, height, "x")
				lines := g.drawOn(t, s)

				if s.noWrap {
					t.Fatalf("%dx%d: automatic wrapping was left off", width, height)
				}
				if strings.Contains(strings.Join(lines, ""), "xx") {
					t.Fatalf("%dx%d: old text is still on screen:\n%s", width, height, strings.Join(lines, "\n"))
				}
				if width >= 24 && height >= 23 {
					if !strings.Contains(lines[0], "Score: ") || !slices.Equal(lines[1:23], boardLines()) {
						t.Fatalf("%dx%d: part of the game is missing:\n%s", width, height, strings.Join(lines, "\n"))
					}
				} else if !strings.HasPrefix("Windowtoosmall:need24x23", firstChars(lines, 24)) {
					t.Fatalf("%dx%d: no message:\n%s", width, height, strings.Join(lines, "\n"))
				}

				s.erased = 0
				if again := g.drawOn(t, s); !slices.Equal(again, lines) || s.erased != 0 {
					t.Fatalf("%dx%d: redrawing changed the screen or erased %d visible characters", width, height, s.erased)
				}
				if s.scrolled != 0 {
					t.Fatalf("%dx%d, score %d: two frames scrolled %d rows", width, height, score, s.scrolled)
				}
			}
		}
	}
}

// firstChars returns up to n characters of the lines, without spaces.
func firstChars(lines []string, n int) string {
	text := strings.ReplaceAll(strings.Join(lines, ""), " ", "")
	return text[:min(n, len(text))]
}

// The window can shrink after its size was read.
func TestFrameForALargerWindowDoesNotScroll(t *testing.T) {
	for _, drawn := range [][2]int{{80, 30}, {67, 23}, {24, 23}, {80, 20}} {
		for width := 1; width <= drawn[0]; width++ {
			for height := 1; height <= drawn[1]; height++ {
				s := newScreen(width, height, " ")
				sizedGame(0, drawn[0], drawn[1]).drawOn(t, s)
				if s.scrolled != 0 {
					t.Fatalf("a %dx%d frame scrolled a %dx%d window by %d rows", drawn[0], drawn[1], width, height, s.scrolled)
				}
			}
		}
	}
}

func TestHeaderAndMessageFitTheWindow(t *testing.T) {
	const keys = "   (a/d move, s soft-drop, w rotate, q quit)"
	for _, tt := range []struct {
		score, width, height int
		want                 []string // the first lines on screen
	}{
		{0, 80, 24, []string{"TermTetris  —  Score: 0" + keys}},
		{0, 67, 23, []string{"TermTetris  —  Score: 0" + keys}},
		{1200, 69, 23, []string{"Score: 1200" + keys}},
		{0, 66, 23, []string{"Score: 0" + keys}},
		{0, 52, 23, []string{"Score: 0" + keys}},
		{0, 51, 23, []string{"Score: 0   (a/d/s/w, q quit)"}},
		{0, 28, 23, []string{"Score: 0   (a/d/s/w, q quit)"}},
		{0, 27, 23, []string{"Score: 0"}},
		{98700, 24, 23, []string{"Score: 98700"}},
		{0, 80, 22, []string{"Window too small: need 24x23, have 80x22. Paused, q quits.", ""}},
		{0, 23, 40, []string{"Window too small: need", "24x23, have 23x40.", "Paused, q quits.", ""}},
		{0, 10, 2, []string{"Window too", "small:"}},
	} {
		lines := sizedGame(tt.score, tt.width, tt.height).drawOn(t, newScreen(tt.width, tt.height, "x"))
		if got := lines[:len(tt.want)]; !slices.Equal(got, tt.want) {
			t.Errorf("%dx%d, score %d: screen starts with %q, want %q", tt.width, tt.height, tt.score, got, tt.want)
		}
	}
}

func TestGamePausesWhileTheWindowIsTooSmall(t *testing.T) {
	for _, tt := range []struct {
		width, height int
		paused        bool
	}{
		{80, 22, true}, {23, 40, true}, {1, 1, true},
		{24, 23, false}, {80, 24, false},
		{0, 0, false}, // size unknown
	} {
		g := sizedGame(0, tt.width, tt.height)
		g.isRunning = true
		place(g, Shape2, 5, 3)
		piece, board := *g.ActivePiece, boardCopy(g)
		press(g, "aws")
		g.gravityStep()
		if moved := !reflect.DeepEqual(*g.ActivePiece, piece); moved == tt.paused {
			t.Errorf("%dx%d: piece moved = %v, want %v", tt.width, tt.height, moved, !tt.paused)
		}

		if tt.paused {
			// A piece that has landed must not lock either.
			g.termWidth, g.termHeight = 80, 24
			for g.tryMove(0, 1) {
			}
			g.termWidth, g.termHeight = tt.width, tt.height
			landed := g.ActivePiece
			g.gravityStep()
			if g.ActivePiece != landed || !reflect.DeepEqual(g.GameBoard.Brd, board) {
				t.Errorf("%dx%d: piece locked while paused", tt.width, tt.height)
			}

			g.termWidth, g.termHeight = 24, 23
			g.gravityStep()
			if g.ActivePiece == landed {
				t.Errorf("%dx%d: game did not continue in a big enough window", tt.width, tt.height)
			}
		}

		g.termWidth, g.termHeight = tt.width, tt.height
		press(g, "q")
		if g.isRunning {
			t.Errorf("%dx%d: q did not quit", tt.width, tt.height)
		}
	}
}

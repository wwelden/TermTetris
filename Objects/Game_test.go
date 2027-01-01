package Objects

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func newTestGame(w, h int) *Game {
	g := &Game{
		isRunning:  true,
		DrawBuffer: new(bytes.Buffer),
		GameBoard:  &Board{Width: w, Height: h},
		PressedKey: make(chan byte, keyQueueSize),
		frames:     make(chan string, 1),
		written:    make(chan struct{}),
	}
	g.FillBoard(w, h)
	return g
}

func fillRow(g *Game, y int, cell byte) {
	for x := 1; x < g.GameBoard.Width-1; x++ {
		g.GameBoard.Brd[y][x] = cell
	}
}

func TestRowFullDetection(t *testing.T) {
	g := newTestGame(8, 6)
	if g.rowFull(2) {
		t.Fatal("empty row reported full")
	}
	fillRow(g, 2, RedCell)
	if !g.rowFull(2) {
		t.Fatal("filled row not detected")
	}
	g.GameBoard.Brd[2][3] = EmptyCell
	if g.rowFull(2) {
		t.Fatal("row with gap reported full")
	}
}

func TestClearSingleRow(t *testing.T) {
	g := newTestGame(8, 6)
	g.GameBoard.Brd[1][2] = BlueCell
	fillRow(g, 3, RedCell)

	cleared := g.clearCompletedRows()
	if cleared != 1 {
		t.Fatalf("cleared = %d, want 1", cleared)
	}
	// Block previously at (2,1) should now be at (2,2) after the shift.
	if g.GameBoard.Brd[2][2] != BlueCell {
		t.Errorf("expected BlueCell to shift down to row 2, got %d", g.GameBoard.Brd[2][2])
	}
	if g.GameBoard.Brd[1][2] != EmptyCell {
		t.Errorf("expected row 1 to be empty after shift, got %d", g.GameBoard.Brd[1][2])
	}
	// Walls preserved on row 0.
	if g.GameBoard.Brd[0][0] != WallCell || g.GameBoard.Brd[0][g.GameBoard.Width-1] != WallCell {
		t.Errorf("walls not preserved on top row")
	}
}

func TestClearMultipleRows(t *testing.T) {
	g := newTestGame(8, 8)
	fillRow(g, 4, RedCell)
	fillRow(g, 5, GreenCell)
	fillRow(g, 6, BlueCell)

	cleared := g.clearCompletedRows()
	if cleared != 3 {
		t.Fatalf("cleared = %d, want 3", cleared)
	}
	// Bottom playable row (height-2 = 6) should now be empty.
	for x := 1; x < g.GameBoard.Width-1; x++ {
		if g.GameBoard.Brd[6][x] != EmptyCell {
			t.Errorf("row 6 col %d = %d, want EmptyCell", x, g.GameBoard.Brd[6][x])
		}
	}
}

func TestScoreFor(t *testing.T) {
	cases := map[int]int{0: 0, 1: 100, 2: 300, 3: 500, 4: 800, 5: 800}
	for n, want := range cases {
		if got := scoreFor(n); got != want {
			t.Errorf("scoreFor(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestFitsBounds(t *testing.T) {
	g := newTestGame(8, 6)
	shp := Shape{Blocks: [][]string{{"X", "X"}}}
	if !g.fits(shp, Position{X: 1, Y: 0}) {
		t.Errorf("piece should fit at (1,0)")
	}
	if g.fits(shp, Position{X: 0, Y: 0}) {
		t.Errorf("piece overlapping left wall should not fit")
	}
	if g.fits(shp, Position{X: g.GameBoard.Width - 2, Y: 0}) {
		t.Errorf("piece overlapping right wall should not fit")
	}
	if g.fits(shp, Position{X: 1, Y: g.GameBoard.Height - 1}) {
		t.Errorf("piece on bottom wall row should not fit")
	}
}

func TestFitsOverlap(t *testing.T) {
	g := newTestGame(8, 6)
	g.GameBoard.Brd[2][3] = RedCell
	shp := Shape{Blocks: [][]string{{"X"}}}
	if g.fits(shp, Position{X: 3, Y: 2}) {
		t.Errorf("piece overlapping existing block should not fit")
	}
	if !g.fits(shp, Position{X: 4, Y: 2}) {
		t.Errorf("piece in empty cell should fit")
	}
}

func TestGravityLocksAndSpawns(t *testing.T) {
	g := newTestGame(8, 6)
	g.ActivePiece = &Piece{
		Position: Position{X: 3, Y: g.GameBoard.Height - 3}, // one above bottom wall
		shp:      Shape{Blocks: [][]string{{"X"}}},
		color:    Color{Red},
	}
	g.gravityStep()
	// Should have fallen one row and not yet locked.
	if g.ActivePiece == nil {
		t.Fatal("active piece should not have locked yet")
	}
	if g.ActivePiece.Position.Y != g.GameBoard.Height-2 {
		t.Errorf("piece Y = %d, want %d", g.ActivePiece.Position.Y, g.GameBoard.Height-2)
	}
	// Next step should lock and spawn a new piece.
	g.gravityStep()
	if g.GameBoard.Brd[g.GameBoard.Height-2][3] != RedCell {
		t.Errorf("piece should have locked at (3, h-2), got %d", g.GameBoard.Brd[g.GameBoard.Height-2][3])
	}
	if g.ActivePiece == nil {
		t.Errorf("a new piece should have spawned after lock")
	}
}

func TestPositionMoves(t *testing.T) {
	p := Position{X: 5, Y: 5}
	p.Fall()
	if p.Y != 6 {
		t.Errorf("Fall: Y = %d, want 6", p.Y)
	}
	p.MoveLeft()
	if p.X != 4 {
		t.Errorf("MoveLeft: X = %d, want 4", p.X)
	}
	p.MoveRight()
	if p.X != 5 {
		t.Errorf("MoveRight: X = %d, want 5", p.X)
	}
	p.MoveUp()
	if p.Y != 5 {
		t.Errorf("MoveUp: Y = %d, want 5", p.Y)
	}
}

func TestRenderFrameRedrawsWithoutClearingTheScreen(t *testing.T) {
	g := newTestGame(8, 6)
	g.renderFrame()

	frame := g.DrawBuffer.String()
	if !strings.HasPrefix(frame, "\033[H") {
		t.Fatalf("frame should return the cursor to the home position, got %q", frame[:min(len(frame), 16)])
	}
	if strings.Contains(frame, "\033[2J") {
		t.Fatal("frame should not clear the whole screen")
	}
	if got, want := strings.Count(frame, "\033[K\r\n"), g.GameBoard.Height+1; got != want {
		t.Fatalf("frame clears %d line endings, want %d", got, want)
	}
}

func TestRenderFrameErasesBelowTheBoard(t *testing.T) {
	g := newTestGame(8, 6)
	g.renderFrame()

	if frame := g.DrawBuffer.String(); !strings.HasSuffix(frame, "\r\n\033[J") {
		t.Fatalf("frame should erase everything below the board, got ending %q", frame[max(0, len(frame)-16):])
	}
}

func TestRenderQueuesOneSynchronizedFrame(t *testing.T) {
	g := newTestGame(8, 6)
	g.Render()
	if got, want := <-g.frames, "\033[?2026h"+g.DrawBuffer.String()+"\033[?2026l"; got != want {
		t.Fatalf("Render queued %q, want %q", got, want)
	}
}

// screen models a terminal that, like Vim's and Neovim's, keeps the cursor on
// the last column after filling it and erases that column on ESC[K.
type screen struct {
	width     int
	cells     [][]string
	row, col  int
	wrap      bool // the last column was just filled; the next character wraps
	noWrap    bool // automatic wrapping is off
	wrapsWide bool // two-column symbols wrap even then, as in Vim and Neovim
	erased    int  // visible characters erased so far
	scrolled  int  // rows scrolled off the top so far

	shell *screen // what the alternate screen hides while it is on
}

func newScreen(width, height int, fill string) *screen {
	s := &screen{width: width, cells: make([][]string, height)}
	for i := range s.cells {
		s.cells[i] = slices.Repeat([]string{fill}, width)
	}
	return s
}

func (s *screen) erase(row, from int) {
	if s.cells[row][from] == "" { // half a symbol cannot stay
		from--
	}
	for i := from; i < s.width; i++ {
		if s.cells[row][i] != " " {
			s.erased++
		}
		s.cells[row][i] = " "
	}
}

// newRow moves to the start of the next row and scrolls if there is none.
func (s *screen) newRow() {
	s.row, s.col, s.wrap = s.row+1, 0, false
	if s.row == len(s.cells) {
		s.cells = append(s.cells[1:], slices.Repeat([]string{" "}, s.width))
		s.row--
		s.scrolled++
	}
}

func (s *screen) put(r rune) {
	w := 1
	if r >= 0x2B1B { // the board's square symbols
		w = 2
	}
	if w > s.width || s.noWrap && !(s.wrapsWide && w == 2) && s.col+w > s.width {
		return // no room for it
	}
	if s.wrap || s.col+w > s.width {
		s.newRow()
	}
	s.cells[s.row][s.col] = string(r)
	if w == 2 {
		s.cells[s.row][s.col+1] = "" // right half
	}
	s.col += w
	if s.col == s.width {
		s.col, s.wrap = s.width-1, !s.noWrap
	}
}

const gameOverRow = "\033[24;1H" // below a board of 22 rows and the header

func (s *screen) write(t *testing.T, out string) {
	t.Helper()
	for out != "" {
		if rest, ok := strings.CutPrefix(out, "\033[H"); ok {
			s.row, s.col, s.wrap, out = 0, 0, false, rest
		} else if rest, ok := strings.CutPrefix(out, "\033[K"); ok {
			s.erase(s.row, s.col)
			out = rest
		} else if rest, ok := strings.CutPrefix(out, "\033[J"); ok {
			s.erase(s.row, s.col)
			for row := s.row + 1; row < len(s.cells); row++ {
				s.erase(row, 0)
			}
			out = rest
		} else if rest, ok := strings.CutPrefix(out, altScreenOn); ok {
			shell := *s
			s.shell, s.cells, out = &shell, newScreen(s.width, len(s.cells), " ").cells, rest
		} else if rest, ok := strings.CutPrefix(out, altScreenOff); ok {
			scrolled := s.scrolled
			*s, out = *s.shell, rest
			s.scrolled = scrolled
		} else if rest, ok := strings.CutPrefix(out, clearScreen); ok {
			s.cells, out = newScreen(s.width, len(s.cells), " ").cells, rest
			s.row, s.col, s.wrap = 0, 0, false
		} else if rest, ok := strings.CutPrefix(out, hideCursor); ok {
			out = rest
		} else if rest, ok := strings.CutPrefix(out, showCursor); ok {
			out = rest
		} else if rest, ok := strings.CutPrefix(out, syncBegin); ok {
			out = rest
		} else if rest, ok := strings.CutPrefix(out, syncEnd); ok {
			out = rest
		} else if rest, ok := strings.CutPrefix(out, gameOverRow); ok {
			s.row, s.col, s.wrap, out = min(23, len(s.cells)-1), 0, false, rest
		} else if rest, ok := strings.CutPrefix(out, "\r\n"); ok {
			s.newRow()
			out = rest
		} else if rest, ok := strings.CutPrefix(out, "\n"); ok { // the shell's settings add the \r
			s.newRow()
			out = rest
		} else if rest, ok := strings.CutPrefix(out, "\r\033[B"); ok {
			s.row, s.col, s.wrap, out = min(s.row+1, len(s.cells)-1), 0, false, rest
		} else if rest, ok := strings.CutPrefix(out, "\r"); ok {
			s.col, s.wrap, out = 0, false, rest
		} else if rest, ok := strings.CutPrefix(out, "\033[C"); ok {
			s.col, s.wrap, out = min(s.col+1, s.width-1), false, rest
		} else if rest, ok := strings.CutPrefix(out, "\b"); ok {
			s.col, s.wrap, out = max(s.col-1, 0), false, rest
		} else if rest, ok := strings.CutPrefix(out, "\033[?7l"); ok {
			s.noWrap, out = true, rest
		} else if rest, ok := strings.CutPrefix(out, "\033[?7h"); ok {
			s.noWrap, out = false, rest
		} else if out[0] < ' ' {
			t.Fatalf("screen does not model %q", out[:min(len(out), 8)])
		} else {
			r, size := utf8.DecodeRuneInString(out)
			s.put(r)
			out = out[size:]
		}
	}
}

func (s *screen) lines() []string {
	lines := make([]string, len(s.cells))
	for i, row := range s.cells {
		lines[i] = strings.TrimRight(strings.Join(row, ""), " ")
	}
	return lines
}

func TestRenderFrameKeepsLinesThatFitTheTerminalExactly(t *testing.T) {
	const wall = WallCellSymbol
	side := wall + strings.Repeat(" ", 20) + wall
	tests := []struct {
		name         string
		width, score int
		row          int
		want         string
	}{
		{"side walls", 24, 0, 3, side},
		{"floor", 24, 0, 24, strings.Repeat(wall, 12)},
		{"header", 67, 0, 0, "TermTetris  —  Score: 0   (a/d move, s soft-drop, w rotate, q quit)"},
		{"header with a longer score", 70, 1200, 0, "TermTetris  —  Score: 1200   (a/d move, s soft-drop, w rotate, q quit)"},
		{"header wrapped onto two full rows", 35, 1200, 1, "ove, s soft-drop, w rotate, q quit)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGame(12, 22)
			g.Score, g.termWidth = tt.score, tt.width
			g.renderFrame()

			s := newScreen(tt.width, 60, " ")
			s.write(t, g.DrawBuffer.String())
			if got := s.lines()[tt.row]; got != tt.want {
				t.Errorf("row %d shows %q, want %q", tt.row, got, tt.want)
			}
		})
	}
}

func TestRenderFrameErasesOnlyLeftoversAtAnyWidth(t *testing.T) {
	for _, score := range []int{0, 100, 1200, 98700} {
		for width := 24; width <= 80; width++ {
			g := newTestGame(12, 22)
			g.Score, g.termWidth = score, width
			g.renderFrame()
			frame := g.DrawBuffer.String()

			want := newScreen(width, 60, " ")
			want.write(t, strings.ReplaceAll(frame, "\033[K", ""))

			got := newScreen(width, 60, "x")
			got.write(t, frame)
			if !slices.Equal(got.lines(), want.lines()) {
				t.Errorf("width %d, score %d: screen shows\n%s\nwant\n%s", width, score,
					strings.Join(got.lines(), "\n"), strings.Join(want.lines(), "\n"))
			}

			got.erased = 0
			got.write(t, frame)
			if got.erased != 0 {
				t.Errorf("width %d, score %d: redrawing erased %d visible characters", width, score, got.erased)
			}
		}
	}
}

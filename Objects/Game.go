package Objects

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

type Game struct {
	isRunning   bool
	gameOver    bool
	GameBoard   *Board
	DrawBuffer  *bytes.Buffer
	ActivePiece *Piece
	PressedKey  chan byte
	Score       int

	fallEvery  int
	tickCount  int
	prevTermSt *term.State
	termWidth  int  // columns, 0 if unknown
	termHeight int  // rows, 0 if unknown
	onLastRow  bool // the last frame left the cursor on the window's last row
}

const (
	EmptyCell        = 0
	WallCell         = 2
	RedCell          = 3
	GreenCell        = 4
	YellowCell       = 5
	BlueCell         = 6
	PurpleCell       = 7
	OrangeCell       = 8
	BrownCell        = 9
	EmptyCellSymbol  = "  "
	WallCellSymbol   = "⬜"
	RedCellSymbol    = "🟥"
	GreenCellSymbol  = "🟩"
	YellowCellSymbol = "🟨"
	BlueCellSymbol   = "🟦"
	PurpleCellSymbol = "🟪"
	OrangeCellSymbol = "🟧"
	BrownCellSymbol  = "🟫"
	ActiveSymbol     = "🔳"

	tickDuration = 16 * time.Millisecond
	fallInterval = 30 // ticks per gravity step (~480ms)

	// Synchronized output (DEC mode 2026): the terminal shows everything
	// between these at once. Terminals without it ignore them.
	syncBegin = "\033[?2026h"
	syncEnd   = "\033[?2026l"

	// The window can shrink before the game hears about it. With these, a frame
	// that no longer fits is cut off at the edges instead of scrolling: nothing
	// wraps, and the cursor stops at the last row where a newline would scroll.
	wrapOff  = "\033[?7l"
	wrapOn   = "\033[?7h"
	nextLine = "\r\033[B"

	// Vim's and Neovim's terminals wrap a two-column symbol that starts in the
	// last column even with wrapping off. Moving right and back first leaves the
	// cursor where it was, but never in the last column.
	avoidLastColumn = "\033[C\b"
)

func (g *Game) FillBoard(width, height int) {
	g.GameBoard.Brd = make([][]byte, height)
	for i := range g.GameBoard.Brd {
		g.GameBoard.Brd[i] = make([]byte, width)
		for j := range g.GameBoard.Brd[i] {
			if i == height-1 || j == 0 || j == width-1 {
				g.GameBoard.Brd[i][j] = WallCell
			} else {
				g.GameBoard.Brd[i][j] = EmptyCell
			}
		}
	}
}

func (g *Game) symbolFor(cell byte) string {
	switch cell {
	case EmptyCell:
		return EmptyCellSymbol
	case WallCell:
		return WallCellSymbol
	case RedCell:
		return RedCellSymbol
	case GreenCell:
		return GreenCellSymbol
	case YellowCell:
		return YellowCellSymbol
	case BlueCell:
		return BlueCellSymbol
	case PurpleCell:
		return PurpleCellSymbol
	case OrangeCell:
		return OrangeCellSymbol
	case BrownCell:
		return BrownCellSymbol
	default:
		return EmptyCellSymbol
	}
}

func (g *Game) Render() {
	// Read every frame, so a resize is picked up by the next one.
	g.termWidth, g.termHeight, _ = term.GetSize(int(os.Stdout.Fd()))
	g.renderFrame()
	_, _ = os.Stdout.WriteString(syncBegin + g.DrawBuffer.String() + syncEnd)
}

func (g *Game) sizeKnown() bool {
	return g.termWidth > 0 && g.termHeight > 0
}

// minSize is the smallest window that shows the whole game: the board, whose
// symbols are two columns wide, under a one-line header.
func (g *Game) minSize() (width, height int) {
	return 2 * g.GameBoard.Width, g.GameBoard.Height + 1
}

// paused reports whether the window is too small to show the game. Pieces do
// not move while it is. A window of unknown size never pauses the game.
func (g *Game) paused() bool {
	width, height := g.minSize()
	return g.sizeKnown() && (g.termWidth < width || g.termHeight < height)
}

// eraseRest erases what is left of a line after its text, which is width
// columns wide. Text that ends exactly at the right margin leaves nothing to
// erase, and the cursor can still be on its last character, which ESC[K would
// erase.
func (g *Game) eraseRest(width int) {
	if g.termWidth <= 0 || width%g.termWidth != 0 {
		g.DrawBuffer.WriteString("\033[K")
	}
}

// endLine erases the rest of a line and moves to the next one.
func (g *Game) endLine(width int) {
	g.eraseRest(width)
	if g.sizeKnown() {
		g.DrawBuffer.WriteString(nextLine)
	} else {
		g.DrawBuffer.WriteString("\r\n")
	}
}

// endFrame ends the last line of a frame of the given number of rows and
// erases anything a resize or a wrapped header left below it. A frame as tall
// as the window has nothing below it, so the cursor stays on its last line.
func (g *Game) endFrame(width, rows int) {
	g.onLastRow = g.sizeKnown() && rows >= g.termHeight
	if g.onLastRow {
		g.eraseRest(width)
	} else {
		g.endLine(width)
		g.DrawBuffer.WriteString("\033[J")
	}
	if g.sizeKnown() {
		g.DrawBuffer.WriteString(wrapOn)
	}
}

// header returns the longest header that fits the window on one line.
func (g *Game) header() string {
	const title, keys = "TermTetris  —  ", "   (a/d move, s soft-drop, w rotate, q quit)"
	score := fmt.Sprintf("Score: %d", g.Score)
	for _, h := range []string{title + score + keys, score + keys, score + "   (a/d/s/w, q quit)"} {
		if !g.sizeKnown() || utf8.RuneCountInString(h) <= g.termWidth {
			return h
		}
	}
	return score
}

// renderTooSmall draws the longest message that fits the window while the game
// is paused. If even the needed size does not fit, it is cut off.
func (g *Game) renderTooSmall() {
	width, height := g.minSize()
	size := fmt.Sprintf("%dx%d", width, height)
	have := fmt.Sprintf(", have %dx%d. Paused, q quits.", g.termWidth, g.termHeight)
	var lines []string
	for _, msg := range []string{"Window too small: need " + size + have, "Window too small: need " + size, "Need " + size, size} {
		if lines = wrapText(msg, g.termWidth); len(lines) <= g.termHeight {
			break
		}
	}
	lines = lines[:min(len(lines), g.termHeight)]
	last := len(lines) - 1
	for _, line := range lines[:last] {
		g.DrawBuffer.WriteString(line)
		g.endLine(len(line))
	}
	g.DrawBuffer.WriteString(lines[last])
	g.endFrame(len(lines[last]), len(lines))
}

// wrapText splits ASCII text into lines of at most width characters, between
// words where it can.
func wrapText(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" {
			if len(line)+1+len(word) <= width {
				line += " " + word
				continue
			}
			lines = append(lines, line)
		}
		for len(word) > width {
			lines = append(lines, word[:width])
			word = word[width:]
		}
		line = word
	}
	return append(lines, line)
}

func (g *Game) renderFrame() {
	g.DrawBuffer.Reset()
	g.DrawBuffer.WriteString("\033[H")
	if g.sizeKnown() {
		g.DrawBuffer.WriteString(wrapOff)
	}
	if g.paused() {
		g.renderTooSmall()
		return
	}
	header := g.header()
	g.DrawBuffer.WriteString(header)
	g.endLine(utf8.RuneCountInString(header))

	overlay := make(map[Position]bool)
	if g.ActivePiece != nil {
		for _, c := range g.ActivePiece.Cells() {
			overlay[c] = true
		}
	}
	pieceSym := ActiveSymbol
	if g.ActivePiece != nil {
		pieceSym = g.symbolFor(GetColorCell(g.ActivePiece.Color()))
	}
	for y, row := range g.GameBoard.Brd {
		for x, cell := range row {
			sym := g.symbolFor(cell)
			if overlay[Position{X: x, Y: y}] {
				sym = pieceSym
			}
			if g.sizeKnown() && sym != EmptyCellSymbol {
				g.DrawBuffer.WriteString(avoidLastColumn)
			}
			g.DrawBuffer.WriteString(sym)
		}
		width := 2 * len(row) // every symbol is two columns wide
		if y < len(g.GameBoard.Brd)-1 {
			g.endLine(width)
		} else {
			g.endFrame(width, y+2) // the board and the header
		}
	}
}

func (g *Game) Start() {
	g.Score = 0
	g.isRunning = true
	g.fallEvery = fallInterval
	g.PressedKey = make(chan byte, 16)
	if g.GameBoard.Width < 8 {
		g.GameBoard.Width = 8
	}
	if g.GameBoard.Height < 6 {
		g.GameBoard.Height = 6
	}
	g.FillBoard(g.GameBoard.Width, g.GameBoard.Height)

	if err := g.enterRawMode(); err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not enter raw mode:", err)
	}
	defer g.restoreTerminal()
	defer fmt.Print("\033[?25h")
	fmt.Print("\033[2J\033[H\033[?25l")

	go g.readInput()

	g.spawnNext()
	g.loop()

	g.Render()
	if g.onLastRow {
		fmt.Print("\r\n") // keep what follows off the frame's last line
	}
	if g.gameOver {
		fmt.Printf("\r\nGame Over!  Final score: %d\r\n", g.Score)
	}
}

func (g *Game) Stop() {
	g.isRunning = false
}

func (g *Game) enterRawMode() error {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil
	}
	st, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	g.prevTermSt = st
	return nil
}

func (g *Game) restoreTerminal() {
	if g.prevTermSt == nil {
		return
	}
	_ = term.Restore(int(os.Stdin.Fd()), g.prevTermSt)
}

func (g *Game) readInput() {
	buf := make([]byte, 1)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			return
		}
		select {
		case g.PressedKey <- buf[0]:
		default:
		}
	}
}

func (g *Game) handleInput() {
	for {
		select {
		case k := <-g.PressedKey:
			g.applyKey(k)
		default:
			return
		}
	}
}

func (g *Game) applyKey(k byte) {
	switch k {
	case 'q', 3: // q or Ctrl-C
		g.Stop()
	case 'a':
		g.tryMove(-1, 0)
	case 'd':
		g.tryMove(1, 0)
	case 's':
		g.softDrop()
	case 'w':
		g.tryRotate()
	}
}

func (g *Game) tryMove(dx, dy int) bool {
	if g.ActivePiece == nil || g.paused() {
		return false
	}
	newPos := Position{X: g.ActivePiece.Position.X + dx, Y: g.ActivePiece.Position.Y + dy}
	if !g.fits(g.ActivePiece.Shape(), newPos) {
		return false
	}
	g.ActivePiece.Position = newPos
	return true
}

func (g *Game) softDrop() {
	if g.tryMove(0, 1) {
		g.tickCount = 0
	}
}

func (g *Game) tryRotate() {
	if g.ActivePiece == nil || g.paused() {
		return
	}
	rotated := g.ActivePiece.Shape().Rotate()
	oldWidth, newWidth := g.ActivePiece.Width(), len(rotated.Blocks[0])
	for _, dx := range []int{0, -1, 1, -2, 2, -3, 3} {
		// Only kick to where the piece still overlaps its old columns. It can
		// then reach away from a wall, but not hop to the far side of a stack.
		if dx <= -newWidth || dx >= oldWidth {
			continue
		}
		newPos := Position{X: g.ActivePiece.Position.X + dx, Y: g.ActivePiece.Position.Y}
		if g.fits(rotated, newPos) {
			g.ActivePiece.SetShape(rotated)
			g.ActivePiece.Position = newPos
			return
		}
	}
}

func (g *Game) fits(shp Shape, pos Position) bool {
	for i, row := range shp.Blocks {
		for j, cell := range row {
			if cell == " " {
				continue
			}
			p := Position{X: pos.X + j, Y: pos.Y + i}
			if !g.GameBoard.InBounds(p) {
				return false
			}
			if g.GameBoard.Get(p) != EmptyCell {
				return false
			}
		}
	}
	return true
}

func (g *Game) lockPiece() {
	color := GetColorCell(g.ActivePiece.Color())
	for _, c := range g.ActivePiece.Cells() {
		g.GameBoard.Set(c, color)
	}
	g.ActivePiece = nil
}

func GetColorCell(color Color) byte {
	switch color.color {
	case Red:
		return RedCell
	case Green:
		return GreenCell
	case Yellow:
		return YellowCell
	case Blue:
		return BlueCell
	case Purple:
		return PurpleCell
	case Orange:
		return OrangeCell
	case Brown:
		return BrownCell
	default:
		return RedCell
	}
}

func (g *Game) spawnNext() {
	shp := AllShapes[rand.Intn(len(AllShapes))]
	col := AllColors[rand.Intn(len(AllColors))]
	pieceWidth := 0
	if len(shp.Blocks) > 0 {
		pieceWidth = len(shp.Blocks[0])
	}
	maxX := g.GameBoard.Width - 1 - pieceWidth
	if maxX < 1 {
		maxX = 1
	}
	startX := 1 + rand.Intn(maxX)
	pos := Position{X: startX, Y: 0}
	if !g.fits(shp, pos) {
		g.gameOver = true
		g.Stop()
		return
	}
	g.ActivePiece = &Piece{Position: pos, shp: shp, color: col}
}

func (g *Game) gravityStep() {
	if g.ActivePiece == nil || g.paused() {
		return
	}
	if g.tryMove(0, 1) {
		return
	}
	g.lockPiece()
	cleared := g.clearCompletedRows()
	g.Score += scoreFor(cleared)
	g.spawnNext()
}

func scoreFor(rows int) int {
	switch rows {
	case 0:
		return 0
	case 1:
		return 100
	case 2:
		return 300
	case 3:
		return 500
	default:
		return 800
	}
}

func (g *Game) rowFull(i int) bool {
	row := g.GameBoard.Brd[i]
	for j := 1; j < len(row)-1; j++ {
		switch row[j] {
		case RedCell, GreenCell, YellowCell, BlueCell, PurpleCell, OrangeCell, BrownCell:
			continue
		default:
			return false
		}
	}
	return true
}

func (g *Game) clearCompletedRows() int {
	cleared := 0
	for i := g.GameBoard.Height - 2; i >= 0; i-- {
		for g.rowFull(i) {
			cleared++
			for k := i; k > 0; k-- {
				copy(g.GameBoard.Brd[k], g.GameBoard.Brd[k-1])
			}
			g.GameBoard.Brd[0] = make([]byte, g.GameBoard.Width)
			g.GameBoard.Brd[0][0] = WallCell
			g.GameBoard.Brd[0][g.GameBoard.Width-1] = WallCell
		}
	}
	return cleared
}

func (g *Game) loop() {
	for g.isRunning {
		g.handleInput()
		g.tickCount++
		if g.tickCount >= g.fallEvery {
			g.tickCount = 0
			g.gravityStep()
		}
		g.Render()
		time.Sleep(tickDuration)
	}
}

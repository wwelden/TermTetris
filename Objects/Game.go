package Objects

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strings"
	"sync/atomic"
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
	received    atomic.Int64 // bytes of input so far, including those that are no keys

	lastFall   time.Time   // when the active piece last fell, or was due to
	frames     chan string // the newest frame, until writeOutput takes it
	lastFrame  string      // the last frame put in frames, and when
	lastRender time.Time
	written    chan struct{} // closed when writeOutput ends
	drawErr    error         // why it ended early; read only after written is closed
	tty        terminal
	termWidth  int // columns, 0 if unknown
	termHeight int // rows, 0 if unknown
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
	fallInterval = 480 * time.Millisecond // time per gravity step

	keyQueueSize = 4096 // as much unread input as a terminal holds

	escTimeout      = 100 * time.Millisecond // longest wait after ESC for the rest of a sequence
	sequenceTimeout = time.Second            // longest wait after ESC [ or ESC O

	exitTimeout  = 2 * time.Second        // how long quitting waits for the terminal to take output
	inputQuiet   = 100 * time.Millisecond // a gap this long ends a paste
	repeatLimit  = 3 * time.Second        // for a key that is never released
	repeatBytes  = 3000                   // more than such a key sends in that time, but less than a paste
	discardLimit = time.Minute            // for input that never ends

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

// Render hands the current frame to writeOutput and never waits for the
// terminal. A frame that is still unwritten is replaced. Unchanged frames are
// skipped, since output that a slow terminal can't keep up with delays what the
// player sees. One is still drawn after a resize, which can garble the screen,
// when the game's screen was set up, and now and then in case something else
// disturbed it.
func (g *Game) Render() {
	// Read every frame, so a resize is picked up by the next one.
	width, height, _ := term.GetSize(int(os.Stdout.Fd()))
	redraw := g.tty.redraw.Load() || width != g.termWidth || height != g.termHeight
	g.termWidth, g.termHeight = width, height
	g.renderFrame()
	frame := syncBegin + g.DrawBuffer.String() + syncEnd
	if frame == g.lastFrame && !redraw && time.Since(g.lastRender) < 2*fallInterval { // never just before a fall
		return
	}
	g.lastFrame, g.lastRender = frame, time.Now()
	select {
	case <-g.frames:
	default:
	}
	g.frames <- frame
}

// writeOutput draws all the frames, so a terminal that stops taking output
// blocks only this goroutine. It ends after g.frames is closed and the last
// frame is written, or when the terminal can't be drawn on.
func (g *Game) writeOutput() {
	defer close(g.written)
	for frame := range g.frames {
		if g.drawErr = g.tty.write(frame); g.drawErr != nil {
			return
		}
	}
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
	if g.sizeKnown() && rows >= g.termHeight {
		g.eraseRest(width)
	} else {
		g.endLine(width)
		g.DrawBuffer.WriteString("\033[J")
	}
	if g.gameOver {
		g.renderGameOver()
	}
	if g.sizeKnown() {
		g.DrawBuffer.WriteString(wrapOn)
	}
}

// renderGameOver draws a message on the line below the board, or on the last
// line of a smaller window.
func (g *Game) renderGameOver() {
	msg := "Game Over! q to exit"
	if g.sizeKnown() {
		msg = msg[:min(len(msg), g.termWidth)]
	}
	fmt.Fprintf(g.DrawBuffer, "\033[%d;1H%s", g.GameBoard.Height+2, msg)
	g.eraseRest(len(msg))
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

// Start plays one game. Standard output must be a terminal.
func (g *Game) Start() (err error) {
	g.Score = 0
	g.isRunning = true
	g.PressedKey = make(chan byte, keyQueueSize)
	g.frames = make(chan string, 1)
	g.written = make(chan struct{})
	if g.GameBoard.Width < 8 {
		g.GameBoard.Width = 8
	}
	if g.GameBoard.Height < 6 {
		g.GameBoard.Height = 6
	}
	g.FillBoard(g.GameBoard.Width, g.GameBoard.Height)

	// Deferred so that it also runs when the game panics.
	wait, result := stalledOutput, ""
	defer func() {
		if leaveErr := g.tty.leaveForGood(wait, result); err == nil {
			err = leaveErr
		}
	}()
	if err := g.tty.open(os.Stdout); err != nil {
		return fmt.Errorf("could not set up the terminal: %w", err)
	}
	go g.writeOutput()
	go g.readInput(os.Stdin)

	g.spawnNext()
	g.loop()
	g.tty.ending.Store(true)

	deadline := time.Now().Add(exitTimeout)
	close(g.frames)
	if !g.discardInput(g.written) {
		wait = 0 // output is stalled and has had its time
		return nil
	}
	go func() { // the last output can still get stuck, so keep taking input
		for range g.PressedKey {
		}
	}()
	if g.drawErr != nil {
		return drawError(g.drawErr)
	}
	wait, result = max(time.Until(deadline), stalledOutput), g.result()
	return nil
}

func drawError(err error) error {
	return fmt.Errorf("could not draw the game: %w", err)
}

// discardInput drops key presses and pasted text until no more arrives, so
// that the rest doesn't go to the shell. Given the channel that writeOutput
// closes, it also goes on until then, and returns false if that takes too long.
// Without it the game isn't over yet, so a quit key still works and ends the
// discarding.
func (g *Game) discardInput(written <-chan struct{}) bool {
	playing := written == nil
	keyboard := g.tty.hasKeyboard() // the shell gets nothing from a pipe
	keys := g.PressedKey
	// behind reports whether the game may not have seen all input that arrived
	// until a timer was due. If the timer is late, it got no time to read either.
	const catchUp = inputQuiet / 5
	behind := func(due time.Time) bool {
		return time.Since(due) > catchUp || len(keys) > 0 || hasUnread(int(os.Stdin.Fd()))
	}
	// Both set due first, or a pause in between would hide that the timer is late.
	var quiet <-chan time.Time
	var quietDue time.Time
	waitForQuiet := func() {
		quietDue = time.Now().Add(inputQuiet)
		quiet = time.After(inputQuiet)
	}
	if keyboard {
		waitForQuiet()
	}
	stalled, giveUp := time.After(exitTimeout), time.After(discardLimit)
	// A key that is held down sends the same character again and again, or no
	// key at all if it is a special key, and far fewer bytes than a paste.
	var last byte
	received := g.received.Load()
	sameKeySince := received
	var sameKey <-chan time.Time
	var sameKeyDue time.Time
	checkSameKey := func(after time.Duration) {
		sameKeyDue = time.Now().Add(after)
		sameKey = time.After(after)
	}
	checkSameKey(repeatLimit)
	for quiet != nil || written != nil {
		select {
		case k, ok := <-keys:
			if !ok {
				keys, quiet = nil, nil
				continue
			}
			if playing && isQuit(k) {
				g.Stop()
				return true
			}
			received = g.received.Load()
			if k != last {
				last, sameKeySince = k, received
				checkSameKey(repeatLimit)
			}
			if keyboard {
				waitForQuiet()
			}
		case <-quiet:
			quiet = nil
			n := g.received.Load() // this includes special keys
			if n != received || behind(quietDue) {
				received = n
				waitForQuiet()
			}
		case <-written:
			written = nil
		case <-stalled:
			if written != nil {
				return false
			}
		case <-sameKey:
			wasBehind := behind(sameKeyDue) // before the count, which may still grow
			switch n := g.received.Load(); {
			case n-sameKeySince >= repeatBytes:
				sameKeySince = n
				checkSameKey(repeatLimit)
			case wasBehind:
				checkSameKey(catchUp)
			default:
				return true
			}
		case <-giveUp:
			return true
		}
	}
	return true
}

// suspend handles Ctrl-Z. Piped input has no Ctrl-Z key.
func (g *Game) suspend() {
	if !g.tty.hasKeyboard() {
		return
	}
	g.discardInput(nil)
	if g.isRunning {
		// Nothing falls between here and the stop, where nobody would see it.
		g.lastFall = time.Now()
		g.tty.suspendJob()
	}
}

// result is what the game leaves on the shell's screen. Without a keyboard the
// game doesn't wait at the end, so this is where the final board can be seen.
func (g *Game) result() string {
	var out strings.Builder
	if g.gameOver {
		if !g.tty.hasKeyboard() {
			for _, row := range g.GameBoard.Brd {
				for _, cell := range row {
					out.WriteString(g.symbolFor(cell))
				}
				out.WriteString("\n")
			}
		}
		out.WriteString("Game Over!  ")
	}
	fmt.Fprintf(&out, "Final score: %d\n", g.Score)
	return out.String()
}

func (g *Game) Stop() {
	g.isRunning = false
}

// readInput queues every key press, waiting if the queue is full, and closes
// the queue when the input ends.
func (g *Game) readInput(in io.Reader) {
	defer close(g.PressedKey)
	var esc escapeFilter
	buf := make([]byte, 256)
	for {
		n, err := in.Read(buf)
		now := time.Now()
		g.received.Add(int64(n))
		for _, b := range buf[:n] {
			if esc.isKey(b, now) {
				g.PressedKey <- b
			}
		}
		if err != nil {
			return
		}
	}
}

// escapeFilter tells plain keys from the bytes of escape sequences, which
// terminals send for special keys and for Alt with a key.
type escapeFilter struct {
	state    int
	lastByte time.Time
}

const (
	plainKeys     = iota
	afterEsc      // ESC, which a single byte or a sequence follows
	inSequence    // ESC [, up to the letter that ends it
	afterEscO     // ESC O, likewise
	afterBracketO // ESC [ O, which is complete (focus lost) unless a digit follows, as in Contour's F14
)

func (f *escapeFilter) isKey(b byte, now time.Time) bool {
	// The bytes of a sequence arrive together, give or take network delays.
	// After a longer gap, the ESC was the Esc key itself (or ESC [ was Alt+[)
	// and this is a new key press.
	timeout := sequenceTimeout
	if f.state == afterEsc {
		timeout = escTimeout
	}
	if now.Sub(f.lastByte) > timeout {
		f.state = plainKeys
	}
	f.lastByte = now
	if f.state == afterBracketO {
		f.state = plainKeys
		if b >= '0' && b <= '9' {
			f.state = inSequence
		}
	}

	switch {
	case b == 0x1b:
		f.state = afterEsc
		return false
	case f.state == plainKeys:
		return true
	case b < ' ': // Ctrl-C and the like are never part of a sequence
		f.state = plainKeys
		return true
	case f.state == afterEsc && b == 'O':
		f.state = afterEscO
	case f.state == inSequence && b == 'O':
		f.state = afterBracketO
	case f.state != afterEscO && b == '[': // can come twice: F1 on the Linux console is ESC [ [ A
		f.state = inSequence
	case f.state != afterEsc && b < '@' && b != '$': // parameters such as 1;5; rxvt ends some keys with $
		// still in the sequence
	default:
		f.state = plainKeys
	}
	return false
}

// handleInput applies the queued keys and stops the game once the input has
// ended. It takes at most one full queue, so endless input can't hold up a frame.
func (g *Game) handleInput() {
	for range cap(g.PressedKey) {
		select {
		case k, ok := <-g.PressedKey:
			if !ok {
				g.Stop()
				return
			}
			g.applyKey(k)
			if !g.isRunning {
				return
			}
		default:
			return
		}
	}
}

func isQuit(k byte) bool {
	return k == 'q' || k == 'Q' || k == 3 // Ctrl-C
}

func (g *Game) applyKey(k byte) {
	if isQuit(k) {
		g.Stop()
		return
	}
	switch k {
	case 26: // Ctrl-Z
		g.suspend()
	case 'a', 'A':
		g.tryMove(-1, 0)
	case 'd', 'D':
		g.tryMove(1, 0)
	case 's', 'S':
		g.softDrop()
	case 'w', 'W':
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
		g.lastFall = time.Now()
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
		if !g.tty.hasKeyboard() { // else the final board stays until the player quits
			g.Stop()
		}
		return
	}
	g.ActivePiece = &Piece{Position: pos, shp: shp, color: col}
}

// applyGravity moves the piece down when a step is due at now. The next step
// counts from when this one was due, so delays don't add up. Whole intervals
// missed in a long pause are skipped.
func (g *Game) applyGravity(now time.Time) {
	late := now.Sub(g.lastFall) - fallInterval
	if late < 0 {
		return
	}
	g.lastFall = now.Add(-(late % fallInterval))
	g.gravityStep()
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
	g.lastFall = time.Now()
	for g.isRunning {
		g.handleInput()
		if !g.isRunning {
			return
		}
		g.applyGravity(time.Now())
		g.Render()
		select {
		case <-g.written: // the terminal can't be drawn on
			g.Stop()
		case <-time.After(tickDuration):
		}
	}
}

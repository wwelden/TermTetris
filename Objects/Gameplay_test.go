package Objects

import (
	"bufio"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func place(g *Game, shp Shape, x, y int) {
	g.ActivePiece = &Piece{Position: Position{X: x, Y: y}, shp: shp, color: Color{Blue}}
}

func press(g *Game, keys string) {
	g.PressedKey = make(chan byte, len(keys))
	for i := 0; i < len(keys); i++ {
		g.PressedKey <- keys[i]
	}
	g.handleInput()
}

func boardCopy(g *Game) [][]byte {
	out := make([][]byte, len(g.GameBoard.Brd))
	for i, row := range g.GameBoard.Brd {
		out[i] = append([]byte(nil), row...)
	}
	return out
}

// Issue #1: waiting for a key must not freeze the game. This runs the real
// Start loop in a child process whose stdin stays open and silent.
func TestGameRunsWithoutInputAndQuitsOnKey(t *testing.T) {
	if os.Getenv("TERMTETRIS_TEST_CHILD") == "1" {
		newTestGame(12, 22).Start()
		os.Exit(0)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "TERMTETRIS_TEST_CHILD=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timedOut := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
	defer timedOut.Stop()

	frames := 0
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if strings.Contains(sc.Text(), "Score:") {
			frames++
			if frames == 5 {
				if _, err := stdin.Write([]byte("q")); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("game froze or ignored q: %d frames drawn, %v", frames, err)
	}
	if frames < 5 {
		t.Fatalf("game drew %d frames before exiting, want at least 5 without input", frames)
	}
}

// Issue #1: each key does its job on the active piece.
func TestKeysControlActivePiece(t *testing.T) {
	for _, tc := range []struct {
		keys string
		want Position
	}{
		{"a", Position{4, 3}},
		{"d", Position{6, 3}},
		{"s", Position{5, 4}},
		{"aas", Position{3, 4}},
		{"x", Position{5, 3}},
		{"", Position{5, 3}},
	} {
		g := newTestGame(12, 12)
		g.isRunning = true
		place(g, Shape2, 5, 3)
		press(g, tc.keys)
		if g.ActivePiece.Position != tc.want {
			t.Errorf("keys %q: position = %v, want %v", tc.keys, g.ActivePiece.Position, tc.want)
		}
		if !g.isRunning {
			t.Errorf("keys %q stopped the game", tc.keys)
		}
	}
	for _, key := range []string{"q", "\x03"} {
		g := newTestGame(12, 12)
		g.isRunning = true
		press(g, key)
		if g.isRunning {
			t.Errorf("key %q should stop the game", key)
		}
	}
}

func TestMoveStopsAtWallsAndBlocks(t *testing.T) {
	g := newTestGame(12, 12)
	place(g, Shape2, 5, 3)
	press(g, strings.Repeat("a", 12))
	if got := g.ActivePiece.Position.X; got != 1 {
		t.Errorf("left wall: X = %d, want 1", got)
	}
	press(g, strings.Repeat("d", 12))
	if got := g.ActivePiece.Position.X; got != 8 {
		t.Errorf("right wall: X = %d, want 8", got)
	}
	g.GameBoard.Brd[3][6] = RedCell
	press(g, strings.Repeat("a", 12))
	if got := g.ActivePiece.Position.X; got != 7 {
		t.Errorf("settled block: X = %d, want 7", got)
	}
}

// Issue #3: rotate works from the keyboard, kicking sideways when needed.
func TestRotateKey(t *testing.T) {
	flatI, tallI := Shape9, Shape9.Rotate()
	tallT := Shape2.Rotate()
	for _, tc := range []struct {
		name   string
		shp    Shape
		x      int
		blocks []Position
		wantX  int
	}{
		{"open space", Shape2, 5, nil, 5},
		{"left wall", tallT, 1, nil, 1},
		{"right wall", tallT, 9, nil, 8},
		{"flat I at right wall", flatI, 7, nil, 7},
		{"tall I at left wall", tallI, 1, nil, 1},
		{"tall I two from right wall", tallI, 8, nil, 7},
		{"tall I one from right wall", tallI, 9, nil, 7},
		{"tall I at right wall", tallI, 10, nil, 7},
		{"kick right off a block", Shape2, 5, []Position{{5, 4}}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGame(12, 12)
			for _, b := range tc.blocks {
				g.GameBoard.Set(b, RedCell)
			}
			before := boardCopy(g)
			place(g, tc.shp, tc.x, 3)
			press(g, "w")
			if want := tc.shp.Rotate(); !reflect.DeepEqual(g.ActivePiece.Shape(), want) {
				t.Errorf("shape = %v, want %v", g.ActivePiece.Shape(), want)
			}
			if want := (Position{tc.wantX, 3}); g.ActivePiece.Position != want {
				t.Errorf("position = %v, want %v", g.ActivePiece.Position, want)
			}
			if !reflect.DeepEqual(g.GameBoard.Brd, before) {
				t.Error("rotating changed the settled board")
			}
		})
	}
}

func TestBlockedRotationLeavesPieceAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shp    Shape
		pos    Position
		blocks []Position
	}{
		{"floor", Shape9, Position{5, 10}, nil},
		{"narrow shaft", Shape9.Rotate(), Position{5, 3}, []Position{{3, 3}, {4, 3}, {6, 3}, {7, 3}}},
		// Three to the left is free, but that kick is only for the I.
		{"no 3-wide kick for a T", Shape2.Rotate(), Position{9, 3}, []Position{{8, 3}, {9, 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGame(12, 12)
			for _, b := range tc.blocks {
				g.GameBoard.Set(b, RedCell)
			}
			place(g, tc.shp, tc.pos.X, tc.pos.Y)
			press(g, "w")
			if !reflect.DeepEqual(g.ActivePiece.Shape(), tc.shp) || g.ActivePiece.Position != tc.pos {
				t.Errorf("blocked rotation moved piece to %v %v", g.ActivePiece.Position, g.ActivePiece.Shape())
			}
		})
	}
}

// Issue #2: completing a row removes only that row, and neither the piece that
// completed it nor the next falling piece brings cleared cells back. The piece
// is rotated into place, since issue #3 suspected the same problem there.
func TestLockClearSpawnSequence(t *testing.T) {
	g := newTestGame(12, 12)
	fillRow(g, 10, RedCell)
	g.GameBoard.Brd[10][10] = EmptyCell
	g.GameBoard.Brd[9][1] = GreenCell

	place(g, Shape9, 5, 2)
	press(g, "wddddd")
	for g.tryMove(0, 1) {
	}
	g.gravityStep() // lock, clear, spawn

	want := newTestGame(12, 12).GameBoard.Brd
	want[10][1] = GreenCell
	for y := 8; y <= 10; y++ { // the three cells of the I above the cleared row
		want[y][10] = BlueCell
	}
	if !reflect.DeepEqual(g.GameBoard.Brd, want) {
		t.Fatalf("board after clear = %v, want %v", g.GameBoard.Brd, want)
	}
	if g.Score != 100 {
		t.Errorf("score = %d, want 100", g.Score)
	}
	if g.ActivePiece == nil || g.ActivePiece.Position.Y != 0 {
		t.Fatalf("new piece should start at the top, got %+v", g.ActivePiece)
	}
	for i := 1; i <= 3; i++ {
		g.gravityStep()
		if g.ActivePiece.Position.Y != i {
			t.Fatalf("new piece Y = %d after %d steps", g.ActivePiece.Position.Y, i)
		}
		if !reflect.DeepEqual(g.GameBoard.Brd, want) {
			t.Fatalf("board changed while the next piece fell: %v", g.GameBoard.Brd)
		}
	}
}

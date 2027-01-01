package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests run the real game on a pseudo-terminal and check what each way
// of leaving it does to that terminal.

const (
	altScreenOn  = "\033[?1049h"
	altScreenOff = "\033[?1049l"
	hideCursor   = "\033[?25l"
	showCursor   = "\033[?25h"
	patience     = 10 * time.Second
)

func TestMain(m *testing.M) {
	switch os.Getenv("TERMTETRIS_TEST_GAME") {
	case "main":
		main()
		os.Exit(0)
	case "small": // over after a few pieces
		if err := newGame(8, 6).Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type session struct {
	t             *testing.T
	master, slave *os.File
	before        unix.Termios
	cmd           *exec.Cmd
	exited        chan struct{}

	mu  sync.Mutex
	out bytes.Buffer
}

func newSession(t *testing.T, rows uint16, game string, args ...string) *session {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no pseudo-terminals here:", err)
	}
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: 80}); err != nil {
		t.Fatal(err)
	}

	s := &session{t: t, master: master, slave: slave, exited: make(chan struct{})}
	s.before = s.settings()
	if len(args) == 0 {
		args = []string{os.Args[0]}
	}
	s.cmd = exec.Command(args[0], args[1:]...)
	s.cmd.Env = append(os.Environ(), "TERMTETRIS_TEST_GAME="+game)
	s.cmd.Stdin, s.cmd.Stdout, s.cmd.Stderr = slave, slave, slave
	return s
}

func (s *session) start() {
	s.t.Helper()
	// Ctty is a descriptor of the child. Stderr is always the terminal.
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 2}
	if err := s.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	go func() {
		_ = s.cmd.Wait()
		close(s.exited)
	}()
	s.t.Cleanup(func() {
		_ = s.cmd.Process.Kill()
		<-s.exited
	})
}

// read collects what the terminal shows from now on.
func (s *session) read() {
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := s.master.Read(buf)
			s.mu.Lock()
			s.out.Write(buf[:n])
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
}

func (s *session) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

func (s *session) settings() unix.Termios {
	s.t.Helper()
	st, err := unix.IoctlGetTermios(int(s.slave.Fd()), unix.TCGETS)
	if err != nil {
		s.t.Fatal(err)
	}
	return *st
}

func (s *session) send(keys string) {
	s.t.Helper()
	if _, err := s.master.WriteString(keys); err != nil {
		s.t.Fatal(err)
	}
}

func (s *session) waitUntil(what string, done func() bool) {
	s.t.Helper()
	for end := time.Now().Add(patience); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			out := s.output()
			s.t.Fatalf("timed out waiting for %s; output ends with %q", what, out[max(0, len(out)-300):])
		}
	}
}

func (s *session) waitFor(text string, times int) {
	s.t.Helper()
	s.waitUntil(fmt.Sprintf("%q", text), func() bool { return strings.Count(s.output(), text) >= times })
}

func (s *session) waitForExit() {
	s.t.Helper()
	s.waitUntil("the game to exit", func() bool {
		select {
		case <-s.exited:
			return true
		default:
			return false
		}
	})
}

// job is the process the shell runs in the foreground.
func (s *session) job() int {
	s.t.Helper()
	pgrp, err := unix.IoctlGetInt(int(s.master.Fd()), unix.TIOCGPGRP)
	if err != nil {
		s.t.Fatal(err)
	}
	return pgrp
}

// shellScreen is what was printed since the game left its screen.
func (s *session) shellScreen() string {
	_, after, _ := strings.Cut(s.output(), altScreenOff)
	return after
}

// checkRestored checks that the terminal is as it was before the game.
func (s *session) checkRestored() {
	s.t.Helper()
	// The output can arrive a moment after the exit.
	s.waitFor(altScreenOff, strings.Count(s.output(), altScreenOn))
	out := s.output()
	if strings.LastIndex(out, hideCursor) > strings.LastIndex(out, showCursor) {
		s.t.Error("the cursor is still hidden")
	}
	if strings.LastIndex(out, altScreenOn) > strings.LastIndex(out, altScreenOff) {
		s.t.Error("the terminal is still on the alternate screen")
	}
	if !strings.Contains(out, altScreenOn) {
		s.t.Error("the game drew on the shell's screen")
	}
	if got := s.settings(); !reflect.DeepEqual(got, s.before) {
		s.t.Errorf("terminal settings are %+v, want %+v", got, s.before)
	}
}

func TestEveryWayOutRestoresTheTerminal(t *testing.T) {
	signalled := func(sig syscall.Signal) func(*session) {
		return func(s *session) { _ = s.cmd.Process.Signal(sig) }
	}
	typed := func(keys string) func(*session) {
		return func(s *session) { s.send(keys) }
	}
	tests := []struct {
		name  string
		leave func(*session)
		want  string
	}{
		{"q", typed("q"), "exit status 0"},
		{"Ctrl-C", typed("\x03"), "exit status 0"},
		{"SIGINT", signalled(unix.SIGINT), "signal: interrupt"},
		{"SIGTERM", signalled(unix.SIGTERM), "signal: terminated"},
		{"SIGHUP", signalled(unix.SIGHUP), "signal: hangup"},
		{"SIGQUIT", signalled(unix.SIGQUIT), "exit status 2"}, // Go prints its stacks
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, 24, "main")
			s.start()
			s.read()
			s.waitFor("Score:", 1)
			tt.leave(s)
			s.waitForExit()
			if got := s.cmd.ProcessState.String(); got != tt.want {
				t.Errorf("the game ended with %q, want %q", got, tt.want)
			}
			s.checkRestored()
		})
	}
}

func TestIgnoredHangupStaysIgnored(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main", "sh", "-c", `trap "" HUP; exec "$0"`, os.Args[0])
	s.start()
	s.read()
	s.waitFor("Score:", 1)
	_ = s.cmd.Process.Signal(unix.SIGHUP)
	s.send("q")
	s.waitForExit()
	if !s.cmd.ProcessState.Success() {
		t.Errorf("the game ended with %q", s.cmd.ProcessState)
	}
}

// A terminal that stops taking output blocks the game inside a write.
func TestSignalWorksWhileTheTerminalIsStalled(t *testing.T) {
	t.Run("SIGTERM", func(t *testing.T) { testStalled(t, unix.SIGTERM) })
	t.Run("SIGTSTP, SIGTERM", func(t *testing.T) { testStalled(t, unix.SIGTSTP, unix.SIGTERM) })
}

func testStalled(t *testing.T, sigs ...syscall.Signal) {
	t.Parallel()
	s := newSession(t, 24, "main")
	s.start()
	s.waitUntil("raw mode", func() bool { return s.settings() != s.before })
	s.waitUntil("the output to fill up", func() bool {
		poll := []unix.PollFd{{Fd: int32(s.slave.Fd()), Events: unix.POLLOUT}}
		n, err := unix.Poll(poll, 100) // six frames
		return n == 0 && err == nil
	})
	for _, sig := range sigs {
		_ = s.cmd.Process.Signal(sig)
		time.Sleep(50 * time.Millisecond) // let it start handling the signal
	}
	s.waitForExit()
	if got := s.settings(); got != s.before {
		t.Errorf("terminal settings are %+v, want %+v", got, s.before)
	}
}

func TestPasteThatQuitsDoesNotReachTheShell(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main")
	s.start()
	s.read()
	s.waitFor("Score:", 1)
	pasted := make(chan struct{})
	go func() {
		defer close(pasted)
		_, _ = s.master.WriteString("q" + strings.Repeat("echo pasted line\n", 10_000))
	}()
	s.waitForExit()
	select {
	case <-pasted:
	case <-time.After(time.Second):
		t.Fatal("the game exited in the middle of the paste")
	}
	if n, err := unix.IoctlGetInt(int(s.slave.Fd()), unix.TIOCINQ); err != nil || n != 0 {
		t.Errorf("%d bytes are left for the shell (%v)", n, err)
	}
	s.checkRestored()
}

func TestGameOverWaitsForQuit(t *testing.T) {
	t.Parallel()
	s := newSession(t, 8, "small") // just enough for the header, board and message
	s.start()
	s.read()
	for !strings.Contains(s.output(), "Game Over!") {
		s.send("sss")
		time.Sleep(10 * time.Millisecond)
		select {
		case <-s.exited:
			t.Fatal("the game exited without waiting for a key")
		default:
		}
	}
	for range 20 { // s is still held down
		s.send("s")
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-s.exited:
		t.Fatal("a held key closed the final board")
	default:
	}
	out := s.output()
	start := strings.LastIndex(out[:strings.LastIndex(out, "Game Over!")], "\033[H")
	frame := out[start:]
	if !strings.Contains(frame, "Score:") || strings.Count(frame, "⬜") < 2*6 {
		t.Errorf("the final frame doesn't show the score and board: %q", frame)
	}
	if n := strings.Count(frame[:strings.Index(frame, "Game Over!")], "\n"); n >= 8 {
		t.Errorf("the final frame has %d newlines, which scrolls the top off an 8-row window", n)
	}

	s.send("q")
	s.waitForExit()
	s.checkRestored()
	if after := s.shellScreen(); !strings.Contains(after, "Final score: ") {
		t.Errorf("the shell's screen shows %q, want the final score", after)
	}
	if n, _ := unix.IoctlGetInt(int(s.slave.Fd()), unix.TIOCINQ); n != 0 {
		t.Errorf("%d bytes are left for the shell", n)
	}
}

// Without a keyboard nobody can press q, so the game must end by itself and
// leave the final board where it can be seen.
func TestGameOverWithoutKeyboardPrintsTheBoard(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "small")
	s.cmd.Stdin = nil
	w, err := s.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	s.start()
	s.read()
	go func() {
		for {
			if _, err := io.WriteString(w, "s"); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	s.waitForExit()
	s.waitFor("Final score: ", 1)
	s.checkRestored()
	if after := s.shellScreen(); strings.Count(after, "⬜") != 2*5+8 {
		t.Errorf("the shell's screen shows %q, want the final board", after)
	}
}

func TestPipedKeys(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main")
	s.cmd.Stdin = strings.NewReader("a\x1aaq") // Ctrl-Z is only a key on a keyboard
	s.start()
	s.read()
	s.waitForExit()
	if !s.cmd.ProcessState.Success() {
		t.Errorf("the game ended with %q", s.cmd.ProcessState)
	}
	s.checkRestored()
}

func TestRefusesToStartWithoutATerminalForOutput(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main")
	var stdout bytes.Buffer
	s.cmd.Stdout = &stdout
	s.start()
	s.read()
	s.waitForExit()
	if got := s.cmd.ProcessState.ExitCode(); got != 1 {
		t.Errorf("exit code is %d, want 1", got)
	}
	s.waitFor("must be a terminal", 1)
	if stdout.Len() != 0 {
		t.Errorf("wrote %d bytes to the redirected output", stdout.Len())
	}
	if got := s.settings(); got != s.before {
		t.Errorf("terminal settings are %+v, want %+v", got, s.before)
	}
}

// Stopping only the game would hang a script that can't be suspended.
func TestCtrlZUnderAScriptThatIgnoresIt(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main", "sh", "-mc",
		`sh -c 'trap "" TSTP; "$0"; echo "[done]"' "$0"`, os.Args[0])
	s.start()
	s.read()
	s.waitFor("Score:", 1)
	s.send("\x1a")
	time.Sleep(200 * time.Millisecond) // longer than the game takes to suspend
	s.send("q")
	s.waitFor("[done]", 1)
	s.waitForExit()
	s.checkRestored()
}

func TestSettingsChangedWhileSuspendedAreKept(t *testing.T) {
	t.Parallel()
	s := runAsJob(t)
	s.send("\x1a")
	s.waitFor("[back in the shell]", 1)
	s.before.Iflag ^= unix.IXON
	if err := unix.IoctlSetTermios(int(s.slave.Fd()), unix.TCSETS, &s.before); err != nil {
		t.Fatal(err)
	}
	s.send("\n")
	s.waitFor(altScreenOn, 2)
	s.send("q")
	s.waitFor("[done]", 1)
	s.waitForExit()
	s.checkRestored()
}

// runAsJob runs the game from a shell with job control, which reports when the
// game stops and resumes it after a line of input.
func runAsJob(t *testing.T) *session {
	s := newSession(t, 24, "main", "sh", "-mc",
		`"$0"; echo "[back in the shell]"; read line; fg >/dev/null; echo "[done]"`, os.Args[0])
	s.start()
	s.read()
	s.waitFor("Score:", 1)
	return s
}

func TestSuspendAndResume(t *testing.T) {
	tests := []struct {
		name    string
		suspend func(*session)
	}{
		{"Ctrl-Z", func(s *session) { s.send("\x1a") }},
		{"Ctrl-Z in a paste", func(s *session) { s.send("\x1a" + strings.Repeat("pasted line\n", 5_000)) }},
		{"SIGTSTP", func(s *session) { _ = unix.Kill(s.job(), unix.SIGTSTP) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := runAsJob(t)
			raw := s.settings()
			tt.suspend(s)
			s.waitFor("[back in the shell]", 1)
			s.checkRestored()

			frames := strings.Count(s.output(), "Score:")
			s.send("\n")
			s.waitFor(altScreenOn, 2)
			s.waitFor("Score:", frames+1)
			if got := s.settings(); got != raw {
				t.Errorf("settings after resuming are %+v, want %+v", got, raw)
			}
			s.send("q")
			s.waitFor("[done]", 1)
			s.waitForExit()
			s.checkRestored()
		})
	}
}

// The shell's kill command resumes a stopped job so that it can end. The game
// is then in the background, where touching the terminal stops it again.
func TestKillWhileStopped(t *testing.T) {
	for name, stop := range map[string]unix.Signal{"SIGTSTP": unix.SIGTSTP, "SIGSTOP": unix.SIGSTOP} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := runAsJob(t)
			game := s.job()
			_ = unix.Kill(game, stop)
			s.waitFor("[back in the shell]", 1)
			_ = unix.Kill(-game, unix.SIGTERM)
			_ = unix.Kill(-game, unix.SIGCONT)
			s.waitUntil("the game to die", func() bool {
				stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", game))
				return errors.Is(err, os.ErrNotExist) || bytes.Contains(stat, []byte(") Z "))
			})
			s.waitFor(altScreenOff, 1)
			s.waitFor(showCursor, 1)
		})
	}
}

// As the only process of a terminal window the game has no shell that could
// resume it, so Ctrl-Z must not stop it.
func TestCtrlZWithoutAShell(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main")
	s.start()
	s.read()
	s.waitFor("Score:", 1)
	s.send("\x1a")
	s.waitFor(altScreenOn, 2)
	s.send("q")
	s.waitForExit()
	s.checkRestored()
}

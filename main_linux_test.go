package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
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
	syncEnd      = "\033[?2026l"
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
	// The tests mostly wait, so they can overlap more than there are processors.
	flag.Parse()
	_ = flag.Set("test.parallel", "16")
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
	// The race detector would otherwise add a second to every exit.
	s.cmd.Env = append(os.Environ(), "TERMTETRIS_TEST_GAME="+game, "GORACE=atexit_sleep_ms=0")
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

// readUntil reads only up to text. After read, hangUp would wait for the reader.
func (s *session) readUntil(text string) {
	s.t.Helper()
	for seen, buf := "", make([]byte, 64<<10); !strings.Contains(seen, text); {
		n, err := s.master.Read(buf)
		if err != nil {
			s.t.Fatal(err)
		}
		seen += string(buf[:n])
	}
}

// hangUp closes the terminal, so that writing to it fails.
func (s *session) hangUp() {
	s.t.Helper()
	if err := s.master.Close(); err != nil {
		s.t.Fatal(err)
	}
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
	s.waitFor(altScreenOn, 1)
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

// checkNothingLeft checks that no input is left for the shell. It changes the
// settings, because the terminal counts only whole lines with the shell's.
func (s *session) checkNothingLeft() {
	s.t.Helper()
	if n := s.inputLeft(); n != 0 {
		s.t.Errorf("%d bytes are left for the shell", n)
	}
}

func (s *session) inputLeft() int {
	s.t.Helper()
	raw := s.settings()
	raw.Lflag &^= unix.ICANON | unix.ECHO
	if err := unix.IoctlSetTermios(int(s.slave.Fd()), unix.TCSETS, &raw); err != nil {
		s.t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // for input that is still on its way
	n, err := unix.IoctlGetInt(int(s.slave.Fd()), unix.TIOCINQ)
	if err != nil {
		s.t.Fatal(err)
	}
	return n
}

func TestEveryWayOutRestoresTheTerminal(t *testing.T) {
	t.Parallel()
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
			if tt.name == "SIGHUP" && signal.Ignored(unix.SIGHUP) {
				t.Skip("the game inherits that this test ignores SIGHUP, as under nohup")
			}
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
			if tt.name == "SIGQUIT" && !strings.Contains(s.shellScreen(), "goroutine ") {
				t.Error("the stacks are missing")
			}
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

// stall starts the game on a terminal that takes no output and returns once the
// terminal is full. Keys keep the frames changing until then, or for a few
// frames longer if the game should be blocked inside a write.
func (s *session) stall(blocked bool) {
	s.t.Helper()
	s.start()
	s.waitUntil("raw mode", func() bool { return s.settings() != s.before })
	want := 2 // once can also be a write that is about to finish
	if blocked {
		want = 6
	}
	keys, full := strings.Repeat("ad", 1000), 0
	s.waitUntil("the output to fill up", func() bool {
		s.send(keys[:1])
		keys = keys[1:]
		time.Sleep(20 * time.Millisecond) // more than a frame
		poll := []unix.PollFd{{Fd: int32(s.slave.Fd()), Events: unix.POLLOUT}}
		if n, err := unix.Poll(poll, 0); n != 0 || err != nil {
			full = 0
		} else {
			full++
		}
		return full == want
	})
}

func TestSignalWorksWhileTheTerminalIsStalled(t *testing.T) {
	t.Parallel()
	t.Run("SIGTERM", func(t *testing.T) { testStalled(t, unix.SIGTERM) })
	t.Run("SIGQUIT", func(t *testing.T) { testStalled(t, unix.SIGQUIT) }) // Go's stacks don't fit either
	t.Run("SIGTSTP, SIGTERM", func(t *testing.T) { testStalled(t, unix.SIGTSTP, unix.SIGTERM) })
}

func testStalled(t *testing.T, sigs ...syscall.Signal) {
	t.Parallel()
	s := newSession(t, 24, "main")
	s.stall(true)
	for _, sig := range sigs {
		_ = s.cmd.Process.Signal(sig)
		time.Sleep(50 * time.Millisecond) // let it start handling the signal
	}
	s.checkExitWithin(1500 * time.Millisecond) // it waits for half a second, or twice that
}

// checkExitWithin checks that the game ends in time and restores the settings.
// Nothing else can be restored on a stalled terminal.
func (s *session) checkExitWithin(limit time.Duration) {
	s.t.Helper()
	start := time.Now()
	s.waitForExit()
	if took := time.Since(start); took > limit {
		s.t.Errorf("the game took %v to exit, want at most %v", took, limit)
	}
	if got := s.settings(); got != s.before {
		s.t.Errorf("terminal settings are %+v, want %+v", got, s.before)
	}
	s.checkNothingLeft()
}

func TestQuitWorksWhileTheTerminalIsStalled(t *testing.T) {
	t.Parallel()
	const limit = 2500 * time.Millisecond
	for _, tt := range []struct {
		name, keys string
		blocked    bool
		between    time.Duration
	}{
		{"q", "q", true, 0},
		{"Ctrl-C", "\x03", true, 0},
		{"q before a write blocks", "q", false, 0},
		{"q while suspending", "\x1aq", true, 200 * time.Millisecond}, // longer than Ctrl-Z discards keys
		{"q while suspending, before a write blocks", "\x1aq", false, 200 * time.Millisecond},
		{"q right after Ctrl-Z", "\x1aq", true, 50 * time.Millisecond},
		{"Ctrl-C right after Ctrl-Z", "\x1a\x03", true, 50 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, 24, "main")
			s.stall(tt.blocked)
			for i := range tt.keys {
				time.Sleep(time.Duration(i) * tt.between)
				s.send(tt.keys[i : i+1])
			}
			s.checkExitWithin(limit)
		})
	}
	t.Run("q, then a key held down", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, 24, "main")
		s.stall(true)
		s.send("q")
		go func() {
			for {
				select {
				case <-s.exited:
					return
				case <-time.After(30 * time.Millisecond):
					_, _ = s.master.WriteString("s")
				}
			}
		}()
		start := time.Now()
		s.waitForExit()
		if took := time.Since(start); took > limit {
			t.Errorf("the game took %v to exit", took)
		}
	})
	t.Run("game over", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, 24, "small")
		s.cmd.Stdin = nil // so that the game ends by itself
		w, err := s.cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		s.fillUp()
		s.start()
		go func() {
			for {
				if _, err := io.WriteString(w, "s"); err != nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		s.waitForExit()
		if !s.cmd.ProcessState.Success() {
			t.Errorf("the game ended with %q", s.cmd.ProcessState)
		}
	})
}

// fillUp leaves no room for the game's output.
func (s *session) fillUp() {
	s.t.Helper()
	fd, err := unix.Open(s.slave.Name(), unix.O_WRONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	defer unix.Close(fd)
	for err == nil {
		_, err = unix.Write(fd, make([]byte, 1024))
	}
	if err != unix.EAGAIN {
		s.t.Fatal(err)
	}
}

// Ctrl-Z discards the keys behind it, but not those that quit.
func TestQuitRightAfterCtrlZ(t *testing.T) {
	t.Parallel()
	for _, keys := range []string{"q", "Q", "\x03", "abcq"} {
		for _, between := range []time.Duration{0, 50 * time.Millisecond} {
			t.Run(fmt.Sprintf("%q after %v", keys, between), func(t *testing.T) {
				t.Parallel()
				retryAfterGap(t, func() (problem string, gap time.Duration) {
					s := newSession(t, 24, "main")
					s.start()
					s.read()
					s.waitFor("Score:", 1)
					if between == 0 {
						s.send("\x1a" + keys)
					} else {
						start := time.Now()
						s.send("\x1a")
						time.Sleep(between)
						s.send(keys)
						gap = time.Since(start)
					}
					select {
					case <-s.exited:
					case <-time.After(patience):
						return "the game did not exit", gap
					}
					if !s.cmd.ProcessState.Success() {
						return fmt.Sprintf("the game ended with %q", s.cmd.ProcessState), gap
					}
					s.checkRestored()
					return "", gap
				})
			})
		}
	}
}

// The score is the last thing written, after the writer has ended.
func TestFailedLastWriteIsAnError(t *testing.T) {
	t.Parallel()
	retryAfterGap(t, func() (problem string, gap time.Duration) {
		s, display := newSession(t, 24, "main"), newSession(t, 24, "main")
		s.cmd.Stdout = display.slave
		s.start()
		s.read()
		display.readUntil("Score:")
		start := time.Now()
		s.send("q")
		time.Sleep(45 * time.Millisecond) // the game waits for 100 ms without input
		display.hangUp()
		gap = time.Since(start)
		s.checkExitWithin(time.Second)
		if got := s.cmd.ProcessState.ExitCode(); got != 1 {
			return fmt.Sprintf("exit code is %d, want 1", got), gap
		}
		s.waitFor("termtetris: could not draw the game: write", 1)
		return "", gap
	})
}

// The game must not wait for fg to say why it ended.
func TestFailedWriteWhileSuspendingEndsTheGame(t *testing.T) {
	t.Parallel()
	retryAfterGap(t, func() (problem string, gap time.Duration) {
		display := newSession(t, 24, "main")
		s := newJob(t, `"$0" >`+display.slave.Name())
		s.start()
		s.read()
		display.readUntil("Score:")
		start := time.Now()
		s.send("\x1a")
		time.Sleep(40 * time.Millisecond) // the game discards input for 100 ms
		display.hangUp()
		gap = time.Since(start)
		s.waitFor("[back in the shell]", 1)
		if before, _, _ := strings.Cut(s.output(), "[back in the shell]"); !strings.Contains(before, "termtetris: could not draw the game: write") {
			problem = fmt.Sprintf("the game was suspended without an error: %q", before)
		}
		if got := s.settings(); got != s.before {
			t.Errorf("terminal settings are %+v, want %+v", got, s.before)
		}
		return problem, gap
	})
}

// The writer hits the error, and Start has to report it.
func TestFailedWriteEndsTheGameWithAnError(t *testing.T) {
	t.Parallel()
	s, display := newSession(t, 24, "main"), newSession(t, 24, "main")
	s.cmd.Stdout = display.slave
	s.start()
	s.read()
	display.read()
	display.waitFor("Score:", 1)
	display.hangUp()
	s.waitForExit()
	if got := s.cmd.ProcessState.ExitCode(); got != 1 {
		t.Errorf("exit code is %d, want 1", got)
	}
	s.waitFor("termtetris: could not draw the game: write", 1)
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

// A paste over a slow connection can take longer than a key may be held down,
// and can look like one.
func TestSlowPasteThatQuitsDoesNotReachTheShell(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"lines":         strings.Repeat("echo pasted line\n", 160_000/17),
		"one character": strings.Repeat("x", 160_000) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slowPaste{text: text, chunk: 2000}.check(t)
		})
	}
}

// After a pause the game must first read what arrived meanwhile.
func TestPasteGoesOnWhileTheGameIsPaused(t *testing.T) {
	t.Parallel()
	slowPaste{
		text: strings.Repeat("echo pasted line\n", 4_000), chunk: 2000,
		pauseEvery: 4, pause: 300 * time.Millisecond, meanwhile: 2000,
	}.check(t)
}

// The same when the game has to tell a paste from a held key. That happens 3 s
// after q, in the middle of this pause, when it has seen too little for a paste.
// What it does first then depends on luck, so this tries a few times.
func TestPasteIsNoHeldKeyAfterAPause(t *testing.T) {
	t.Parallel()
	for i := range 6 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			slowPaste{
				text: strings.Repeat("x", 6_000), chunk: 80,
				pauseEvery: 30, pause: 1700 * time.Millisecond, meanwhile: 2700,
			}.check(t)
		})
	}
}

// retryAfterGap runs a test that has to keep up with how long the game waits for
// more input. The test returns what went wrong and its longest gap. If it was
// held up itself, the game rightly went on without it, so only then it tries
// again.
func retryAfterGap(t *testing.T, try func() (problem string, gap time.Duration)) {
	t.Helper()
	const nearlyQuiet = 80 * time.Millisecond // the game waits for 100 ms without input
	for tries := 1; ; tries++ {
		problem, gap := try()
		if problem == "" {
			return
		}
		if gap < nearlyQuiet || tries == 5 {
			t.Fatalf("%s; the longest gap in the input was %v", problem, gap)
		}
		t.Logf("trying again: %s, but there was a gap of %v in the input", problem, gap)
	}
}

// slowPaste is a paste that arrives in chunks, after a q.
type slowPaste struct {
	text  string
	chunk int // bytes

	// The game is stopped after every so many chunks, while more bytes arrive.
	pauseEvery int
	pause      time.Duration
	meanwhile  int
}

// check checks that nothing of the paste is left.
func (p slowPaste) check(t *testing.T) {
	t.Helper()
	retryAfterGap(t, func() (string, time.Duration) { return p.send(t) })
}

// send returns what went wrong, and the longest time without input until the
// game exited. A pause of the game doesn't count.
func (p slowPaste) send(t *testing.T) (problem string, longest time.Duration) {
	t.Helper()
	s := newSession(t, 24, "main")
	s.start()
	s.read()
	s.waitFor("Score:", 1)

	paste := "q" + p.text + "echo hello\n"
	var mu sync.Mutex // for the next two
	var gap time.Duration
	last := time.Now() // before a write, since a pause right after it also delays the next
	pasted, progress := make(chan struct{}), make(chan struct{}, 1)
	go func() {
		defer close(pasted)
		for i := 1; len(paste) > 0; i++ {
			n := min(p.chunk, len(paste))
			pause := p.pauseEvery > 0 && i%p.pauseEvery == 0
			if pause {
				_ = s.cmd.Process.Signal(unix.SIGSTOP)
				n = min(p.meanwhile, len(paste))
			}
			start := time.Now()
			_, _ = s.master.WriteString(paste[:n])
			paste = paste[n:]
			select {
			case progress <- struct{}{}:
			default:
			}
			select {
			case <-s.exited: // nobody reads the rest, so it can get stuck
			default:
				mu.Lock()
				gap = max(gap, time.Since(last))
				mu.Unlock()
			}
			if pause {
				time.Sleep(p.pause)
				start = time.Now()
				_ = s.cmd.Process.Signal(unix.SIGCONT)
			}
			mu.Lock()
			last = start
			mu.Unlock()
			if !pause {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	// However long the sender takes, the game must go on reading, and end soon
	// after the paste.
	for sending := true; sending; {
		select {
		case <-progress:
		case <-pasted:
			sending = false
		case <-s.exited:
			sending = false
		case <-time.After(patience):
			t.Fatal("the game stopped reading the paste")
		}
	}
	s.waitForExit()
	mu.Lock()
	longest = max(gap, time.Since(last))
	mu.Unlock()
	select {
	case <-pasted:
	case <-time.After(time.Second):
		return "the game exited in the middle of the paste", longest
	}
	s.checkRestored()
	if n := s.inputLeft(); n != 0 {
		return fmt.Sprintf("%d bytes are left for the shell", n), longest
	}
	return "", longest
}

// The shell would recall its last command, for example.
func TestArrowKeyHeldWhileQuittingDoesNotReachTheShell(t *testing.T) {
	t.Parallel()
	retryAfterGap(t, func() (problem string, gap time.Duration) {
		s := newSession(t, 24, "main")
		s.start()
		s.read()
		s.waitFor("Score:", 1)
		last := time.Now()
		s.send("q")
		for range 30 {
			start := time.Now()
			s.send("\x1b[A")
			gap = max(gap, time.Since(last))
			last = start
			time.Sleep(30 * time.Millisecond)
		}
		s.waitForExit()
		s.checkRestored()
		if n := s.inputLeft(); n != 0 {
			problem = fmt.Sprintf("%d bytes are left for the shell", n)
		}
		return problem, gap
	})
}

// After q the game still discards input for a moment. A suspend comes too late
// then, but a fatal signal doesn't have to wait.
func TestSignalRightAfterQuit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		sig   syscall.Signal
		after time.Duration
		want  string
	}{
		{unix.SIGTSTP, 30 * time.Millisecond, "[status 0]"},
		{unix.SIGTSTP, 50 * time.Millisecond, "[status 0]"},
		{unix.SIGTSTP, 70 * time.Millisecond, "[status 0]"},
		{unix.SIGTERM, 50 * time.Millisecond, "[status 143]"},
	} {
		t.Run(fmt.Sprintf("%v after %v", tt.sig, tt.after), func(t *testing.T) {
			t.Parallel()
			retryAfterGap(t, func() (problem string, gap time.Duration) {
				s := newSession(t, 24, "main", "sh", "-mc", `"$0"; echo "[status $?]"`, os.Args[0])
				s.start()
				s.read()
				s.waitFor("Score:", 1)
				game, start := s.job(), time.Now()
				s.send("q")
				time.Sleep(tt.after)
				_ = unix.Kill(game, tt.sig)
				gap = time.Since(start)
				s.waitFor("[status ", 1)
				s.waitForExit()
				s.checkRestored()
				if out := s.output(); !strings.Contains(out, tt.want) {
					problem = fmt.Sprintf("the game ended with %q, want %q", out[strings.LastIndex(out, "[status "):], tt.want)
				}
				return problem, gap
			})
		})
	}
}

// Shorter pastes fit into the terminal's buffers, so the game can be done before
// it has seen all of them.
func TestShortPasteThatQuitsDoesNotReachTheShell(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		size  int
		pause time.Duration // in which the terminal takes no output
	}{{4000, 0}, {4500, 0}, {6000, 0}, {8000, 0}, {6000, 250 * time.Millisecond}} {
		t.Run(fmt.Sprintf("%d bytes, output paused for %v", tt.size, tt.pause), func(t *testing.T) {
			t.Parallel()
			s := newSession(t, 24, "main")
			s.start()
			if tt.pause == 0 {
				s.read()
				s.waitFor("Score:", 1)
			} else {
				s.waitUntil("raw mode", func() bool { return s.settings() != s.before })
			}
			s.send("q" + strings.Repeat("x", tt.size))
			time.Sleep(tt.pause)
			if tt.pause != 0 {
				s.read()
			}
			s.waitForExit()
			s.checkRestored()
			s.checkNothingLeft()
		})
	}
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
	for _, keys := range []string{"aaq", "aa", "AA", "a\x1aaq"} { // Ctrl-Z is only a key on a keyboard
		t.Run(fmt.Sprintf("%q", keys), func(t *testing.T) {
			t.Parallel()
			s := newSession(t, 24, "main")
			s.cmd.Stdin = strings.NewReader(keys)
			s.start()
			s.read()
			s.waitForExit()
			if !s.cmd.ProcessState.Success() {
				t.Errorf("the game ended with %q", s.cmd.ProcessState)
			}
			const score = "Final score: 0\r\n"
			s.waitFor(score, 1)
			if s.output() == score {
				// The keys ended the game before it drew anything, so it never
				// switched to its screen.
				if got := s.settings(); got != s.before {
					t.Errorf("terminal settings are %+v, want %+v", got, s.before)
				}
				return
			}
			s.checkRestored()
			if after := s.shellScreen(); after != score {
				t.Errorf("the shell's screen shows %q, want the final score", after)
			}
		})
	}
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

// Only the keyboard belongs to the foreground. Drawing doesn't need it.
func TestPipedKeysInTheBackground(t *testing.T) {
	t.Parallel()
	s := newSession(t, 24, "main", "sh", "-mc", `"$0" & wait; echo "[done]"`, os.Args[0])
	s.cmd.Stdin = nil
	w, err := s.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	s.start()
	s.read()
	s.waitFor("Score:", 3) // two falls
	if _, err := io.WriteString(w, "q"); err != nil {
		t.Fatal(err)
	}
	s.waitFor("Final score: 0", 1)
	s.waitFor("[done]", 1)
	s.waitForExit()
	s.checkRestored()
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
func runAsJob(t *testing.T) *session { return runJob(t, `"$0"`) }

func newJob(t *testing.T, job string) *session {
	return newSession(t, 24, "main", "sh", "-mc",
		job+`; echo "[back in the shell]"; read line; fg >/dev/null; echo "[done]"`, os.Args[0])
}

func runJob(t *testing.T, job string) *session {
	s := newJob(t, job)
	s.start()
	s.read()
	s.waitFor("Score:", 1)
	return s
}

func TestSuspendAndResume(t *testing.T) {
	t.Parallel()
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

			before := s.output()
			time.Sleep(time.Second) // two falls
			if drawn := s.output()[len(before):]; drawn != "" {
				t.Errorf("drew %q while the shell had the terminal", drawn)
			}
			s.send("\n")
			s.waitFor(altScreenOn, 2)
			resumed := time.Now()
			s.waitUntil("a frame", func() bool { return strings.Count(s.output(), syncEnd) > strings.Count(before, syncEnd) })
			if took := time.Since(resumed); took > 200*time.Millisecond {
				t.Errorf("the screen was redrawn %v after resuming", took)
			}
			rows := pieceRows(s.output())
			last, next := rows[strings.Count(before, "Score:")-1], rows[strings.Count(before, "Score:")]
			if next < last || next > last+1 {
				t.Errorf("the piece was at row %d and is at row %d after resuming", last, next)
			}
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

// A script that started the game stops at once, and then the shell goes on. By
// then the game must have given the terminal back. Whether it has can depend on
// luck, so this tries a few times.
func TestSuspendAScriptThatStartedTheGame(t *testing.T) {
	t.Parallel()
	for i := range 12 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			s := runJob(t, `sh -c '"$0"; echo "[script goes on]"' "$0"`)
			s.send("\x1a")
			s.waitFor("[back in the shell]", 1)
			if out := s.output(); strings.Index(out, altScreenOff) > strings.Index(out, "[back in the shell]") ||
				!strings.Contains(out, altScreenOff) {
				t.Error("the shell went on before the game left its screen")
			}
			s.checkRestored()
			if strings.Contains(s.output(), "[script goes on]") {
				t.Error("the script was not suspended")
			}
			// A key pressed in the instant before all of the game's threads have
			// stopped still goes to the game, so press it until it arrives. That
			// doesn't help a game that stopped after it was resumed.
			s.waitUntil("the game to resume", func() bool {
				s.send("\n")
				time.Sleep(50 * time.Millisecond)
				return strings.Count(s.output(), altScreenOn) == 2
			})
			s.send("q")
			s.waitFor("[done]", 1)
			s.waitForExit()
			s.checkRestored()
			if !strings.Contains(s.output(), "[script goes on]") {
				t.Error("the script did not go on after the game")
			}
		})
	}
}

// If the shell resumes the job while the game is still leaving its screen, the
// game must not stop itself afterwards, since nobody would resume it again.
func TestResumedBeforeItStopped(t *testing.T) {
	t.Parallel()
	s := newJob(t, `"$0"`)
	s.stall(true) // so that leaving takes as long as the test wants
	game := s.job()
	for _, sig := range []syscall.Signal{unix.SIGTSTP, unix.SIGCONT} {
		_ = unix.Kill(game, sig)
		time.Sleep(50 * time.Millisecond)
	}
	s.read()
	s.waitFor(altScreenOn, 2)
	s.send("q")
	s.waitFor("Final score:", 1)
	if out, _, _ := strings.Cut(s.output(), "Final score:"); strings.Contains(out, "[back in the shell]") {
		t.Error("the game stopped after it had been resumed")
	}
}

// pieceRows returns the row of the first piece cell in each frame.
func pieceRows(output string) (rows []int) {
	for _, frame := range strings.Split(output, "Score:")[1:] {
		frame, _, _ = strings.Cut(frame, syncEnd)
		end := strings.IndexAny(frame, "🟥🟩🟨🟦🟪🟧🟫")
		rows = append(rows, strings.Count(frame[:max(end, 0)], "\033[B"))
	}
	return rows
}

// The shell's kill command resumes a stopped job so that it can end. The game
// is then in the background, where touching the terminal stops it again.
func TestKillWhileStopped(t *testing.T) {
	t.Parallel()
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

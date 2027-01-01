//go:build linux || darwin

package Objects

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// Linux has two ways to find out, so it can check the one for the BSDs too.
func TestSuspendIgnored(t *testing.T) {
	if os.Getenv("TERMTETRIS_TEST_CHILD") == "1" {
		fmt.Println("ignored:", suspendIgnored(), suspendIgnoredWithoutProc())
		return
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip(err)
	}
	for trap, want := range map[string]string{
		"":               "ignored: false false\n",
		`trap "" TSTP; `: "ignored: true true\n",
		`trap "" TTIN; `: "ignored: false false\n",
	} {
		t.Run(fmt.Sprintf("%q", trap), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("sh", "-c", trap+`exec "$0" -test.run="^TestSuspendIgnored$"`, os.Args[0])
			cmd.Env = append(os.Environ(), "TERMTETRIS_TEST_CHILD=1")
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if got := string(out[:min(len(out), len(want))]); got != want {
				t.Errorf("the game says %q, want %q", got, want)
			}
		})
	}
}

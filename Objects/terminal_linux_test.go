package Objects

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// Other systems have only ps to ask. Linux has both, so it can check ps too.
func TestSuspendIgnored(t *testing.T) {
	if os.Getenv("TERMTETRIS_TEST_CHILD") == "1" {
		fmt.Println("ignored:", suspendIgnored(), suspendIgnoredByPs())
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

func TestHasSuspend(t *testing.T) {
	for mask, want := range map[string]bool{ // SIGTSTP is 20 on Linux
		"":                                 false,
		"not a mask":                       false,
		"80000\n":                          true,
		"  00080000\n":                     true,
		"ffffffff00000000":                 false,
		"0000000000080001":                 true,
		"00000000000000000000000000080000": true, // four words, as on NetBSD
		"00000000000800000000000000000000": false,
	} {
		if got := hasSuspend([]byte(mask)); got != want {
			t.Errorf("hasSuspend(%q) = %v, want %v", mask, got, want)
		}
	}
}

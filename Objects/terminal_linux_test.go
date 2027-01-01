package Objects

import "testing"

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

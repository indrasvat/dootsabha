package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnderTempDir(t *testing.T) {
	home, _ := os.UserHomeDir()
	cases := map[string]bool{
		"/tmp/x/repo":                       true,
		"/private/tmp/x":                    true,
		"/var/tmp/repo":                     true,
		filepath.Join(os.TempDir(), "repo"): true,
		filepath.Join(home, ".cache", "wt"): false,
		"/tmpfoo/repo":                      false, // a prefix match is not containment
	}
	for p, want := range cases {
		if got := underTempDir(p) != ""; got != want {
			t.Errorf("underTempDir(%s) = %v, want %v", p, got, want)
		}
	}
}

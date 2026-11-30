package cli

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/indrasvat/dootsabha/internal/core"
)

// warnGrokInTempDir logs one warning when grok is about to run from a
// directory under a temp dir (issue #45). grok's read-only sandbox allows
// writes to /tmp, /var/tmp and the macOS temp dirs by design, so there it can
// change a repository it was only asked to read. Warn level: stderr in text
// mode, silent under --json so stdout stays one document. at is where grok
// runs, when that is not the current directory.
func warnGrokInTempDir(agents []string, at ...string) {
	if !slices.Contains(agents, "grok") {
		return
	}
	cwd, err := os.Getwd()
	if len(at) > 0 {
		cwd, err = at[0], nil
	}
	if err != nil {
		return
	}
	dir := underTempDir(cwd)
	if dir == "" {
		return
	}
	slog.Warn("grok's read-only sandbox can write under temp directories, so it can change this checkout; "+
		"run from a directory outside them", "cwd", cwd, "temp_dir", dir)
}

// underTempDir returns the temp directory that path is inside, or "".
func underTempDir(path string) string {
	real := core.ResolveExisting(filepath.Clean(path))
	for _, t := range []string{os.TempDir(), "/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp", "/private/var/folders"} {
		rt := core.ResolveExisting(filepath.Clean(t))
		if real == rt || strings.HasPrefix(real, rt+string(filepath.Separator)) {
			return t
		}
	}
	return ""
}

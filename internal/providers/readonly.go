package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/indrasvat/dootsabha/internal/core"
)

// inReviewDir runs a review in opts.Dir when it is set: the checkout the
// reviewer reads. A relative binary such as ./tools/codex-wrapper is resolved
// from the caller's directory first, or it would not be found from there.
func inReviewDir(binary string, opts InvokeOptions, runOpts []core.RunOption) (string, []core.RunOption, error) {
	if opts.Dir == "" {
		return binary, runOpts, nil
	}
	if strings.ContainsRune(binary, filepath.Separator) && !filepath.IsAbs(binary) {
		abs, err := filepath.Abs(binary)
		if err != nil {
			return "", nil, fmt.Errorf("resolve %s: %w", binary, err)
		}
		binary = abs
	}
	// GIT_DIR and friends from the caller would point a reviewer's git at the
	// caller's repository instead of the checkout it reads.
	return binary, append(runOpts, core.WithDir(opts.Dir), core.WithoutEnv(core.GitLocationVars...)), nil
}

// Helpers for review mode (InvokeOptions.ReadOnly). Each provider's own Invoke
// says how it maps that onto its CLI; all four were verified live against
// codex 0.172.0, claude 2.1.332, agy 1.5.18 and grok 1.0.92 (issue #44).

// privateFile writes data to a 0600 temp file and returns its path and a
// cleanup. The CLIs that take a file path (codex's and agy's schema, grok's
// prompt) open it themselves, so it must exist until the call returns.
func privateFile(prefix string, data []byte) (string, func(), error) {
	f, err := os.CreateTemp("", "dootsabha-"+prefix+"-")
	if err != nil {
		return "", func() {}, fmt.Errorf("temp file: %w", err)
	}
	path := f.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("temp file: %w", err)
	}
	return path, cleanup, nil
}

// hasJSON reports whether raw holds a JSON value other than null.
func hasJSON(raw []byte) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

// dropFlags removes the named flags from config-supplied flags. valueFlags
// consume their argument (in either `--f v` or `--f=v` form); boolFlags do not.
// A following token that is itself a flag is never taken as a value.
func dropFlags(flags, valueFlags, boolFlags []string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		name, _, hasValue := strings.Cut(flags[i], "=")
		switch {
		case slices.Contains(boolFlags, name):
			continue
		case slices.Contains(valueFlags, name):
			if !hasValue && i+1 < len(flags) && !isFlagToken(flags[i+1]) {
				i++
			}
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

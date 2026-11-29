package providers

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// Review mode (InvokeOptions.ReadOnly) runs an agent so it can read the
// repository but not change it, with the prompt kept off argv. Each provider
// maps that onto its own CLI; the flags below were verified live against
// codex 0.172.0, claude 2.1.332, agy 1.5.18 and grok 1.0.92 (issue #44):
//
//	codex   exec --sandbox read-only, prompt on stdin, --output-schema FILE
//	claude  --permission-mode dontAsk --allowedTools Read,Grep,Glob, prompt on
//	        stdin, --json-schema JSON, answer in .structured_output
//	grok    --sandbox read-only (always), --prompt-file FILE, --json-schema JSON,
//	        answer in the result event's structured_output
//	agy     --mode plan, stream-json input on stdin, --json-schema FILE, answer
//	        in the result event's structured_output. agy has no enforced
//	        read-only mode; the caller checks the working tree instead.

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

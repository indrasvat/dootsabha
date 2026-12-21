package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// ConfigComments maps config keys to human-readable descriptions.
// Used by `config show --commented` to provide inline documentation.
var ConfigComments = map[string]string{
	"providers.claude.binary": "CLI executable name (must be on $PATH)",
	"providers.claude.model":  "Default model for claude invocations",
	"providers.claude.flags":  "Flags passed to every claude invocation",
	"providers.codex.binary":  "CLI executable name (must be on $PATH)",
	"providers.codex.model":   "Default model for codex invocations",
	"providers.codex.flags":   "Flags passed to every codex invocation",
	"providers.agy.binary":    "CLI executable name (must be on $PATH)",
	"providers.agy.model":     "Default model for agy (Antigravity) invocations",
	"providers.agy.flags":     "Flags passed to every agy invocation",
	"providers.grok.binary":   "CLI executable name (must be on $PATH)",
	"providers.grok.model":    "Default model for grok (xAI) invocations",
	"providers.grok.flags":    "Flags passed to every grok invocation (pinned flags are enforced by the provider)",
	"providers.grok.timeout":  "Budget for one grok call; overrides `timeout` (a high-effort review runs past 15m one time in three)",
	"config_source.type":      "Where the base configuration was loaded from",
	"config_source.path":      "Configuration file path when type is file",
	"council.chair":           "Agent that synthesizes final output (fallback: first healthy non-chair)",
	"council.parallel":        "Run dispatch phase in parallel (false = sequential)",
	"council.rounds":          "Number of deliberation rounds (max 5)",
	"timeout":                 "Budget for one agent call; each call in a pipeline gets its own window (e.g. 30s, 5m, 1h; 0 = use the 15m default)",
	"session_timeout":         "Ceiling for a whole pipeline across every agent call (e.g. 30m, 1h; 0 = unbounded)",
}

// Config holds the resolved दूतसभा configuration.
type Config struct {
	Providers      map[string]ProviderConfig
	Council        CouncilConfig
	Timeout        time.Duration
	SessionTimeout time.Duration
	Source         ConfigSource
	v              *viper.Viper // unexported; used by RedactedView
}

// ConfigSource describes where the base configuration came from.
type ConfigSource struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// ProviderConfig holds per-provider settings.
type ProviderConfig struct {
	Binary string
	Model  string
	Flags  []string
	// Timeout is this provider's per-call window from config; 0 means the
	// global timeout applies.
	Timeout time.Duration
	// TimeoutNote is set when a configured global timeout is shorter than this
	// provider's own default and so overrides it. The exit message of a call
	// that runs out of time carries it, so the short budget is not kept silently.
	TimeoutNote string
}

// CouncilConfig holds council deliberation settings.
type CouncilConfig struct {
	Chair    string
	Parallel bool
	Rounds   int
}

// LoadConfig loads configuration from file, env vars, and defaults.
// Merge order: defaults → YAML file → env vars (DOOTSABHA_*) → CLI flags.
// Unknown keys in the YAML file are silently ignored (forward-compatible).
func LoadConfig(cfgFile string) (*Config, error) {
	v := viper.New()
	v.SetEnvPrefix("DOOTSABHA")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	setDefaults(v)

	source := ConfigSource{Type: "built-in"}
	if cfgFile == "" {
		defaultPath, err := defaultConfigPath()
		if err != nil {
			return nil, err
		}
		if defaultPath != "" {
			cfgFile = defaultPath
		}
	}

	if cfgFile != "" {
		source = ConfigSource{Type: "file", Path: cfgFile}
		if err := checkRegularFile(cfgFile); err != nil {
			return nil, err
		}
		v.SetConfigFile(cfgFile)
		v.SetConfigType("yaml")
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read config %q: %w", cfgFile, err)
		}
	}

	// Validate on EVERY path, not only when a file was read. Environment
	// overrides (DOOTSABHA_TIMEOUT, DOOTSABHA_COUNCIL_ROUNDS, …) apply to the
	// built-in defaults too, and viper coerces a bad value to zero just the same.
	if err := validateRawConfig(v); err != nil {
		if cfgFile != "" {
			return nil, fmt.Errorf("invalid config %q: %w", cfgFile, err)
		}
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return buildConfig(v, source), nil
}

// checkRegularFile rejects anything that is not a regular file.
//
// Viper reads the path to EOF, so a character device or FIFO (`--config
// /dev/zero`, or `--config <(gen-config)` fed by an endless producer) never
// returns. A config that cannot be read in bounded time is not a config.
func checkRegularFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("read config %q: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("read config %q: is a directory, expected a regular file", path)
	}
	if !info.Mode().IsRegular() {
		// /dev/null is the conventional "ignore my user config" idiom and reads
		// instantly to EOF. The hazard being guarded against is an UNBOUNDED
		// read (/dev/zero, a FIFO with a live writer), not character devices.
		if isDevNull(path) {
			return nil
		}
		return fmt.Errorf("read config %q: not a regular file (mode %s)", path, info.Mode().Type())
	}
	return nil
}

// validateRawConfig rejects values viper would otherwise coerce to a zero value.
//
// Without this, `timeout: 5 minutes` parses as a YAML string, coerces to 0, and
// silently falls back to the built-in default — the run behaves differently from
// what the file says, with no signal. The exit-code contract reserves 6 for a
// config that is "missing, unreadable, or invalid"; these are invalid.
func validateRawConfig(v *viper.Viper) error {
	keys := []string{"timeout", "session_timeout"}
	for _, name := range collectProviderNames(v) {
		keys = append(keys, "providers."+name+".timeout")
	}
	for _, key := range keys {
		if err := validateDuration(key, v.Get(key)); err != nil {
			return err
		}
	}

	if raw := v.Get("council.rounds"); raw != nil {
		switch raw.(type) {
		case int, int32, int64, float64:
		default:
			return fmt.Errorf("council.rounds: expected a number, got %T", raw)
		}
	}

	if raw := v.Get("providers"); raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("providers: expected a mapping, got %T", raw)
		}
		for name, entry := range m {
			fields, ok := entry.(map[string]any)
			if !ok {
				return fmt.Errorf("providers.%s: expected a mapping, got %T", name, entry)
			}
			// `binary` and `model` are strings. Without this, viper's GetString
			// cast fails silently, the field arrives empty, and the provider
			// substitutes its built-in default — so a mistyped pin runs a
			// DIFFERENT model or binary than the config names, while
			// `config show` still displays what the user wrote. `model:
			// [grok-4.5]` is a plausible typo because the sibling `flags` key IS
			// a list. Exit 6, not a silent fallback (PRD §6.1).
			for _, leaf := range []string{"binary", "model"} {
				raw, present := fields[leaf]
				if !present || raw == nil {
					continue
				}
				if _, ok := raw.(string); !ok {
					return fmt.Errorf("providers.%s.%s: expected a string, got %T", name, leaf, raw)
				}
			}

			// `flags` must be a list of strings. A scalar or mapping silently
			// becomes an empty list, dropping pinned safety flags — and a scalar
			// that survives into argv is a NON-FLAG token, which terminates a
			// stdlib-flag CLI's parsing so `-p <prompt>` is never seen and the
			// prompt is discarded. Exit 6, not a silent fallback (PRD §6.1).
			switch raw := fields["flags"].(type) {
			case nil:
			case []string:
			case []any:
				for i, item := range raw {
					if _, ok := item.(string); !ok {
						return fmt.Errorf("providers.%s.flags[%d]: expected a string, got %T", name, i, item)
					}
				}
			default:
				return fmt.Errorf("providers.%s.flags: expected a list of strings, got %T", name, raw)
			}
		}
	}

	return nil
}

// validateDuration rejects a value viper would coerce to a zero duration.
func validateDuration(key string, raw any) error {
	switch raw := raw.(type) {
	case nil, int:
		return nil
	case string:
		if _, err := time.ParseDuration(raw); err != nil {
			return fmt.Errorf("%s: %q is not a duration (try 30s, 5m, 1h)", key, raw)
		}
		return nil
	default:
		return fmt.Errorf("%s: expected a duration string, got %T", key, raw)
	}
}

// defaultConfigPath returns the standard user config file when it exists.
func defaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil
	}
	path := filepath.Join(home, ".config", "dootsabha", "config.yaml")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat default config %q: %w", path, err)
	}
	return "", nil
}

// setDefaults sets default values for all known configuration keys.
func setDefaults(v *viper.Viper) {
	v.SetDefault("providers.claude.binary", "claude")
	v.SetDefault("providers.claude.model", "claude-opus-4-8")
	v.SetDefault("providers.claude.flags", []string{"--dangerously-skip-permissions", "--no-session-persistence"})
	v.SetDefault("providers.codex.binary", "codex")
	v.SetDefault("providers.codex.model", "gpt-5.5")
	v.SetDefault("providers.codex.flags", []string{"--sandbox", "danger-full-access", "--ephemeral", "--skip-git-repo-check", "-c", "model_reasoning_effort=medium"})
	v.SetDefault("providers.agy.binary", "agy")
	// defaultAgyModel lives in migrate.go — the migration writer and this
	// default MUST agree, so core keeps exactly one copy of the literal.
	v.SetDefault("providers.agy.model", defaultAgyModel)
	v.SetDefault("providers.agy.flags", []string{"--dangerously-skip-permissions"})
	v.SetDefault("providers.grok.binary", "grok")
	v.SetDefault("providers.grok.model", "grok-4.6")
	// Correctness-critical flags (--output-format, --sandbox, --permission-mode, -m,
	// --no-plan) are pinned by the provider and stripped from this list, so only
	// user-tunable settings belong here. Effort is xhigh|high|medium|low as of
	// grok-4.6; "high" is grok's own default and stays दूतसभा's.
	v.SetDefault("providers.grok.flags", []string{"--reasoning-effort", "high"})
	// At high effort one grok review in three runs past 15m (p90 1276 s over
	// 36 real runs, #54): 25m is that p90 plus a margin.
	v.SetDefault("providers.grok.timeout", "25m")
	v.SetDefault("council.chair", "claude")
	v.SetDefault("council.parallel", true)
	v.SetDefault("council.rounds", 1)
	// Sized from real runs (#33): 15m covers 144 of 145 observed agent calls, and
	// 75m lets the longest default pipeline — refine's v1 plus two reviewers, 5
	// calls back to back — run at 15m each without a session warning.
	v.SetDefault("timeout", "15m")
	v.SetDefault("session_timeout", "75m")
}

// defaultProviderNames are the built-in AI providers. Membership here makes a
// provider *known* (so `status` lists it and `--agent <name>` resolves); it does
// NOT enrol it in any default pipeline — council/refine/review defaults are set
// independently in the CLI layer.
var defaultProviderNames = []string{"claude", "codex", "agy", "grok"}

// collectProviderNames returns all provider names: built-ins plus any from config file.
func collectProviderNames(v *viper.Viper) []string {
	seen := make(map[string]bool)
	var names []string
	for _, name := range defaultProviderNames {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if raw := v.Get("providers"); raw != nil {
		if m, ok := raw.(map[string]any); ok {
			for name := range m {
				if !seen[name] {
					seen[name] = true
					names = append(names, name)
				}
			}
		}
	}
	sort.Strings(names)
	return names
}

// buildConfig constructs a Config from the Viper instance.
func buildConfig(v *viper.Viper, source ConfigSource) *Config {
	cfg := &Config{
		Timeout:        v.GetDuration("timeout"),
		SessionTimeout: v.GetDuration("session_timeout"),
		Council: CouncilConfig{
			Chair:    v.GetString("council.chair"),
			Parallel: v.GetBool("council.parallel"),
			Rounds:   v.GetInt("council.rounds"),
		},
		Providers: make(map[string]ProviderConfig),
		Source:    source,
		v:         v,
	}

	globalFrom := configuredAt(v, "timeout", source)
	for _, name := range collectProviderNames(v) {
		pfx := "providers." + name + "."
		pc := ProviderConfig{
			Binary:  v.GetString(pfx + "binary"),
			Model:   v.GetString(pfx + "model"),
			Flags:   v.GetStringSlice(pfx + "flags"),
			Timeout: v.GetDuration(pfx + "timeout"),
		}
		// A built-in provider default yields to a global timeout the user set:
		// their number is kept, and flagged if it is shorter.
		if pc.Timeout > 0 && cfg.Timeout > 0 && globalFrom != "" && configuredAt(v, pfx+"timeout", source) == "" {
			if cfg.Timeout < pc.Timeout {
				pc.TimeoutNote = fmt.Sprintf("%s is shorter than %s's %s default; raise it, or set providers.%s.timeout",
					globalFrom, name, ShortDuration(pc.Timeout), name)
			}
			pc.Timeout = cfg.Timeout
		}
		cfg.Providers[name] = pc
	}

	return cfg
}

// configuredAt says where the user set key ("timeout 10m in <file>",
// "DOOTSABHA_TIMEOUT=10m"), or "" when only the built-in default supplies it.
func configuredAt(v *viper.Viper, key string, source ConfigSource) string {
	env := "DOOTSABHA_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
	if val := os.Getenv(env); val != "" {
		return env + "=" + val
	}
	if source.Path != "" && v.InConfig(key) {
		return fmt.Sprintf("%s %v in %s", key[strings.LastIndex(key, ".")+1:], v.Get(key), source.Path)
	}
	return ""
}

// ShortDuration prints 25m rather than 25m0s.
func ShortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// RedactedView returns the full resolved configuration as a map.
// Sensitive keys (matching *token*, *key*, *secret*, *password*) are replaced
// with "[REDACTED]" unless reveal is true.
func (c *Config) RedactedView(reveal bool) map[string]any {
	raw := c.v.AllSettings()
	// Show the window a provider's calls actually get: a configured global
	// timeout replaces a built-in provider default (see buildConfig).
	if provs, ok := raw["providers"].(map[string]any); ok {
		for name, pc := range c.Providers {
			if entry, ok := provs[name].(map[string]any); ok && pc.Timeout > 0 {
				entry["timeout"] = ShortDuration(pc.Timeout)
			}
		}
	}
	raw["config_source"] = map[string]any{
		"type": c.Source.Type,
		"path": c.Source.Path,
	}
	if reveal {
		return raw
	}
	return redact(raw)
}

// sensitiveKey reports whether a config key name suggests a sensitive value.
func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "key") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "password")
}

// redact recursively replaces values at sensitive keys with "[REDACTED]".
func redact(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if sensitiveKey(k) {
			out[k] = "[REDACTED]"
			continue
		}
		if nested, ok := v.(map[string]any); ok {
			out[k] = redact(nested)
			continue
		}
		out[k] = v
	}
	return out
}

// isDevNull reports whether path is the null device.
func isDevNull(path string) bool {
	return path == os.DevNull
}

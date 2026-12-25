package providers

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// refusedError is the failure of an agent that gave no answer after it was
// refused permission to use tools. It returns nil when nothing was refused.
func refusedError(agent string, tools []string) error {
	slices.Sort(tools)
	tools = slices.Compact(tools)
	if len(tools) == 0 {
		return nil
	}
	return fmt.Errorf("%s was refused permission to use %s, and stopped without an answer", agent, strings.Join(tools, ", "))
}

// refusedTools reads the tool names from a CLI's list of refusals, taking the
// first of keys each entry has. raw is decoded here, not with the envelope, so
// a change in its shape cannot cost a good answer.
func refusedTools(raw json.RawMessage, keys ...string) []string {
	var entries []map[string]any
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var tools []string
	for _, e := range entries {
		for _, k := range keys {
			if name, _ := e[k].(string); name != "" {
				tools = append(tools, name)
				break
			}
		}
	}
	return tools
}

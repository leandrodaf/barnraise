package config

import (
	"reflect"
	"sort"

	"gopkg.in/yaml.v3"
)

// ownerSections are the parts of barnraise.yaml that widen what an agent or
// the daemon may do on the machine: what the sandbox and the hooks let
// through, the container, the programs the daemon runs as its own user
// (plugins, MCP servers, webhooks), the network and the credentials it
// reaches. Everything else in the file (checks, flows, scheduling, roles,
// prompts) an agent may change on its branch like any other file.
var ownerSections = []string{"policy", "sandbox", "container", "plugins", "egress", "providers", "mcp", "webhooks", "tracker"}

// OwnerSectionChanges names the owner-only sections that differ between two
// versions of a barnraise.yaml, and the checks whose sandbox profile changed
// (a check with sandbox: none runs unconfined). A file that does not parse is
// reported whole: nothing in it can be told apart.
func OwnerSectionChanges(before, after []byte) []string {
	var a, b map[string]any
	if err := yaml.Unmarshal(before, &a); err != nil {
		return []string{"barnraise.yaml (does not parse)"}
	}
	if err := yaml.Unmarshal(after, &b); err != nil {
		return []string{"barnraise.yaml (does not parse)"}
	}
	var out []string
	for _, k := range ownerSections {
		if !reflect.DeepEqual(a[k], b[k]) {
			out = append(out, k)
		}
	}
	ca, _ := a["checks"].(map[string]any)
	cb, _ := b["checks"].(map[string]any)
	names := map[string]bool{}
	for n := range ca {
		names[n] = true
	}
	for n := range cb {
		names[n] = true
	}
	var checks []string
	for n := range names {
		if !reflect.DeepEqual(sandboxOf(ca[n]), sandboxOf(cb[n])) {
			checks = append(checks, "checks."+n+".sandbox")
		}
	}
	sort.Strings(checks)
	return append(out, checks...)
}

func sandboxOf(v any) any {
	if m, ok := v.(map[string]any); ok {
		return m["sandbox"]
	}
	return nil
}

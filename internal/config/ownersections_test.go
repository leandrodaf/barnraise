package config

import (
	"reflect"
	"testing"
)

func TestOwnerSectionChanges(t *testing.T) {
	base := []byte("project: x\nchecks:\n  gate: {run: make check}\nsandbox:\n  ports: [8081]\n")
	cases := []struct {
		name  string
		after string
		want  []string
	}{
		{"a check's command is the agent's", "project: x\nchecks:\n  gate: {run: make check-all}\n  device: {run: make device}\nsandbox:\n  ports: [8081]\n", nil},
		{"the sandbox is the owner's", "project: x\nchecks:\n  gate: {run: make check}\nsandbox:\n  ports: [8081, 22]\n", []string{"sandbox"}},
		{"a plugin is the owner's", "project: x\nchecks:\n  gate: {run: make check}\nsandbox:\n  ports: [8081]\nplugins:\n  - {name: p, command: sh}\n", []string{"plugins"}},
		{"a check run unconfined is the owner's", "project: x\nchecks:\n  gate: {run: make check, sandbox: none}\nsandbox:\n  ports: [8081]\n", []string{"checks.gate.sandbox"}},
		{"an unreadable file is the owner's", "project: [x\n", []string{"barnraise.yaml (does not parse)"}},
	}
	for _, c := range cases {
		if got := OwnerSectionChanges(base, []byte(c.after)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

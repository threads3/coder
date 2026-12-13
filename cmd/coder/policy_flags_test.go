package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/threads3/coder/internal/workspace"
)

func TestPolicySnapshotLayersUserDefaultThenExplicitFiles(t *testing.T) {
	state := coderTestRoot(t)
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(state, "policy.json"), `{"version":1,"tool_rules":[{"tool":"bash","decision":"allow","commands":["go test"]}],"file_rules":[{"decision":"deny","operations":["read"],"paths":["generated/**"]}]}`)
	explicit := filepath.Join(coderTestRoot(t), "project-policy.json")
	write(explicit, `{"version":1,"file_rules":[{"decision":"allow","operations":["read"],"paths":["generated/**"]}]}`)

	flags := &policyFlags{files: policyFilesFlag{explicit}}
	raw, err := flags.snapshot(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Version   int `json:"version"`
		ToolRules []struct {
			Tool string `json:"tool"`
		} `json:"tool_rules"`
		FileRules []struct {
			Decision string   `json:"decision"`
			Paths    []string `json:"paths"`
		} `json:"file_rules"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Version != 1 || len(decoded.ToolRules) != 1 || decoded.ToolRules[0].Tool != "bash" ||
		len(decoded.FileRules) != 2 || decoded.FileRules[0].Decision != "allow" || decoded.FileRules[1].Decision != "deny" ||
		decoded.FileRules[0].Paths[0] != "generated/**" {
		t.Fatalf("unexpected merged snapshot: %s", raw)
	}
}

func TestPolicySnapshotIgnoresProjectFileUnlessExplicit(t *testing.T) {
	state := coderTestRoot(t)
	repoPolicy := filepath.Join(coderTestRoot(t), "policy.json")
	if err := os.WriteFile(repoPolicy, []byte(`{"version":1,"tool_rules":[{"tool":"bash","decision":"deny"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := (&policyFlags{}).snapshot(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 {
		t.Fatalf("project-shaped policy was loaded implicitly: %s", raw)
	}
}

func TestTaskConfigRoundTripsPolicySnapshot(t *testing.T) {
	raw := json.RawMessage(`{"version":1,"tool_rules":[{"tool":"bash","decision":"deny"}]}`)
	w := workspace.Workspace{Policy: append(json.RawMessage(nil), raw...)}
	cfg, err := taskConfig(coderTestRoot(t), w)
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.Policy) != string(raw) {
		t.Fatalf("policy %s, want %s", cfg.Policy, raw)
	}
	w.Policy[1] = 'X'
	if string(cfg.Policy) != string(raw) {
		t.Fatalf("task config shares mutable policy bytes: %s", cfg.Policy)
	}
}

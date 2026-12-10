package safety

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseValidatesAndPreservesRuleOrder(t *testing.T) {
	p, err := Parse(json.RawMessage(`{
		"version": 1,
		"tool_rules": [
			{"tool":"bash","decision":"allow","commands":["go test","git status"]},
			{"tool":"bash:git_discard","decision":"deny"}
		],
		"file_rules": [
			{"decision":"allow","operations":["read"],"paths":[".env.example"]},
			{"decision":"ask","operations":["read","write"],"paths":["secrets/**"]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.ToolRules) != 2 || len(p.FileRules) != 2 || p.FileRules[0].Paths[0] != ".env.example" {
		t.Fatalf("unexpected policy: %+v", p)
	}
	if got := p.ToolRules[0].Commands; len(got) != 2 || got[0] != "go test" {
		t.Fatalf("commands did not round trip: %+v", got)
	}
}

func TestParseRejectsAmbiguousOrUnsafeRules(t *testing.T) {
	tests := []struct {
		name, raw, want string
	}{
		{"unknown field", `{"tool_rules":[],"typo":true}`, "unknown field"},
		{"bad version", `{"version":2}`, "unsupported policy version"},
		{"bad decision", `{"tool_rules":[{"tool":"bash","decision":"permit"}]}`, "unsupported decision"},
		{"commands on deny", `{"tool_rules":[{"tool":"bash","decision":"deny","commands":["rm"]}]}`, "only valid with decision allow"},
		{"absolute file rule", `{"file_rules":[{"decision":"deny","operations":["read"],"paths":["/etc/passwd"]}]}`, "relative to the workspace"},
		{"escaping file rule", `{"file_rules":[{"decision":"deny","operations":["read"],"paths":["../secret"]}]}`, "parent directory segments"},
		{"empty operations", `{"file_rules":[{"decision":"deny","operations":[],"paths":["x"]}]}`, "at least one operation"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse(json.RawMessage(test.raw))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestSensitiveWorkspaceFile(t *testing.T) {
	sensitive := []string{
		".env", ".env.local", "services/api/.env.production",
		"keys/id_rsa", "keys/cert.pem", "keys/private.key", "keys/store.p12", "keys/blob.pfx",
		".aws/credentials", "nested/.kube/config", "nested/.docker/config.json",
		".netrc", "nested/.npmrc", ".pypirc", ".git-credentials",
	}
	for _, path := range sensitive {
		if !SensitiveWorkspaceFile(path) {
			t.Errorf("%s was not classified sensitive", path)
		}
	}
	ordinary := []string{
		".env.example", "nested/.env.sample", ".env.template",
		"keys/public.pub", "config.json", "nested/credentials", "src/key.go", "README.md",
	}
	for _, path := range ordinary {
		if SensitiveWorkspaceFile(path) {
			t.Errorf("%s was unexpectedly classified sensitive", path)
		}
	}
}

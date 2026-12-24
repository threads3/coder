package t3

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/pagecheck"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/tool"
)

func TestPageCheckRequiresSeparatePermission(t *testing.T) {
	spec := (workspaceFiles{}).pageTool(pagecheck.Runner{}).Spec()
	if spec.Name != "check_page" || spec.Effect != tool.EffectExternalWrite {
		t.Fatalf("wrong approval boundary: %s, %s", spec.Name, spec.Effect)
	}
	allow := []policy.Rule{{Tool: "check_page", Decision: policy.DecisionAllow}}
	for _, tc := range []struct {
		mode  policy.Mode
		rules []policy.Rule
		want  policy.Decision
	}{
		{policy.ModeSuggest, nil, policy.DecisionAsk},
		{policy.ModeAutoEdit, nil, policy.DecisionAsk},
		{policy.ModeAutoEdit, allow, policy.DecisionAllow},
		{policy.ModePlan, allow, policy.DecisionDeny},
		{policy.ModeAutoEdit, []policy.Rule{{Tool: "check_page", Decision: policy.DecisionDeny}}, policy.DecisionDeny},
	} {
		got := policy.Evaluate(policy.Config{Mode: tc.mode, Rules: tc.rules}, spec, nil, policy.Env{})
		if got != tc.want {
			t.Fatalf("mode %s, rules %+v: got %s want %s", tc.mode, tc.rules, got, tc.want)
		}
	}
}

func TestPageCheckHonorsEachFilePolicyBeforeLaunch(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"index.html": []byte("<p>Local</p>"), "app.js": []byte("void 0"),
		"invalid.js": {0xff}, "large.js": make([]byte, pagecheck.MaxBytes),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	files := workspaceFiles{workdir: dir}
	reject := func(ctx context.Context, f workspaceFiles, asset, reason string) {
		t.Helper()
		raw, err := json.Marshal(pagecheck.Input{Path: "index.html", Assets: []string{asset}})
		if err != nil {
			t.Fatal(err)
		}
		res, err := f.pageTool(pagecheck.Runner{}).Execute(ctx, tool.Call{Input: raw, Workdir: dir})
		if err != nil || !res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, reason) {
			t.Fatalf("asset %q, expected %q, got %+v, %v", asset, reason, res.Content, err)
		}
	}
	ctx := t.Context()
	hidden := filepath.Join(dir, "app.js")
	input := json.RawMessage(`{"path":"index.html","assets":["app.js"]}`)
	res, err := files.pageTool(pagecheck.Runner{}).Execute(ctx, tool.Call{Input: input, Workdir: dir, HiddenPaths: []string{hidden}})
	if err != nil || !res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, "file policy") {
		t.Fatalf("hidden asset reached browser: %+v, %v", res, err)
	}
	for _, decision := range []policy.Decision{policy.DecisionDeny, policy.DecisionAsk} {
		f := files
		f.rules = []policy.Rule{{Tool: "read_file", Decision: decision}}
		reject(ctx, f, "app.js", "file policy")
		f.rules = nil
		f.permissions = []deep.Permission{{Operations: []deep.Operation{deep.OpRead}, Paths: []string{workspacePermissionPattern(dir, "app.js")}, Ask: decision == policy.DecisionAsk, Deny: decision == policy.DecisionDeny}}
		reject(ctx, f, "app.js", "file policy")
	}
	if err := os.Symlink("app.js", filepath.Join(dir, "alias.js")); err == nil {
		reject(ctx, files, "alias.js", "no symlinks")
	}
	reject(ctx, files, "invalid.js", "UTF-8")
	reject(ctx, files, "missing.js", "regular file")
	reject(ctx, files, "large.js", "size limit")
	reject(ctx, files, "../app.js", "workspace-root")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	reject(cancelled, files, "app.js", "context canceled")
}

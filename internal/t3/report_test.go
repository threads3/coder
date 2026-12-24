package t3

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/policy"
)

func TestReportFilesOnlyCreateNewPermittedReports(t *testing.T) {
	dir := t.TempDir()
	f := workspaceFiles{workdir: dir}
	in := tableReportInput{Title: "Report", Detail: "detail.csv", Path: "report.html", Summary: "summary.tsv", FilterBy: "region"}
	for name, data := range map[string]string{"detail.csv": "id,region\n0001,south\n", "summary.tsv": "region\tcount\nsouth\t1\n", "blocked.csv": "id,secret\n1,redacted\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if text, err := f.create(t.Context(), in); err != nil || !strings.Contains(text, "1 detail rows") {
		t.Fatalf("%s %v", text, err)
	}
	before, err := os.ReadFile(filepath.Join(dir, in.Path))
	if err != nil || !strings.Contains(string(before), "0001") {
		t.Fatalf("missing report %v", err)
	}
	in.Title = "Do not overwrite"
	if _, err := f.create(t.Context(), in); err == nil {
		t.Fatal("replaced an existing report")
	}
	after, err := os.ReadFile(filepath.Join(dir, in.Path))
	if err != nil || string(before) != string(after) {
		t.Fatal("existing bytes changed")
	}
	in.Path = "next.html"
	try := func(name string, files workspaceFiles, input tableReportInput) {
		t.Helper()
		if _, err := files.create(t.Context(), input); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	for _, bad := range []string{"../a.html", "sub/a.html", "/tmp/report.html", ".git/a.html", ".env.html", "a.txt", `file:stream.html`, `a\b.html`} {
		cp := in
		cp.Path = bad
		try(bad, f, cp)
	}
	if err := os.Symlink("blocked.csv", filepath.Join(dir, "alias.csv")); err == nil {
		cp := in
		cp.Summary = "alias.csv"
		try("symlink input", f, cp)
	}
	for _, op := range []deep.Operation{deep.OpRead, deep.OpWrite} {
		copy := f
		copy.permissions = []deep.Permission{{Paths: []string{workspacePermissionPattern(dir, "*")}, Operations: []deep.Operation{op}, Ask: true}}
		try("file approval", copy, in)
	}
	for _, name := range []string{"read_file", "write_file"} {
		for _, decision := range []policy.Decision{policy.DecisionAsk, policy.DecisionDeny} {
			copy := f
			copy.rules = []policy.Rule{{Tool: name, Decision: decision}}
			try(name, copy, in)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, in.Path)); !os.IsNotExist(err) {
		t.Fatal("rejected operation left an output")
	}
}

func TestReportUsesOrdinaryWorkspaceApproval(t *testing.T) {
	for _, mode := range []string{"ask", "plan", "auto", "deny"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "data.csv"), []byte("id,store\n01,West"), 0600); err != nil {
				t.Fatal(err)
			}
			var rules json.RawMessage
			approval := mode
			if mode == "deny" {
				approval = "auto"
				rules = json.RawMessage(`{"version":1,"tool_rules":[{"tool":"create_table_report","decision":"deny"}]}`)
			}
			var calls atomic.Int32
			s := safetyFixture(t, dir, rules, approval, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				if calls.Add(1) == 1 {
					sseTool(w, "create-report", "create_table_report", `{"path":"overview.html","title":"Overview","detail":"data.csv","filter_by":"store"}`)
					return
				}
				sseReply(w, map[string]any{"content": "finished"}, "stop")
			})
			r, err := s.Run(t.Context(), "report-"+mode, "Make a report", func(Event) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(filepath.Join(dir, "overview.html"))
			if (statErr == nil) != (mode == "auto") || (r.Status == NeedsApproval) != (mode == "ask") {
				t.Fatalf("mode %s: %v %v, calls %+v", mode, r.Status, statErr, r.ToolCalls)
			}
		})
	}
}

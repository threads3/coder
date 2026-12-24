package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/workspace"
)

// C29/C11: the list-level artifact file projection and the detail-level file
// sizes both feed operator-facing search and byte reconciliation. These tests
// pin the honest-degradation rules: missing metadata yields nothing, hostile
// entries never escape the worktree, and sizes reconcile with the served file.
func TestServiceArtifactFileNamesReadsBoundedDeliveredList(t *testing.T) {
	state := coderTestRoot(t)
	taskID := "task-artifactnames"
	dir, err := workspace.TaskDir(state, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(workspace.PatchArtifact{Files: []string{"weekly.csv", "rate.py", "docs/report.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "patch.json"), metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	names := serviceArtifactFileNames(state, taskID, 30, nil)
	if len(names) != 3 || names[0] != "weekly.csv" || names[2] != "docs/report.md" {
		t.Fatalf("artifact file names %#v", names)
	}
	if bounded := serviceArtifactFileNames(state, taskID, 2, nil); len(bounded) != 2 {
		t.Fatalf("bounded names %#v, want 2", bounded)
	}
	if names := serviceArtifactFileNames(state, taskID, 1, []string{"weekly.csv", "rate.py"}); len(names) != 1 || names[0] != "docs/report.md" {
		t.Fatalf("expected output names before truncation, got %#v", names)
	}
	if missing := serviceArtifactFileNames(state, "task-does-not-exist", 30, nil); missing != nil {
		t.Fatalf("missing task names %#v, want nil", missing)
	}
}

func TestServiceWorkspaceFileSizesConfinedAndExact(t *testing.T) {
	state := coderTestRoot(t)
	repo := coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "base.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("a,b,c\n1,2,3\n")
	if err := os.WriteFile(filepath.Join(item.Path, "weekly.csv"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sizes := serviceWorkspaceFileSizes(item, []string{"weekly.csv", "missing.txt", "../escape", "../weekly.csv", "/weekly.csv", "other/../weekly.csv", ".git/config"})
	if sizes["weekly.csv"] != int64(len(content)) {
		t.Fatalf("weekly.csv size %d, want %d (sizes %#v)", sizes["weekly.csv"], len(content), sizes)
	}
	for _, hostile := range []string{"missing.txt", "../escape", "../weekly.csv", "/weekly.csv", "other/../weekly.csv", ".git/config"} {
		if _, ok := sizes[hostile]; ok {
			t.Fatalf("hostile or missing entry %q produced a size: %#v", hostile, sizes)
		}
	}
	if none := serviceWorkspaceFileSizes(item, nil); none != nil {
		t.Fatalf("empty name list sizes %#v, want nil", none)
	}
}

// C10: type-aware validation of delivered files. The contract under test is
// deliberately structural — CSV column consistency, JSON parseability, magic
// bytes — because semantic correctness belongs to the evidence artifact and
// execution never counts as validation here.
func TestValidateServiceFileBytes(t *testing.T) {
	cases := []struct {
		kind   string
		data   string
		valid  bool
		detail string
	}{
		{"csv", "a,b\n1,2\n3,4\n", true, "3 rows × 2 columns, consistent"},
		{"csv", "a,b\n1,2,3\n", false, "row 2 has 3 columns, expected 2"},
		{"csv", "", false, "no rows"},
		{"csv", "a,\"unterminated\n", false, "parse error"},
		{"tsv", "a\tb\n1\t2\n", true, "2 rows × 2 columns, consistent"},
		{"json", `{"a": 1}`, true, "parses as JSON"},
		{"json", `{"a":`, false, "invalid JSON"},
		{"jsonl", "{\"name\":1}\n{\"name\":2}\n", true, "2 JSON records"},
		{"jsonl", "{\"name\":1}\r\n3\n", true, "2 JSON records"},
		{"jsonl", "{\"name\":1}\n\n", false, "invalid JSON at line 2"},
		{"jsonl", "", false, "no rows"},
		{"jsonl", "\"\xff\"\n", false, "not valid UTF-8"},
		{"markdown", "# title\n", true, "readable UTF-8 text"},
		{"markdown", "   \n", false, "file is empty"},
		{"text", "plain words\n", true, "readable UTF-8 text"},
		{"png", "\x89PNG\r\n\x1a\nrest", true, "valid png header"},
		{"png", "not a png image", false, "missing png magic header"},
		{"jpeg", "\xff\xd8\xff\xe0rest", true, "valid jpeg header"},
		{"pdf", "%PDF-1.7 rest", true, "valid pdf header"},
		{"zip", "PK\x03\x04rest", true, "valid zip header"},
	}
	for _, tc := range cases {
		got := validateServiceFileBytes(tc.kind, []byte(tc.data))
		if got.Valid != tc.valid {
			t.Errorf("%s %q: valid=%v want %v (detail %q)", tc.kind, tc.data, got.Valid, tc.valid, got.Detail)
			continue
		}
		if tc.detail != "" && !strings.Contains(got.Detail, tc.detail) {
			t.Errorf("%s %q: detail %q missing %q", tc.kind, tc.data, got.Detail, tc.detail)
		}
	}
	got := validateServiceFileBytes("markdown", []byte{0xff, 0xfe})
	if got.Valid || got.Detail != "not valid UTF-8 text" {
		t.Errorf("invalid utf8 markdown: %+v", got)
	}
}

// Code files and unknown extensions have no validation contract: execution
// evidence already covers code, and inventing a syntax-only verdict would
// teach reviewers to trust the weaker signal.
func TestServiceFileValidationTypeScope(t *testing.T) {
	for _, name := range []string{"rate.py", "main.go", "app.js", " Makefile ", "archive.tar.gz"} {
		if kind := serviceFileValidationType(strings.TrimSpace(name)); kind != "" {
			t.Errorf("%q validation type %q, want none", name, kind)
		}
	}
	for name, want := range map[string]string{"weekly.csv": "csv", "data.TSV": "tsv", "out.json": "json", "many.jsonl": "jsonl", "many.ndjson": "jsonl", "README.md": "markdown", "chart.PNG": "png"} {
		if kind := serviceFileValidationType(name); kind != want {
			t.Errorf("%q validation type %q, want %q", name, kind, want)
		}
	}
}

func TestServiceWorkspaceFileValidationsConfined(t *testing.T) {
	state := coderTestRoot(t)
	repo := coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "base.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "weekly.csv"), []byte("a,b\n1,2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "broken.csv"), []byte("a,b\n1,2,3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	validations := serviceWorkspaceFileValidations(item, []string{"weekly.csv", "broken.csv", "rate.py", "../escape.csv", "../weekly.csv", "other/../weekly.csv", "/weekly.csv", "nested/.GIT/config", ".git/config"})
	if !validations["weekly.csv"].Valid {
		t.Fatalf("weekly.csv should validate: %+v", validations["weekly.csv"])
	}
	if validations["broken.csv"].Valid {
		t.Fatalf("broken.csv must not validate: %+v", validations["broken.csv"])
	}
	for _, absent := range []string{"rate.py", "../escape.csv", "../weekly.csv", "other/../weekly.csv", "/weekly.csv", "nested/.GIT/config", ".git/config"} {
		if _, ok := validations[absent]; ok {
			t.Fatalf("%q must not produce a validation row: %#v", absent, validations)
		}
	}
}

func TestFileValidationLimitIsNotAnInvalidVerdict(t *testing.T) {
	data := make([]byte, serviceFileValidationCap+1)
	if verdict := validateServiceFileBytes("csv", data); !verdict.Unchecked || verdict.Valid {
		t.Fatalf("unexpected oversized verdict %+v", verdict)
	}
	if !serviceFilePath("folder/a.b.csv") || serviceFilePath("folder/.Git/a.b.csv") || serviceFilePath("x//b.txt") {
		t.Fatal("workspace paths must preserve their identity")
	}
}

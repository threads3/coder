package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestBundlePaths(t *testing.T) {
	for _, bad := range []string{".", "..", "/x", "a//x", "a/../b", "a/.git/config", "a/.hidden", "C:folder", `a\b`, "a\nbad", "a\u202eb", "a\u0000b", "con.txt", "aux", "NUL .txt", "lpt1.txt", "foo.", "foo ", "ＡＵＸ.txt", "A／B", "COM¹.log", strings.Repeat("a", 256)} {
		if portableOutputPath(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	item := workspace.Workspace{
		Path: coderTestRoot(t), InputFiles: []string{"notes.txt"},
		Policy: json.RawMessage(`{"version":1,"file_rules":[{"decision":"deny","operations":["read"],"paths":["blocked.csv"]}]}`),
	}
	paths := []string{"index.html", "a b/样例[1].csv", "notes.TXT", "blocked.csv", "id_rsa", "key.pem", "same.csv", "SAME.csv", "Å", "A\u030a", "parent", "Parent/child.txt", ".env.prod", "dir/.env", "double", "double"}
	if result := bundlePaths(item, paths); !slices.Equal(result, paths[:2]) {
		t.Fatalf("eligible paths = %q", result)
	}
	item.Policy = json.RawMessage(`{"bad":"policy"}`)
	if len(bundlePaths(item, paths)) != 0 {
		t.Fatal("bad policy allowed bulk reads")
	}
}

func TestBundleLimits(t *testing.T) {
	files := map[string]workspace.SnapshotOutput{"a": {Size: 8 << 20}, "b": {Size: 8 << 20}, "c": {Size: 8 << 20}, "d": {Size: 8 << 20}, "e": {Size: 1}}
	allowed := func(paths ...string) bool { return (bundleSelection{Paths: paths}).valid(files) }
	if !allowed("a", "b", "c", "d") || allowed("a", "b", "c", "d", "e") || allowed() || allowed("a", "a") || allowed("missing") {
		t.Fatal("wrong archive selection limits")
	}
	if raw, err := encodeBundle(t.Context(), []string{"a"}, files); err == nil || len(raw) != 0 {
		t.Fatal("missing blob returned an archive")
	}
}

func TestSavedOutputBundle(t *testing.T) {
	ctx := t.Context()
	state := coderTestRoot(t)
	repo := provisionTestRepo(t, coderTestRoot(t), "project")
	item, err := workspace.Prepare(ctx, repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.Thread = t3.ServiceThreadID(item.ID)
	item.InputFiles = []string{"input.txt"}
	item.SessionBackend = workspace.SessionBackendSharedSQL
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		file := filepath.Join(item.Path, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("site/index.html", "<p>v1</p>")
	write("site/data/结果[1].bin", "\x00\x01\xff\n")
	write("input.txt", "operator attachment")
	write("temp.key", "private fixture")
	if err := os.Symlink("index.html", filepath.Join(item.Path, "site", "alias.html")); err != nil {
		t.Fatal(err)
	}
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()
	snapshot := func(turn string) string {
		t.Helper()
		checkpoint, err := t3.CreateCheckpoint(ctx, item.Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.RecordTurnSnapshot(ctx, t3.ServiceTurnSnapshot{Task: item.ID, Thread: item.Thread, BoundaryEntry: turn, Checkpoint: checkpoint}); err != nil {
			t.Fatal(err)
		}
		ref, _, _, err := t3.CheckpointRefs(checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	first := snapshot("first")
	write("site/index.html", "<p>v2</p>")
	second := snapshot("second")
	write("sample.txt", "changed after second turn\n")
	if _, err := workspace.WritePatchArtifact(ctx, state, item); err != nil {
		t.Fatal(err)
	}
	write("site/index.html", "uncommitted latest content")
	endpoint := api.URL + "/coder/v1/tasks/" + item.ID + "/bundle"
	request := func(method, query, token string, body any, want int) []byte {
		t.Helper()
		status, data := serviceControlRequest(t, api.Client(), method, endpoint+query, token, body)
		if status != want {
			t.Fatalf("%s %s got %d, want %d: %.170q", method, query, status, want, data)
		}
		return data
	}
	const token = "control-token"
	request("GET", "?turn=first", "", nil, 401)
	request("POST", "?turn=first", "", nil, 401)
	request("GET", "", token, nil, 400)
	request("GET", "?turn=HEAD", token, nil, 404)
	request("GET", "?turn=first&turn=second", token, nil, 400)
	var plan bundleManifest
	if err := json.Unmarshal(request("GET", "?turn=first", token, nil, 200), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 2 || plan.Revision == "" || plan.Omitted < 3 {
		t.Fatalf("unexpected saved outputs %+v", plan)
	}
	chosen := bundleSelection{Revision: plan.Revision, Paths: []string{"site/index.html", "site/data/结果[1].bin"}}
	for _, bad := range []string{"sample.txt", "input.txt", "site/alias.html", "temp.key", "../file", "unlisted", "site/index.html"} {
		invalid := bundleSelection{Revision: plan.Revision, Paths: []string{"site/index.html", bad}}
		request("POST", "?turn=first", token, invalid, 400)
	}
	request("POST", "?turn=second", token, chosen, 409)
	raw := request("POST", "?turn=first", token, chosen, 200)
	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if len(archive.File) != 2 {
		t.Fatalf("zip entries %d", len(archive.File))
	}
	for i, expected := range []string{"<p>v1</p>", "\x00\x01\xff\n"} {
		entry := archive.File[i]
		if entry.Name != chosen.Paths[i] || !entry.Mode().IsRegular() {
			t.Fatalf("wrong entry %v", entry.FileHeader)
		}
		file, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(file)
		file.Close()
		if err != nil || string(data) != expected {
			t.Fatalf("%s: %q, %v", entry.Name, data, err)
		}
	}
	// Even a same-size replacement must expire an earlier review. The
	// already prepared object must still return the original bytes.
	_, saved, err := item.SnapshotOutputs(ctx, first, chosen.Paths)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, item.Path, "update-ref", first, second)
	request("POST", "?turn=first", token, chosen, 409)
	if data, err := saved[chosen.Paths[0]].Read(ctx); err != nil || data != "<p>v1</p>" {
		t.Fatalf("pinned output %q err=%v", data, err)
	}
}

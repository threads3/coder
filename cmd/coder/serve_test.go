package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestValidateLoopbackAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:7788", "[::1]:7788", "localhost:7788"} {
		if err := validateLoopbackAddr(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{":7788", "0.0.0.0:7788", "192.168.1.10:7788"} {
		if err := validateLoopbackAddr(addr); err == nil {
			t.Errorf("%s unexpectedly accepted", addr)
		}
	}
}

func TestEnsureServiceTokenRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service-token")
	first, err := ensureServiceToken(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ensureServiceToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || len(first) != 64 {
		t.Fatalf("token length/persistence mismatch")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode %o", info.Mode().Perm())
	}
}

func TestServiceWorkspacesExportsRecordedTask(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	w, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	w.Model = "openai:fixture"
	w.ApprovalMode = "auto"
	w.SessionBackend = workspace.SessionBackendSharedSQL
	w.Thread = t3.ServiceThreadID(w.ID)
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}

	workspaces, warnings := serviceWorkspaces(t.Context(), state)
	if len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	if len(workspaces) != 1 {
		t.Fatalf("workspaces %#v", workspaces)
	}
	got := workspaces[0]
	if got.Name != w.ID || got.Lock == nil || got.Reload == nil || got.Config.SessionStorePath != "" || got.Config.Workdir != w.Path || got.Config.AgentName != w.ID {
		t.Fatalf("workspace export %+v", got)
	}
	w.ApprovalMode = "plan"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	reloaded, err := got.Reload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ApprovalMode != "plan" {
		t.Fatalf("reloaded approval mode %q", reloaded.ApprovalMode)
	}
	unlock, err := got.Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureServiceTokenRejectsNonRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service-token")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureServiceToken(path); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("err %v", err)
	}
}

func TestValidateServiceTokenLocationRejectsExportedWorkspace(t *testing.T) {
	workdir := t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(workdir, "operator-token")
	if err := os.WriteFile(inside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspaces := []t3.ServiceWorkspace{{Name: "task-token", Config: t3.Config{Workdir: workdir}}}
	if err := validateServiceTokenLocation(inside, workspaces); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("inside token err %v", err)
	}
	outsideToken := filepath.Join(outside, "operator-token")
	if err := os.WriteFile(outsideToken, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateServiceTokenLocation(outsideToken, workspaces); err != nil {
		t.Fatalf("outside token err %v", err)
	}
}

func TestEnsureServiceTokenRejectsGroupOrOtherAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service-token")
	if err := os.WriteFile(path, []byte("0123456789012345678901234567890123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureServiceToken(path); err == nil || !strings.Contains(err.Error(), "group/other") {
		t.Fatalf("err %v", err)
	}
}

package main

import (
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestBudgetFlagsConfigCanonicalizesGovernance(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fixture")
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	governance := addBudgetFlags(flags)
	if err := flags.Parse([]string{
		"--max-turns", "3", "--max-input-tokens", "1000", "--max-output-tokens", "200",
		"--max-duration", "90s", "--max-cost-usd", "0.25",
		"--fallback-model", "openai:gpt-5", "--fallback-model", "openai:gpt-5-nano",
	}); err != nil {
		t.Fatal(err)
	}
	budget, fallbacks, err := governance.config(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantBudget := t3.Budget{MaxTurns: 3, MaxInputTokens: 1000, MaxOutputTokens: 200, MaxDuration: 90 * time.Second, MaxCostUSD: 0.25}
	if budget != wantBudget {
		t.Fatalf("budget %+v, want %+v", budget, wantBudget)
	}
	if !reflect.DeepEqual(fallbacks, []string{"openai:gpt-5", "openai:gpt-5-nano"}) {
		t.Fatalf("fallbacks %v", fallbacks)
	}
}

func TestBudgetFlagsRejectNegativeLimit(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	governance := addBudgetFlags(flags)
	if err := flags.Parse([]string{"--max-turns", "-1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := governance.config(t.TempDir()); err == nil {
		t.Fatal("negative budget limit accepted")
	}
}

// TestTaskConfigNetworkStoreStaysOutOfTaskRecord proves the reconstruction
// boundary for network SQL: workspace.json carries only the shared-sql marker,
// while the credential-bearing backend selection is read from the protected
// fixed service config into process memory.
func TestTaskConfigNetworkStoreStaysOutOfTaskRecord(t *testing.T) {
	state := coderTestRoot(t)
	if err := os.MkdirAll(t3.ServiceDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	const dsn = "postgres://user:secret@example.invalid/db"
	if err := os.WriteFile(t3.ServiceStoreConfigPath(state), []byte(`{"backend":"postgres","dsn":"`+dsn+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint, err := t3.ServiceStoreEndpoint(t3.ServiceStoreConfig{Backend: t3.ServiceStoreBackendPostgres, DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	w := workspace.Workspace{SessionBackend: workspace.SessionBackendSharedSQL, SessionStoreBackend: t3.ServiceStoreBackendPostgres, SessionStoreEndpoint: endpoint}
	cfg, err := taskConfig(state, w)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SessionStorePath != "" || cfg.SessionStoreConfig == nil || cfg.SessionStoreConfig.Backend != t3.ServiceStoreBackendPostgres || cfg.SessionStoreConfig.DSN != dsn {
		t.Fatalf("network session store config %+v", cfg)
	}
}

// TestTaskConfigRejectsBackendMismatch proves an operator backend change is a
// fail-closed migration error rather than an apparently empty thread history.
func TestTaskConfigRejectsBackendMismatch(t *testing.T) {
	state := coderTestRoot(t)
	if err := os.MkdirAll(t3.ServiceDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t3.ServiceStoreConfigPath(state), []byte(`{"backend":"postgres","dsn":"postgres://example.invalid/db"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w := workspace.Workspace{SessionBackend: workspace.SessionBackendSharedSQL, SessionStoreBackend: t3.ServiceStoreBackendMySQL}
	if _, err := taskConfig(state, w); err == nil || !strings.Contains(err.Error(), "backend migration is not supported") {
		t.Fatalf("backend mismatch error %v", err)
	}
}

// TestTaskConfigRejectsSameFamilyEndpointMigration reproduces the dangerous
// operator edit that keeps backend=postgres but points it at another logical
// database. Password rotation must still be possible, while host/database or
// PostgreSQL search_path changes fail before resume/restore opens empty history.
func TestTaskConfigRejectsSameFamilyEndpointMigration(t *testing.T) {
	state := coderTestRoot(t)
	if err := os.MkdirAll(t3.ServiceDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	const oldDSN = "postgres://user:old-password@db.example.internal/coder"
	const newDSN = "postgres://user:new-password@db.example.internal/coder"
	endpoint, err := t3.ServiceStoreEndpoint(t3.ServiceStoreConfig{Backend: t3.ServiceStoreBackendPostgres, DSN: oldDSN})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t3.ServiceStoreConfigPath(state), []byte(`{"backend":"postgres","dsn":"`+newDSN+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w := workspace.Workspace{SessionBackend: workspace.SessionBackendSharedSQL, SessionStoreBackend: t3.ServiceStoreBackendPostgres, SessionStoreEndpoint: endpoint}
	if _, err := taskConfig(state, w); err != nil {
		t.Fatalf("password-only rotation rejected: %v", err)
	}
	if err := os.WriteFile(t3.ServiceStoreConfigPath(state), []byte(`{"backend":"postgres","dsn":"postgres://user:new-password@db.example.internal/other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := taskConfig(state, w); err == nil || !strings.Contains(err.Error(), "service store endpoint") {
		t.Fatalf("endpoint migration error %v", err)
	}
}

func TestTaskConfigPreservesGovernance(t *testing.T) {
	w := workspace.Workspace{
		Path: "worktree", Model: "openai:primary", ApprovalMode: "auto",
		BudgetMaxTurns:        4,
		BudgetMaxInputTokens:  1000,
		BudgetMaxOutputTokens: 200,
		BudgetMaxDuration:     time.Minute,
		BudgetMaxCostUSD:      0.5,
		FallbackModels:        []string{"openai:backup"},
	}
	cfg, err := taskConfig(coderTestRoot(t), w)
	if err != nil {
		t.Fatal(err)
	}
	wantBudget := t3.Budget{MaxTurns: 4, MaxInputTokens: 1000, MaxOutputTokens: 200, MaxDuration: time.Minute, MaxCostUSD: 0.5}
	if cfg.Budget != wantBudget {
		t.Fatalf("budget %+v, want %+v", cfg.Budget, wantBudget)
	}
	if !reflect.DeepEqual(cfg.FallbackModels, w.FallbackModels) {
		t.Fatalf("fallbacks %v", cfg.FallbackModels)
	}
	// The task record remains the owner of its slice. A caller mutating the
	// reconstructed adapter config must not rewrite the workspace record that a
	// later resume in the same process may still use.
	cfg.FallbackModels[0] = "openai:mutated"
	if w.FallbackModels[0] != "openai:backup" {
		t.Fatalf("task fallback mutated to %q", w.FallbackModels[0])
	}
}

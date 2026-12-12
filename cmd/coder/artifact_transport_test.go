package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func writeTransportTestArtifact(t *testing.T, state, id, name string, data []byte) {
	t.Helper()
	task, err := workspaceTaskDirForTest(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// workspaceTaskDirForTest uses the production ID/symlink validator rather
// than reconstructing state/tasks/<id> by hand in the test.
func workspaceTaskDirForTest(state, id string) (string, error) {
	return workspace.TaskDir(state, id)
}

func TestReplicateServiceTaskArtifactsThroughService(t *testing.T) {
	state := t.TempDir()
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "artifact-transport-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	const id = "task-artifacttransport"
	writeTransportTestArtifact(t, state, id, "patch.diff", bytes.Repeat([]byte("diff\n"), serviceArtifactChunkTestRepeat))
	writeTransportTestArtifact(t, state, id, "patch.json", []byte(`{"version":1,"empty":false}`))
	writeTransportTestArtifact(t, state, id, "evidence.json", []byte(`{"version":1}`))

	if err := replicateServiceTaskArtifactsThroughService(t.Context(), service, state, id); err != nil {
		t.Fatal(err)
	}
	replica, err := service.ReadServiceArtifact(t.Context(), id, "patch.diff")
	if err != nil {
		t.Fatal(err)
	}
	taskDir, err := workspaceTaskDirForTest(state, id)
	if err != nil {
		t.Fatal(err)
	}
	local, err := os.ReadFile(filepath.Join(taskDir, "patch.diff"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(replica.Data, local) {
		t.Fatalf("replica differs from local artifact (%d/%d bytes)", len(replica.Data), len(local))
	}
	needed, err := serviceArtifactReplicationNeeded(t.Context(), state, id, service.ServiceArtifactMetadata)
	if err != nil {
		t.Fatal(err)
	}
	if needed {
		t.Fatal("fresh replica was incorrectly scheduled for another full transport write")
	}

	// A newer local edit must be detected by the cheap scan precheck and then
	// replace the replica atomically rather than appending to the old chunks.
	time.Sleep(2 * time.Millisecond)
	updated := []byte("diff --git updated\n")
	writeTransportTestArtifact(t, state, id, "patch.diff", updated)
	needed, err = serviceArtifactReplicationNeeded(t.Context(), state, id, service.ServiceArtifactMetadata)
	if err != nil {
		t.Fatal(err)
	}
	if !needed {
		t.Fatal("newer local artifact was not detected as stale replication state")
	}
	if err := replicateServiceTaskArtifactsThroughService(t.Context(), service, state, id); err != nil {
		t.Fatal(err)
	}
	replica, err = service.ReadServiceArtifact(t.Context(), id, "patch.diff")
	if err != nil || !bytes.Equal(replica.Data, updated) {
		t.Fatalf("updated replica len=%d err=%v", len(replica.Data), err)
	}

	if err := os.Remove(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	if err := replicateServiceTaskArtifactsThroughService(t.Context(), service, state, id); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReadServiceArtifact(t.Context(), id, "evidence.json"); err == nil {
		t.Fatal("deleted local evidence remained visible in the replica")
	}
}

// TestScanServiceWorkspacesReplicatesArtifactsNetwork is the end-to-end
// backend gate test ordinary CI cannot run: scan must notice artifact files,
// publish them through the already opened service store, and leave exact source
// mtimes so a second scan does not rewrite unchanged bytes. The SQL dialect
// itself is covered for both PostgreSQL and MySQL by the internal smoke test;
// one network backend is enough here because scan logic is backend-neutral.
func TestScanServiceWorkspacesReplicatesArtifactsNetwork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		backend string
	}{
		{name: "postgres", env: "CODER_TEST_POSTGRES_DSN", backend: t3.ServiceStoreBackendPostgres},
		{name: "mysql", env: "CODER_TEST_MYSQL_DSN", backend: t3.ServiceStoreBackendMySQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skip(tc.env + " is not set")
			}
			state := t.TempDir()
			cfg := map[string]string{"backend": tc.backend, "dsn": dsn}
			rawCfg, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(t3.ServiceDir(state), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(t3.ServiceStoreConfigPath(state), rawCfg, 0o600); err != nil {
				t.Fatal(err)
			}
			endpoint, err := t3.ServiceStoreEndpoint(t3.ServiceStoreConfig{Backend: tc.backend, DSN: dsn})
			if err != nil {
				t.Fatal(err)
			}

			repo := t.TempDir()
			gitTest(t, repo, "init", "-q")
			if err := os.WriteFile(filepath.Join(repo, "scan.txt"), []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitTest(t, repo, "add", "scan.txt")
			gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
			item, err := workspace.Prepare(t.Context(), repo, state, true)
			if err != nil {
				t.Fatal(err)
			}
			item.SessionBackend = workspace.SessionBackendSharedSQL
			item.SessionStoreBackend = tc.backend
			item.SessionStoreEndpoint = endpoint
			item.Thread = t3.ServiceThreadID(item.ID)
			item.Model = "openai:scan-fixture"
			item.ApprovalMode = "auto"
			if err := item.Save(state); err != nil {
				t.Fatal(err)
			}
			patch := bytes.Repeat([]byte("diff scan\n"), 40000)
			writeTransportTestArtifact(t, state, item.ID, "patch.diff", patch)
			writeTransportTestArtifact(t, state, item.ID, "patch.json", []byte(`{"empty":false,"files":["scan.txt"]}`))

			store, err := t3.OpenServiceStoreForState(t.Context(), state)
			if err != nil {
				t.Fatal(err)
			}
			service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "scan-artifact-transport-token"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			registered, scanned, warnings := scanServiceWorkspaces(t.Context(), state, service, "")
			if registered != 1 || scanned != 1 || len(warnings) != 0 {
				t.Fatalf("scan registered=%d scanned=%d warnings=%v", registered, scanned, warnings)
			}
			replica, err := service.ReadServiceArtifact(t.Context(), item.ID, "patch.diff")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(replica.Data, patch) {
				t.Fatalf("scan replica len=%d want=%d", len(replica.Data), len(patch))
			}
			needed, err := serviceArtifactReplicationNeeded(t.Context(), state, item.ID, service.ServiceArtifactMetadata)
			if err != nil {
				t.Fatal(err)
			}
			if needed {
				t.Fatal("unchanged artifact still needs replication after network scan")
			}
			// The second scan must be metadata-only. A successful registration
			// refresh plus no warnings proves the replication fast path remains
			// intact after exact source mtimes round-trip through SQL BIGINT.
			registered, scanned, warnings = scanServiceWorkspaces(t.Context(), state, service, "")
			if registered != 0 || scanned != 1 || len(warnings) != 0 {
				t.Fatalf("second scan registered=%d scanned=%d warnings=%v", registered, scanned, warnings)
			}
			taskDir, err := workspace.TaskDir(state, item.ID)
			if err != nil {
				t.Fatal(err)
			}
			patchInfo, err := os.Stat(filepath.Join(taskDir, "patch.diff"))
			if err != nil {
				t.Fatal(err)
			}
			if !patchInfo.ModTime().Equal(replica.Meta.SourceModTime) {
				t.Fatalf("scan replica source mtime %s, want %s", replica.Meta.SourceModTime, patchInfo.ModTime())
			}
		})
	}
}

const serviceArtifactChunkTestRepeat = 70000

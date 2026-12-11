package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestSnapshotRestoreArtifactsCopiesExactBytes proves the audit snapshot is a
// byte-preserving immutable copy rather than another alias of the mutable
// current artifact. The exact digest matters because the console will use it
// to distinguish historical bytes from later patch refreshes.
func TestSnapshotRestoreArtifactsCopiesExactBytes(t *testing.T) {
	state := t.TempDir()
	id := "task-abc123"
	task := filepath.Join(state, "tasks", id)
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	patch := []byte("diff --git a/sample.txt b/sample.txt\n+agent edit\n")
	if err := os.WriteFile(filepath.Join(task, "patch.diff"), patch, 0o600); err != nil {
		t.Fatal(err)
	}
	// Evidence is optional. The snapshot must not manufacture an error or an
	// empty file merely because the task never reached evidence generation.
	safety := "0123456789abcdef01234567"
	copied, err := SnapshotRestoreArtifacts(state, id, safety, RestoreArtifactBefore, "patch.diff", "evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	artifact, ok := copied["before/patch.diff"]
	if !ok {
		t.Fatalf("missing copied artifact metadata: %#v", copied)
	}
	sum := sha256.Sum256(patch)
	if artifact.Bytes != int64(len(patch)) || artifact.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("copied metadata %+v, want %d bytes sha %x", artifact, len(patch), sum)
	}
	if _, ok := copied["before/evidence.json"]; ok {
		t.Fatalf("missing evidence became a copied artifact: %#v", copied)
	}
	file, err := OpenRestoreArtifact(state, id, safety, "before/patch.diff")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(patch) {
		t.Fatalf("copied bytes %q, want %q", raw, patch)
	}
	if err := os.WriteFile(filepath.Join(task, "patch.diff"), []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err = OpenRestoreArtifact(state, id, safety, "before/patch.diff")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	raw, err = io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(patch) {
		t.Fatalf("snapshot changed with mutable artifact: %q", raw)
	}
}

// TestSnapshotRestoreArtifactsRejectsOverwrite keeps the history immutable:
// a repeated copy into the same checkpoint namespace is corruption or a
// caller bug, never a silent replacement of already audited bytes.
func TestSnapshotRestoreArtifactsRejectsOverwrite(t *testing.T) {
	state := t.TempDir()
	id := "task-abc123"
	task := filepath.Join(state, "tasks", id)
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, "patch.diff"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	safety := "0123456789abcdef01234567"
	if _, err := SnapshotRestoreArtifacts(state, id, safety, RestoreArtifactBefore, "patch.diff"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, "patch.diff"), []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	copied, err := SnapshotRestoreArtifacts(state, id, safety, RestoreArtifactBefore, "patch.diff")
	if err == nil {
		t.Fatal("overwriting an immutable restore artifact succeeded")
	}
	if len(copied) != 0 {
		t.Fatalf("failed overwrite returned copied metadata: %#v", copied)
	}
	raw, readErr := os.ReadFile(filepath.Join(task, RestoreArtifactDirectory, safety, RestoreArtifactBefore, "patch.diff"))
	if readErr != nil || string(raw) != "first" {
		t.Fatalf("immutable artifact after overwrite attempt %q err=%v", raw, readErr)
	}
}

// TestOpenRestoreArtifactRejectsPathVocabulary covers the endpoint-facing
// validation boundary. Audit keys and checkpoint IDs are data read back from
// disk, so they must remain a closed vocabulary instead of becoming relative
// path fragments.
func TestOpenRestoreArtifactRejectsPathVocabulary(t *testing.T) {
	state := t.TempDir()
	id := "task-abc123"
	for _, key := range []string{"../patch.diff", "before/../patch.diff", "before/patch.diff/extra", "side/patch.diff"} {
		if _, err := OpenRestoreArtifact(state, id, "0123456789abcdef01234567", key); err == nil {
			t.Fatalf("invalid artifact key %q opened", key)
		} else if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid artifact key %q reached filesystem lookup: %v", key, err)
		}
	}
	if _, err := OpenRestoreArtifact(state, id, "../checkpoint", "before/patch.diff"); err == nil {
		t.Fatal("invalid checkpoint opened an artifact")
	}
}

// TestSnapshotRestoreArtifactsDoesNotFollowRelocatingSymlink covers the state
// directory corruption boundary: even though artifact names are fixed, the
// restore-artifacts namespace itself is data on disk. A symlink that would
// relocate writes outside the task root must fail closed instead of letting a
// rollback audit overwrite unrelated operator files.
func TestSnapshotRestoreArtifactsDoesNotFollowRelocatingSymlink(t *testing.T) {
	state := t.TempDir()
	id := "task-abc123"
	task := filepath.Join(state, "tasks", id)
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, "patch.diff"), []byte("patch"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(task, RestoreArtifactDirectory)); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotRestoreArtifacts(state, id, "0123456789abcdef01234567", RestoreArtifactBefore, "patch.diff"); err == nil {
		t.Fatal("snapshot followed a relocating restore-artifacts symlink")
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("snapshot wrote outside task root: %v", entries)
	}
}

// TestCopyRestoreArtifactDirectorySyncFailure reproduces the crash-consistency
// boundary with the directory sync seam: when metadata for the published link
// cannot be flushed, the copy must be reported as failed and must not leave an
// unaudited immutable destination behind for a later retry to trip over.
func TestCopyRestoreArtifactDirectorySyncFailure(t *testing.T) {
	task := t.TempDir()
	if err := os.WriteFile(filepath.Join(task, "patch.diff"), []byte("patch"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	safety := "0123456789abcdef01234567"
	syncErr := errors.New("injected directory sync failure")
	artifact, present, err := copyRestoreArtifactWithSync(root, safety, RestoreArtifactBefore, "patch.diff", func(*os.File) error {
		return syncErr
	})
	if !errors.Is(err, syncErr) {
		t.Fatalf("directory sync failure artifact=%+v present=%v err=%v", artifact, present, err)
	}
	if present {
		t.Fatalf("unsynced artifact was reported as copied: %+v", artifact)
	}
	destination := filepath.Join(RestoreArtifactDirectory, safety, RestoreArtifactBefore, "patch.diff")
	if _, statErr := root.Lstat(destination); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unsynced destination remained after failed copy: %v", statErr)
	}
}

// TestSyncRestoreArtifactDirectoryChainIncludesAncestors pins the durability
// contract that motivated the helper. Syncing only restore-artifacts/<id>/<side>
// would flush the file link but not necessarily the parent directory entries
// that make that leaf reachable after a host crash.
func TestSyncRestoreArtifactDirectoryChainIncludesAncestors(t *testing.T) {
	task := t.TempDir()
	root, err := os.OpenRoot(task)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	safety := "0123456789abcdef01234567"
	leaf := filepath.Join(RestoreArtifactDirectory, safety, RestoreArtifactBefore)
	if err := root.MkdirAll(leaf, 0o700); err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{
		filepath.Join(task, leaf),
		filepath.Join(task, RestoreArtifactDirectory, safety),
		filepath.Join(task, RestoreArtifactDirectory),
		task,
	}
	opened := 0
	err = syncRestoreArtifactDirectoryChain(root, leaf, func(file *os.File) error {
		if opened >= len(wantPaths) {
			t.Fatalf("synced extra directory %q", file.Name())
		}
		wantInfo, statErr := os.Stat(wantPaths[opened])
		if statErr != nil {
			t.Fatal(statErr)
		}
		gotInfo, statErr := file.Stat()
		if statErr != nil {
			t.Fatal(statErr)
		}
		if !os.SameFile(wantInfo, gotInfo) {
			t.Fatalf("synced directory %d %q, want %q", opened, file.Name(), wantPaths[opened])
		}
		opened++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if opened != len(wantPaths) {
		t.Fatalf("synced %d directories, want %d", opened, len(wantPaths))
	}
}

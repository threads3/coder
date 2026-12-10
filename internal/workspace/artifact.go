package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"
)

// PatchArtifact is the durable, machine-readable description of the patch
// extracted from a task worktree. The patch bytes live in patch.diff beside
// the task record; this metadata lives in patch.json. Files lists the paths
// represented in the patch after hygiene filtering, while ExcludedFiles is
// the audit trail of generated dependency files intentionally left out.
type PatchArtifact struct {
	// Path is the absolute location of patch.diff in the caller's current
	// process. It is intentionally not serialized: task directories must remain
	// movable without rewriting metadata, so patch.json stores only relative
	// semantics through its fixed filename convention.
	Path          string    `json:"-"`
	MetadataPath  string    `json:"-"`
	GeneratedAt   time.Time `json:"generated_at"`
	Empty         bool      `json:"empty"`
	Files         []string  `json:"files,omitempty"`
	ExcludedFiles []string  `json:"excluded_files,omitempty"`
	BaseCommit    string    `json:"base_commit"`
}

// validatePatchArtifactPaths fails closed where JSON cannot carry the path
// bytes exactly. Go strings and Git pathspecs can round-trip non-UTF-8 Unix
// filenames, but encoding/json silently replaces invalid bytes with U+FFFD.
// Emitting patch.json in that state would make the manifest name different
// files from patch.diff. Supporting a lossless path encoding is a deliberate
// schema decision; until then an edited non-UTF-8 path is an explicit
// unsupported artifact case rather than corrupted metadata.
func validatePatchArtifactPaths(files, excluded []string) error {
	for _, file := range files {
		if !utf8.ValidString(file) {
			return fmt.Errorf("patch metadata cannot losslessly represent non-UTF-8 file path %q", file)
		}
	}
	for _, file := range excluded {
		if !utf8.ValidString(file) {
			return fmt.Errorf("patch metadata cannot losslessly represent non-UTF-8 excluded path %q", file)
		}
	}
	return nil
}

// WritePatchArtifact extracts the task's current uncommitted diff and writes
// it next to workspace.json as patch.diff plus patch.json. Extraction uses an
// ephemeral Git index, so even untracked files can be represented without
// turning inspection into an intent-to-add mutation of the user's task.
func WritePatchArtifact(ctx context.Context, state string, w Workspace) (PatchArtifact, error) {
	task, err := taskPath(state, w.ID)
	if err != nil {
		return PatchArtifact{}, err
	}
	patch, files, excluded, err := ExtractPatch(ctx, w.Path, w.Base)
	if err != nil {
		return PatchArtifact{}, err
	}
	if err := validatePatchArtifactPaths(files, excluded); err != nil {
		return PatchArtifact{}, err
	}
	artifact := PatchArtifact{
		Path:          filepath.Join(task, "patch.diff"),
		MetadataPath:  filepath.Join(task, "patch.json"),
		GeneratedAt:   time.Now().UTC(),
		Empty:         patch == "",
		Files:         files,
		ExcludedFiles: excluded,
		BaseCommit:    w.Base,
	}
	if err := WriteFileAtomic(artifact.Path, []byte(patch)); err != nil {
		return PatchArtifact{}, fmt.Errorf("write patch artifact: %w", err)
	}
	metadata, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		return PatchArtifact{}, err
	}
	if err := WriteFileAtomic(artifact.MetadataPath, append(metadata, '\n')); err != nil {
		return PatchArtifact{}, fmt.Errorf("write patch metadata: %w", err)
	}
	return artifact, nil
}

// WriteFileAtomic serializes artifact replacement within the task directory.
// A cancelled or crashed extraction must not leave a truncated patch that a
// caller could mistake for the agent's complete work.
func WriteFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".artifact-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

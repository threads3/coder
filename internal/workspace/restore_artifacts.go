package workspace

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// RestoreArtifactDirectory is the task-local namespace for immutable
	// rollback review copies. It is deliberately separate from the mutable
	// top-level patch.diff/evidence.json artifacts: those files describe the
	// current workspace and may be replaced by later execution, while this
	// namespace must preserve what the operator could review at one rollback.
	RestoreArtifactDirectory = "restore-artifacts"
	// RestoreArtifactBefore/After are the only snapshot generations understood
	// by the console API. Keeping them as fixed vocabulary prevents audit JSON
	// or URL input from becoming a path-selection primitive.
	RestoreArtifactBefore = "before"
	RestoreArtifactAfter  = "after"
)

// RestoreArtifactFile is the audit metadata for one immutable artifact copy.
// The path is intentionally not serialized: it is derived from the safety
// checkpoint and the validated artifact key, so moving or validating the audit
// cannot be used to redirect the console toward unrelated files.
type RestoreArtifactFile struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func validRestoreSafetyCheckpoint(id string) bool {
	if len(id) != 24 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func validRestoreArtifactName(name string) bool {
	switch name {
	case "patch.diff", "patch.json", "evidence.json":
		return true
	default:
		return false
	}
}

// ValidateRestoreArtifactKey parses the stable public key used in audit JSON.
// The key is always "<side>/<fixed artifact name>"; rejecting every other
// shape here keeps both the snapshot writer and the console HTTP endpoint on
// the same closed vocabulary.
func ValidateRestoreArtifactKey(key string) (side, name string, ok bool) {
	side, name, found := strings.Cut(key, "/")
	if !found || (side != RestoreArtifactBefore && side != RestoreArtifactAfter) || !validRestoreArtifactName(name) {
		return "", "", false
	}
	return side, name, true
}

func restoreArtifactRelativePath(safety, key string) (string, error) {
	side, name, ok := ValidateRestoreArtifactKey(key)
	if !ok {
		return "", fmt.Errorf("invalid restore artifact key %q", key)
	}
	if !validRestoreSafetyCheckpoint(safety) {
		return "", fmt.Errorf("invalid restore safety checkpoint %q", safety)
	}
	return filepath.Join(RestoreArtifactDirectory, safety, side, name), nil
}

// OpenRestoreArtifact opens one immutable snapshot after validating every
// path component through the same closed vocabulary used when it was written.
// The console uses this instead of a general task-file endpoint; returning the
// already-open file lets the root close while the kernel keeps the validated
// file descriptor.
func OpenRestoreArtifact(state, id, safety, key string) (*os.File, error) {
	rel, err := restoreArtifactRelativePath(safety, key)
	if err != nil {
		return nil, err
	}
	task, err := taskPath(state, id)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("restore artifact is not a regular file")
	}
	return file, nil
}

// SnapshotRestoreArtifacts copies selected top-level review artifacts into
// the immutable namespace for one pre-restore safety checkpoint. It returns
// the entries that were actually copied; missing artifacts are normal because
// evidence exists only after a task reaches an artifact-producing boundary.
// Copy errors are aggregated rather than hidden, but successfully copied files
// remain in the result so callers can audit partial history honestly.
//
// Copies are byte-for-byte files rather than hard links. The small extra disk
// cost avoids depending on every artifact writer remaining rename-only in the
// future, which is exactly the property an audit snapshot must not inherit
// accidentally. Existing destination files are never overwritten.
func SnapshotRestoreArtifacts(state, id, safety, side string, names ...string) (map[string]RestoreArtifactFile, error) {
	if !validRestoreSafetyCheckpoint(safety) {
		return nil, fmt.Errorf("invalid restore safety checkpoint %q", safety)
	}
	if side != RestoreArtifactBefore && side != RestoreArtifactAfter {
		return nil, fmt.Errorf("invalid restore artifact side %q", side)
	}
	if len(names) == 0 {
		return nil, errors.New("restore artifact snapshot requires at least one artifact name")
	}
	seen := map[string]bool{}
	for _, name := range names {
		if !validRestoreArtifactName(name) {
			return nil, fmt.Errorf("invalid restore artifact name %q", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate restore artifact name %q", name)
		}
		seen[name] = true
	}
	task, err := taskPath(state, id)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	copied := map[string]RestoreArtifactFile{}
	var copyErrors []error
	for _, name := range names {
		artifact, present, err := copyRestoreArtifact(root, safety, side, name)
		if err != nil {
			copyErrors = append(copyErrors, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if present {
			copied[side+"/"+name] = artifact
		}
	}
	return copied, errors.Join(copyErrors...)
}

func copyRestoreArtifact(root *os.Root, safety, side, name string) (RestoreArtifactFile, bool, error) {
	return copyRestoreArtifactWithSync(root, safety, side, name, syncRestoreArtifactDirectory)
}

func copyRestoreArtifactWithSync(root *os.Root, safety, side, name string, syncFile func(*os.File) error) (RestoreArtifactFile, bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return RestoreArtifactFile{}, false, nil
	}
	if err != nil {
		return RestoreArtifactFile{}, false, err
	}
	if !info.Mode().IsRegular() {
		return RestoreArtifactFile{}, false, errors.New("artifact is not a regular file")
	}
	destinationDir := filepath.Join(RestoreArtifactDirectory, safety, side)
	// All destination mutations stay inside the task root. This matters even
	// though artifact names are fixed: a corrupted state directory must not be
	// able to turn the audit writer into a symlink-following overwrite of an
	// unrelated operator file.
	if err := root.MkdirAll(destinationDir, 0o700); err != nil {
		return RestoreArtifactFile{}, false, err
	}
	destinationPath := filepath.Join(destinationDir, name)
	if _, err := root.Lstat(destinationPath); err == nil {
		return RestoreArtifactFile{}, false, errors.New("immutable restore artifact already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return RestoreArtifactFile{}, false, err
	}
	source, err := root.Open(name)
	if err != nil {
		return RestoreArtifactFile{}, false, err
	}
	defer source.Close()
	tmp, tmpPath, err := createRestoreArtifactTemp(root, destinationDir)
	if err != nil {
		return RestoreArtifactFile{}, false, err
	}
	complete := false
	defer func() {
		if !complete {
			_ = root.Remove(tmpPath)
		}
	}()
	digest := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, digest), source)
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return RestoreArtifactFile{}, false, copyErr
	}
	// Link rather than rename into place: hard-link creation fails if the
	// destination appeared after the precheck, so even a local racing writer
	// cannot cause this helper to replace bytes that may already have been
	// audited. Removing the temporary name then leaves the same inode solely
	// under the immutable destination name.
	if err := root.Link(tmpPath, destinationPath); err != nil {
		return RestoreArtifactFile{}, false, err
	}
	complete = true
	_ = root.Remove(tmpPath)
	// The audit entry is durable, but the copied bytes it names must survive a
	// crash with the same priority. On POSIX filesystems the link is directory
	// metadata, and durability requires syncing every newly used directory in
	// the chain, not merely the leaf that contains the file name. Treat sync
	// failure as copy failure before the bytes are audited; otherwise a host
	// crash could leave a durable audit entry pointing at a name that never
	// reached stable storage. If publication cannot be proven durable, remove
	// the uncommitted destination so a retry does not trip the immutable-file
	// guard on bytes that were never reported as copied.
	if err := syncRestoreArtifactDirectoryChain(root, destinationDir, syncFile); err != nil {
		if removeErr := root.Remove(destinationPath); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove unsynced restore artifact: %w", removeErr))
		}
		return RestoreArtifactFile{}, false, err
	}
	return RestoreArtifactFile{SHA256: hex.EncodeToString(digest.Sum(nil)), Bytes: written}, true, nil
}

func syncRestoreArtifactDirectoryChain(root *os.Root, leaf string, syncFile func(*os.File) error) error {
	// Syncing the leaf proves the artifact link itself. Syncing its ancestors
	// proves the directory entries that make that leaf reachable; without the
	// ancestors, a crash can discard the whole new namespace even after the
	// leaf's own metadata flush succeeds. The task root already exists, but
	// syncing it is cheap and also covers a newly created restore-artifacts
	// entry whose previous lifetime the caller cannot prove.
	for _, path := range []string{leaf, filepath.Dir(leaf), RestoreArtifactDirectory, "."} {
		dir, err := root.Open(path)
		if err != nil {
			return fmt.Errorf("open restore artifact directory %q for sync: %w", path, err)
		}
		syncErr := syncFile(dir)
		closeErr := dir.Close()
		if syncErr != nil {
			return fmt.Errorf("sync restore artifact directory %q: %w", path, syncErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close restore artifact directory %q after sync: %w", path, closeErr)
		}
	}
	return nil
}

func createRestoreArtifactTemp(root *os.Root, dir string) (*os.File, string, error) {
	for range 8 {
		var entropy [8]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, "", err
		}
		path := filepath.Join(dir, ".copy-"+hex.EncodeToString(entropy[:]))
		file, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return file, path, err
	}
	return nil, "", errors.New("allocate temporary restore artifact name")
}

// SyncDirectoryChain durability-flushes directory metadata for paths inside a
// task root, including every ancestor up to that root. File data Sync alone is
// not enough for migration/restore evidence: a host crash can otherwise lose
// the rename or newly created parent directory even though the file bytes were
// flushed. The platform-specific directory implementation is shared with the
// immutable restore-artifact copies.
func SyncDirectoryChain(root *os.Root, paths ...string) error {
	seen := map[string]bool{}
	ordered := []string{"."}
	seen["."] = true
	for _, input := range paths {
		path := filepath.Clean(input)
		if path == "" || path == "." {
			continue
		}
		for path != "." && path != string(filepath.Separator) && !seen[path] {
			ordered = append(ordered, path)
			seen[path] = true
			parent := filepath.Dir(path)
			if parent == path {
				break
			}
			path = parent
		}
	}
	for _, path := range ordered {
		dir, err := root.Open(path)
		if err != nil {
			return fmt.Errorf("open directory %q for sync: %w", path, err)
		}
		syncErr := syncRestoreArtifactDirectory(dir)
		closeErr := dir.Close()
		if syncErr != nil {
			return fmt.Errorf("sync directory %q: %w", path, syncErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close directory %q after sync: %w", path, closeErr)
		}
	}
	return nil
}

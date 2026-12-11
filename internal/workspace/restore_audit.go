package workspace

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// RestoreAuditEntry is the durable product audit record for one completed
// rollback. SafetyCheckpoint names the whole-worktree checkpoint captured
// immediately before rollback. It is intentionally a Git checkpoint ID rather
// than a patch copy: ignored-file semantics, executable bits, symlinks and
// staged state need the same recovery representation as the original
// checkpoint mechanism.
type RestoreAuditEntry struct {
	Time             time.Time `json:"time"`
	Checkpoint       string    `json:"checkpoint"`
	SafetyCheckpoint string    `json:"safety_checkpoint"`
	Status           string    `json:"status"`
	Error            string    `json:"error,omitempty"`
	ArtifactWarning  string    `json:"artifact_warning,omitempty"`
	// Artifacts indexes immutable artifact copies by the closed key form
	// "<before|after>/<patch.diff|patch.json|evidence.json>". It is additive
	// audit metadata: older entries remain valid without it, while newer console
	// readers can prove which exact copied bytes they are displaying through
	// the recorded SHA-256 and byte count instead of trusting a mutable path.
	Artifacts map[string]RestoreArtifactFile `json:"artifacts,omitempty"`
}

// AppendRestoreAudit records a completed rollback in restore-history.jsonl.
// The file is append-only because rewriting a JSON audit object after a
// destructive filesystem operation would risk losing the only durable pointer
// to the safety checkpoint in a crash. Callers invoke this while holding the
// workspace lock; append durability therefore does not need another lock.
func AppendRestoreAudit(state, id string, entry RestoreAuditEntry) error {
	if entry.Checkpoint == "" || entry.SafetyCheckpoint == "" || entry.Status == "" {
		return errors.New("restore audit requires checkpoint, safety checkpoint and status")
	}
	if entry.Time.IsZero() {
		entry.Time = time.Now().UTC()
	}
	task, err := taskPath(state, id)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := root.OpenFile("restore-history.jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open restore audit: %w", err)
	}
	if err := json.NewEncoder(file).Encode(entry); err != nil {
		_ = file.Close()
		return fmt.Errorf("append restore audit: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync restore audit: %w", err)
	}
	return file.Close()
}

// ReadRestoreAudit returns the complete local rollback audit in append order.
// Corrupt lines are errors rather than silently skipped entries: the console
// must not present an incomplete rollback history as complete when the file
// may contain the safety checkpoint needed for recovery.
func ReadRestoreAudit(state, id string) ([]RestoreAuditEntry, error) {
	task, err := taskPath(state, id)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open("restore-history.jsonl")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open restore audit: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat restore audit: %w", err)
	}
	// A normal entry is only a few hundred bytes even with an artifact warning.
	// Treat multi-megabyte growth as operator-visible corruption instead of
	// silently truncating the audit or loading unbounded data into the console.
	if info.Size() > 4<<20 {
		return nil, errors.New("restore audit exceeds the console read limit")
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 4096), 64*1024)
	var entries []RestoreAuditEntry
	for scanner.Scan() {
		var entry RestoreAuditEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return nil, fmt.Errorf("decode restore audit: %w", err)
		}
		if entry.Time.IsZero() || entry.Checkpoint == "" || entry.SafetyCheckpoint == "" || entry.Status == "" {
			return nil, errors.New("decode restore audit: incomplete entry")
		}
		for key, artifact := range entry.Artifacts {
			if _, _, ok := ValidateRestoreArtifactKey(key); !ok {
				return nil, fmt.Errorf("decode restore audit: invalid artifact key %q", key)
			}
			if len(artifact.SHA256) != 64 || artifact.Bytes < 0 {
				return nil, fmt.Errorf("decode restore audit: invalid artifact metadata for %q", key)
			}
			if _, err := hex.DecodeString(artifact.SHA256); err != nil {
				return nil, fmt.Errorf("decode restore audit: invalid artifact digest for %q", key)
			}
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read restore audit: %w", err)
	}
	return entries, nil
}

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

const (
	serviceMigrationPackageVersion = 1
	// The compressed SQL artifact uses the existing 64 MiB review-transport
	// bound. The uncompressed bound prevents a small gzip bomb from expanding
	// into worker memory/disk merely because the shared SQL row passed digest
	// verification; it is not a workspace-size guarantee or a general object-store contract.
	serviceMigrationPackageMaxUncompressedBytes = 256 << 20
	serviceMigrationManifestMaxBytes            = 1 << 20
	serviceMigrationPackageMaxCheckpointIDs     = 1024
	// The transport cap applies to checkpoint objects that still exist and
	// therefore need bytes. Snapshot metadata itself can be older and mostly
	// pruned; scan a bounded amount of it so already-unbranchable rows do not
	// make an otherwise transportable checkout permanently immovable.
	serviceMigrationSnapshotMetadataScanLimit   = 10000
	serviceMigrationRestoreHistoryStaging       = ".migration-restore-history.source"
	serviceMigrationTargetWorkspaceBackupPrefix = ".migration-target-workspace-"
)

// serviceMigrationManifest is the small audited header of a migration package.
// All large/opaque bytes are tar entries authenticated together by the SQL
// artifact digest. The manifest binds those bytes to one task/checkpoint pair
// so a retry or copied artifact cannot be applied to a different migration row.
type serviceMigrationManifest struct {
	Version       int      `json:"version"`
	Task          string   `json:"task"`
	CheckpointID  string   `json:"checkpoint_id"`
	CheckpointIDs []string `json:"checkpoint_ids,omitempty"`
	// PublicationCommitIDs lists only the publication-recovery objects that
	// existed locally and were deliberately included in this bundle. Workspace
	// metadata may retain additional already-pruned IDs for remote-head comparison;
	// those IDs are not proof that bytes were transported.
	PublicationCommitIDs []string  `json:"publication_commit_ids,omitempty"`
	BaseCommit           string    `json:"base_commit"`
	Thread               string    `json:"thread"`
	CreatedAt            time.Time `json:"created_at"`
}

type serviceMigrationPackageEntry struct {
	Size    int64
	ModTime time.Time
	Mode    int64
}

func writeMigrationTarEntry(tw *tar.Writer, name string, data []byte, mode int64, modTime time.Time) error {
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), ModTime: modTime.UTC(), Format: tar.FormatPAX}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	return nil
}

// migrationPackageCheckpointIDs returns the current checkpoint plus every
// historical restore/branch checkpoint still available in the source object
// database. Missing historical refs are skipped rather than blocking migration:
// they were already unrestorable/unbranchable on the source (for example after
// operator Git maintenance), and migration must preserve that state instead of
// making the whole checkout immovable. Existing refs are included so the
// target's transported restore audit and branch snapshot index do not become
// lists of checkpoints that cannot actually be examined or recovered. The
// current checkpoint is mandatory and its absence is still caught by bundle
// creation.
func migrationPackageCheckpointIDs(ctx context.Context, state string, item workspace.Workspace, checkpointID string, turnSnapshotCheckpointIDs []string) ([]string, error) {
	ids := []string{checkpointID}
	seen := map[string]bool{checkpointID: true}
	entries, err := workspace.ReadRestoreAudit(state, item.ID)
	if err != nil {
		return nil, fmt.Errorf("read restore audit for migration checkpoint transport: %w", err)
	}
	var auditCandidates []string
	for _, entry := range entries {
		for _, id := range []string{entry.Checkpoint, entry.SafetyCheckpoint} {
			if !seen[id] {
				seen[id] = true
				auditCandidates = append(auditCandidates, id)
			}
		}
	}
	sort.Strings(auditCandidates)
	snapshotCandidates := make([]string, 0, len(turnSnapshotCheckpointIDs))
	for _, id := range turnSnapshotCheckpointIDs {
		if !seen[id] {
			seen[id] = true
			snapshotCandidates = append(snapshotCandidates, id)
		}
	}
	sort.Strings(snapshotCandidates)
	candidates := append(auditCandidates, snapshotCandidates...)
	for _, id := range candidates {
		commitRef, indexRef, metaRef, err := t3.CheckpointRefs(id)
		if err != nil {
			return nil, fmt.Errorf("migration checkpoint transport metadata contains malformed checkpoint id: %w", err)
		}
		available := true
		for _, ref := range []string{commitRef, indexRef, metaRef} {
			if err := workspace.MigrationObjectExists(ctx, item.Path, ref); err != nil {
				available = false
				break
			}
		}
		if available {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func validMigrationCommitID(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	for _, r := range commit {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' {
			continue
		}
		return false
	}
	return true
}

// migrationPublicationCommitIDs returns the exact local commit objects that
// make publication retry/outcome-unknown recovery meaningful. They are often
// unreferenced after the temporary publish worktree is removed, so checkpoint
// refs alone do not keep them reachable in a migration bundle.
func migrationPublicationCommitIDs(item workspace.Workspace) ([]string, error) {
	seen := map[string]bool{}
	ids := []string{}
	add := func(commit string) error {
		if commit == "" {
			return nil
		}
		if !validMigrationCommitID(commit) {
			return fmt.Errorf("workspace publication commit %q is invalid", commit)
		}
		if !seen[commit] {
			seen[commit] = true
			ids = append(ids, commit)
		}
		return nil
	}
	if err := add(item.PublishedCommit); err != nil {
		return nil, err
	}
	for _, commit := range item.PublishPendingCommits {
		if err := add(commit); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// buildServiceMigrationPackage serializes exactly the product-owned state that
// makes one coder workspace resumable/reviewable at the target. It is not a
// generic checkout copy: ordinary repository bytes are reconstructed by Git,
// while the bundle carries only the checkpoint refs needed to recreate the
// exact source worktree state and already captured branch snapshots through
// the framework's recovery contract.
func buildServiceMigrationPackage(ctx context.Context, state string, item workspace.Workspace, checkpointID string, turnSnapshotCheckpointIDs []string) ([]byte, error) {
	checkpointIDs, err := migrationPackageCheckpointIDs(ctx, state, item, checkpointID, turnSnapshotCheckpointIDs)
	if err != nil {
		return nil, err
	}
	if len(checkpointIDs) > serviceMigrationPackageMaxCheckpointIDs {
		return nil, fmt.Errorf("migration package requires %d checkpoint refs, maximum %d", len(checkpointIDs), serviceMigrationPackageMaxCheckpointIDs)
	}
	refSeen := make(map[string]bool)
	refs := make([]string, 0, 3*len(checkpointIDs))
	for _, id := range checkpointIDs {
		commitRef, indexRef, metaRef, err := t3.CheckpointRefs(id)
		if err != nil {
			return nil, err
		}
		for _, ref := range []string{commitRef, indexRef, metaRef} {
			if !refSeen[ref] {
				refSeen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	publicationCommitIDs, err := migrationPublicationCommitIDs(item)
	if err != nil {
		return nil, err
	}
	transportedPublicationCommitIDs := make([]string, 0, len(publicationCommitIDs))
	for _, commit := range publicationCommitIDs {
		// Publication objects are recovery provenance, not checkout contents. Git
		// may legitimately prune an unreferenced temporary publish commit; after
		// that point publish retry logic already cannot use the object. Retain the
		// ID in workspace metadata for exact remote-head comparison, but do not
		// make the entire checkout unmigratable by requiring bytes that no longer
		// exist locally.
		if err := workspace.MigrationObjectExists(ctx, item.Path, commit+"^{commit}"); err == nil {
			transportedPublicationCommitIDs = append(transportedPublicationCommitIDs, commit)
		}
	}
	bundleRevisions := append(append([]string(nil), refs...), transportedPublicationCommitIDs...)
	bundleFile, err := os.CreateTemp("", "coder-migration-*.bundle")
	if err != nil {
		return nil, err
	}
	bundlePath := bundleFile.Name()
	if err := bundleFile.Close(); err != nil {
		_ = os.Remove(bundlePath)
		return nil, err
	}
	defer os.Remove(bundlePath)
	// git bundle create requires the output path not to exist as a partially
	// written file. Remove the securely created placeholder first; creation of
	// the final bundle itself is fixed-argv Git output in the private temp dir.
	if err := os.Remove(bundlePath); err != nil {
		return nil, err
	}
	if err := workspace.CreateMigrationBundle(ctx, item.Path, bundlePath, item.Base, bundleRevisions); err != nil {
		return nil, err
	}
	bundle, err := os.ReadFile(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("read migration checkpoint bundle: %w", err)
	}
	if len(bundle) > t3.ServiceArtifactTransportMaxBytes {
		return nil, fmt.Errorf("migration checkpoint bundle exceeds transport limit of %d bytes", t3.ServiceArtifactTransportMaxBytes)
	}

	taskDir := filepath.Join(state, "tasks", item.ID)
	root, err := os.OpenRoot(taskDir)
	if err != nil {
		return nil, fmt.Errorf("open migration task directory: %w", err)
	}
	defer root.Close()
	workspaceInfo, err := root.Lstat("workspace.json")
	if err != nil {
		return nil, fmt.Errorf("inspect migration workspace record: %w", err)
	}
	if !workspaceInfo.Mode().IsRegular() {
		return nil, errors.New("migration workspace record is not a regular file")
	}
	workspaceJSON, err := root.ReadFile("workspace.json")
	if err != nil {
		return nil, fmt.Errorf("read migration workspace record: %w", err)
	}
	manifest := serviceMigrationManifest{
		Version:              serviceMigrationPackageVersion,
		Task:                 item.ID,
		CheckpointID:         checkpointID,
		CheckpointIDs:        checkpointIDs,
		PublicationCommitIDs: transportedPublicationCommitIDs,
		BaseCommit:           item.Base,
		Thread:               item.Thread,
		CreatedAt:            time.Now().UTC(),
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}

	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(gz)
	if err := writeMigrationTarEntry(tw, "manifest.json", manifestJSON, 0o600, manifest.CreatedAt); err != nil {
		return nil, err
	}
	if err := writeMigrationTarEntry(tw, "migration.bundle", bundle, 0o600, manifest.CreatedAt); err != nil {
		return nil, err
	}
	if err := writeMigrationTarEntry(tw, "workspace.json", workspaceJSON, 0o600, manifest.CreatedAt); err != nil {
		return nil, err
	}
	total := int64(len(manifestJSON) + len(bundle) + len(workspaceJSON))
	addFile := func(name string) error {
		info, statErr := root.Lstat(name)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		if statErr != nil {
			return fmt.Errorf("inspect migration artifact %s: %w", name, statErr)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("migration artifact %s is not a regular file", name)
		}
		data, readErr := root.ReadFile(name)
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read migration artifact %s: %w", name, readErr)
		}
		total += int64(len(data))
		if total > serviceMigrationPackageMaxUncompressedBytes {
			return fmt.Errorf("migration package exceeds uncompressed limit of %d bytes", serviceMigrationPackageMaxUncompressedBytes)
		}
		modTime := info.ModTime()
		if err := writeMigrationTarEntry(tw, name, data, 0o600, modTime); err != nil {
			return err
		}
		return nil
	}
	for _, name := range []string{"patch.diff", "patch.json", "evidence.json", "artifact-errors.jsonl", "restore-history.jsonl"} {
		if err := addFile(name); err != nil {
			return nil, err
		}
	}

	// Restore artifacts are immutable operator evidence. Copy the closed fixed
	// namespace recursively, but reject symlinks/non-regular entries rather than
	// following local filesystem topology into bytes the artifact writer never
	// promised to preserve. Sorting keeps package bytes deterministic for identical input.
	var restoreNames []string
	walkErr := fs.WalkDir(root.FS(), workspace.RestoreArtifactDirectory, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if path == workspace.RestoreArtifactDirectory {
			// The namespace root itself must be a real directory. Silently treating
			// a symlink as an empty artifact set would drop exactly the immutable
			// rollback evidence migration promises to preserve.
			if !entry.IsDir() {
				return fmt.Errorf("migration restore artifact root %s is not a directory", path)
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("migration restore artifact %s is not a regular file", path)
		}
		restoreNames = append(restoreNames, filepath.ToSlash(path))
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		return nil, walkErr
	}
	sort.Strings(restoreNames)
	for _, name := range restoreNames {
		if err := addFile(name); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	if compressed.Len() > t3.ServiceArtifactTransportMaxBytes {
		return nil, fmt.Errorf("migration package exceeds transport limit of %d bytes", t3.ServiceArtifactTransportMaxBytes)
	}
	return compressed.Bytes(), nil
}

func serviceMigrationDrainActive(ctx context.Context, service *t3.Service, task string) (bool, error) {
	runs, err := service.RunsForAgent(ctx, task)
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		switch run.Status {
		case "done", "paused", "failed", "cancelled":
		default:
			return true, nil
		}
	}
	return false, nil
}

func validateMigrationWorkspacePathBinding(ctx context.Context, service *t3.Service, item workspace.Workspace) error {
	bound, exists, err := service.ServiceCanonicalThreadWorkdir(ctx, item.ID)
	if err != nil {
		return err
	}
	if exists && filepath.Clean(bound) != filepath.Clean(item.Path) {
		return fmt.Errorf("migration workspace path %q does not match immutable thread workspace %q", item.Path, bound)
	}
	return nil
}

// migrationTurnSnapshotCheckpointIDs reads bounded snapshot metadata before
// local object availability filtering. The 1024-checkpoint package cap is
// deliberately not applied here: rows whose refs were already pruned have no
// bytes to transport and must not count against the cap. Rows beyond the larger
// metadata scan bound still fail honestly because this v0 format does not
// implement incremental snapshot metadata/object transport.
func migrationTurnSnapshotCheckpointIDs(ctx context.Context, service *t3.Service, task string) ([]string, error) {
	ids, err := service.TurnSnapshotCheckpointIDs(ctx, task, serviceMigrationSnapshotMetadataScanLimit+1)
	if err != nil {
		return nil, fmt.Errorf("read turn snapshots for migration checkpoint transport: %w", err)
	}
	if len(ids) > serviceMigrationSnapshotMetadataScanLimit {
		return nil, fmt.Errorf("migration source has more than %d successful turn snapshot checkpoint IDs; incremental snapshot transport is not implemented", serviceMigrationSnapshotMetadataScanLimit)
	}
	return ids, nil
}

// exportServiceMigration executes the source worker's claimed package step.
// The workspace lock is local to this execution domain, which is sufficient for
// checkout contents: migration holds prevent replacement work from starting
// anywhere else, while already admitted drain must have reached a terminal
// operational state before this worker claims export. Operator-mutable record
// metadata needs the additional ordering explained below because control-plane
// migration creation is shared-SQL rather than local-filesystem serialized.
func exportServiceMigration(ctx context.Context, state string, service *t3.Service, migration t3.ServiceMigration) error {
	unlock, err := workspace.Lock(ctx, state, migration.Task)
	if err != nil {
		return err
	}
	defer unlock()
	// The execution lock does not exclude operator metadata mutations by
	// design: permission changes must remain possible while ordinary work is
	// active. Export is the one place where that independence would be unsafe.
	// A permission write may have validated "no migration" just before another
	// control plane created the shared migration row; because export always
	// happens after that row exists, waiting for the same record mutex here
	// either lets that earlier write commit first or proves that any later write
	// will observe the migration and fail. Without this serialization the
	// package can capture the pre-write workspace.json even though the operator
	// received a successful permission response.
	recordUnlock, err := workspace.LockRecord(ctx, state, migration.Task)
	if err != nil {
		return fmt.Errorf("lock migration source task record: %w", err)
	}
	defer recordUnlock()
	item, err := workspace.Open(ctx, state, migration.Task)
	if err != nil {
		return fmt.Errorf("reopen locked migration source workspace: %w", err)
	}
	if item.InPlace {
		return errors.New("in-place workspaces cannot be migrated as checkpoint packages")
	}
	if err := validateMigrationWorkspacePathBinding(ctx, service, item); err != nil {
		return fmt.Errorf("validate migration source workspace binding: %w", err)
	}
	active, err := serviceMigrationDrainActive(ctx, service, migration.Task)
	if err != nil {
		return fmt.Errorf("recheck migration drain: %w", err)
	}
	if active {
		return errors.New("migration export claimed while source drain is still active")
	}
	cfg, err := taskConfig(state, item)
	if err != nil {
		return fmt.Errorf("reconstruct migration source task config: %w", err)
	}
	processes, err := t3.CountManagedProcesses(ctx, cfg)
	if err != nil {
		return fmt.Errorf("inspect migration source background processes: %w", err)
	}
	if processes != 0 {
		return fmt.Errorf("migration source has %d managed background processes that may still write", processes)
	}
	checkpointID, err := t3.CreateCheckpoint(ctx, item.Path)
	if err != nil {
		return fmt.Errorf("create migration source checkpoint: %w", err)
	}
	turnSnapshotCheckpointIDs, err := migrationTurnSnapshotCheckpointIDs(ctx, service, migration.Task)
	if err != nil {
		return err
	}
	packageData, err := buildServiceMigrationPackage(ctx, state, item, checkpointID, turnSnapshotCheckpointIDs)
	if err != nil {
		return err
	}
	artifactName := t3.ServiceMigrationArtifactName(migration)
	if err := service.ReplaceServiceArtifacts(ctx, migration.Task, []t3.ServiceArtifactSnapshot{{Name: artifactName, Data: packageData, SourceModTime: time.Now().UTC(), Present: true}}); err != nil {
		return fmt.Errorf("publish migration package artifact: %w", err)
	}
	_, err = service.CompleteServiceMigrationExport(ctx, migration.Task, service.WorkerID(), artifactName, checkpointID)
	if errors.Is(err, t3.ErrServiceMigrationConflict) {
		// The artifact name embeds this claim's migration revision, so no other
		// exporter can legitimately depend on these exact bytes. If SQL ownership
		// was lost after publication, remove them immediately; a crash before
		// this cleanup is still covered by prefix cleanup when the workflow closes.
		_ = service.ReplaceServiceArtifacts(ctx, migration.Task, []t3.ServiceArtifactSnapshot{{Name: artifactName, Present: false}})
	}
	return err
}

func validMigrationPackagePath(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsRune(name, '\x00') {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean != name || clean == "." || strings.HasPrefix(clean, "../") || clean == ".." {
		return false
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validateMigrationPackageEntryName(name string) error {
	if !validMigrationPackagePath(name) {
		return fmt.Errorf("migration package entry %q has an unsafe path", name)
	}
	switch name {
	case "manifest.json", "migration.bundle", "workspace.json", "patch.diff", "patch.json", "evidence.json", "artifact-errors.jsonl", "restore-history.jsonl":
		return nil
	}
	if strings.HasPrefix(name, workspace.RestoreArtifactDirectory+"/") {
		parts := strings.Split(strings.TrimPrefix(name, workspace.RestoreArtifactDirectory+"/"), "/")
		if len(parts) == 3 && len(parts[0]) == 24 {
			if _, decodeErr := hex.DecodeString(parts[0]); decodeErr == nil {
				if _, _, ok := workspace.ValidateRestoreArtifactKey(parts[1] + "/" + parts[2]); ok {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("migration package entry %q is outside the closed artifact vocabulary", name)
}

func inspectServiceMigrationPackage(data []byte) (serviceMigrationManifest, map[string]serviceMigrationPackageEntry, error) {
	if len(data) > t3.ServiceArtifactTransportMaxBytes {
		return serviceMigrationManifest{}, nil, fmt.Errorf("migration package exceeds transport limit of %d bytes", t3.ServiceArtifactTransportMaxBytes)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return serviceMigrationManifest{}, nil, fmt.Errorf("open migration package gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	entries := map[string]serviceMigrationPackageEntry{}
	var manifest serviceMigrationManifest
	var total int64
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return manifest, nil, fmt.Errorf("read migration package tar: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			return manifest, nil, fmt.Errorf("migration package entry %q is not a regular file", header.Name)
		}
		if err := validateMigrationPackageEntryName(header.Name); err != nil {
			return manifest, nil, err
		}
		if header.Size < 0 || header.Size > serviceMigrationPackageMaxUncompressedBytes {
			return manifest, nil, fmt.Errorf("migration package entry %q has invalid size", header.Name)
		}
		total += header.Size
		if total > serviceMigrationPackageMaxUncompressedBytes {
			return manifest, nil, fmt.Errorf("migration package exceeds uncompressed limit of %d bytes", serviceMigrationPackageMaxUncompressedBytes)
		}
		if _, duplicate := entries[header.Name]; duplicate {
			return manifest, nil, fmt.Errorf("migration package entry %q is duplicated", header.Name)
		}
		var copyErr error
		if header.Name == "manifest.json" {
			if header.Size > serviceMigrationManifestMaxBytes {
				return manifest, nil, errors.New("migration package manifest exceeds fixed bound")
			}
			raw := make([]byte, header.Size)
			if _, err := io.ReadFull(tr, raw); err != nil {
				return manifest, nil, fmt.Errorf("read migration package manifest: %w", err)
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				return manifest, nil, fmt.Errorf("parse migration package manifest: %w", err)
			}
		} else {
			_, copyErr = io.Copy(io.Discard, io.LimitReader(tr, header.Size))
		}
		if copyErr != nil {
			return manifest, nil, fmt.Errorf("scan migration package entry %q: %w", header.Name, copyErr)
		}
		entries[header.Name] = serviceMigrationPackageEntry{Size: header.Size, ModTime: header.ModTime, Mode: header.Mode}
	}
	if manifest.Version != serviceMigrationPackageVersion || manifest.Task == "" || manifest.CheckpointID == "" {
		return manifest, nil, errors.New("migration package manifest is missing or unsupported")
	}
	if entries["migration.bundle"].Size == 0 || entries["workspace.json"].Size == 0 {
		return manifest, nil, errors.New("migration package is missing checkpoint bundle or workspace record")
	}
	return manifest, entries, nil
}

func writeMigrationPackageFile(root *os.Root, name string, input io.Reader, size int64, mode int64, modTime time.Time) error {
	dir := filepath.Dir(name)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if info, err := root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("migration target %s exists and is not a regular file", name)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strings.HasPrefix(name, workspace.RestoreArtifactDirectory+"/") {
		existing, err := root.ReadFile(name)
		switch {
		case err == nil:
			// Restore artifact keys are immutable operator evidence. A retry may
			// legitimately meet the exact bytes it already wrote, but a byte
			// conflict means two different evidence payloads claim one checkpoint
			// key. Preserve the target copy and fail closed rather than letting
			// transport overwrite one side's audit trail.
			if size < 0 || size > int64(len(existing)) {
				return fmt.Errorf("migration restore artifact %s conflicts with preserved target evidence", name)
			}
			payload, readErr := io.ReadAll(io.LimitReader(input, size+1))
			if readErr != nil {
				return fmt.Errorf("compare migration restore artifact %s: %w", name, readErr)
			}
			if int64(len(payload)) != size || !bytes.Equal(payload, existing) {
				return fmt.Errorf("migration restore artifact %s conflicts with preserved target evidence", name)
			}
			return nil
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("inspect preserved migration restore artifact %s: %w", name, err)
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".migration-"+hex.EncodeToString(random[:])+".tmp")
	file, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = file.Close()
		_ = root.Remove(tmp)
	}
	written, copyErr := io.Copy(file, input)
	if copyErr == nil && written != size {
		copyErr = fmt.Errorf("migration entry size mismatch: wrote %d of %d bytes", written, size)
	}
	if copyErr == nil {
		copyErr = file.Sync()
	}
	if closeErr := file.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		cleanup()
		return copyErr
	}
	if !modTime.IsZero() {
		if err := root.Chtimes(tmp, modTime, modTime); err != nil {
			cleanup()
			return err
		}
	}
	if err := replaceMigrationPackageFile(root, tmp, name); err != nil {
		cleanup()
		return err
	}
	if mode != 0 {
		// Package files are operator evidence, not executable input. Preserve only
		// owner readability and never propagate executable/group/other bits.
		if err := root.Chmod(name, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// migrationTargetWorkspaceBackupName keys the pre-import task record to the
// immutable migration checkpoint rather than to the task alone. A later
// migration generation therefore cannot mistake the previous generation's
// recovery metadata for its own pre-import state.
func migrationTargetWorkspaceBackupName(checkpoint string) string {
	return serviceMigrationTargetWorkspaceBackupPrefix + checkpoint + ".json"
}

// writeMigrationTargetWorkspaceBackupOnce preserves the exact target-local
// workspace.json bytes before the first destructive import mutation. The file
// is created with no-replace semantics because retrying a partially applied
// import must not overwrite the original target metadata with the migrated
// metadata written by that partial attempt. An existing object is therefore
// left untouched; unlock validates it before trusting it.
func writeMigrationTargetWorkspaceBackupOnce(root *os.Root, checkpoint string, workspaceJSON []byte) error {
	name := migrationTargetWorkspaceBackupName(checkpoint)
	if len(workspaceJSON) == 0 || len(workspaceJSON) > serviceMigrationManifestMaxBytes {
		return errors.New("migration target workspace record backup exceeds fixed bounds")
	}
	if info, err := root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("migration target workspace backup exists and is not a regular file")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect migration target workspace backup: %w", err)
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp := ".migration-workspace-backup-" + hex.EncodeToString(random[:]) + ".tmp"
	file, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = file.Close()
		_ = root.Remove(tmp)
	}
	var writeErr error
	if _, err := file.Write(workspaceJSON); err != nil {
		writeErr = err
	} else if err := file.Sync(); err != nil {
		writeErr = err
	}
	if err := file.Close(); writeErr == nil {
		writeErr = err
	}
	if writeErr != nil {
		cleanup()
		return fmt.Errorf("write migration target workspace backup: %w", writeErr)
	}
	// Hard-link publication is the no-replace half of the atomic-write idiom:
	// the temporary inode is complete and synced before the recovery name can
	// become visible, while an already-published first attempt always wins.
	if err := root.Link(tmp, name); err != nil {
		cleanup()
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return fmt.Errorf("publish migration target workspace backup: %w", err)
	}
	if err := root.Remove(tmp); err != nil {
		return fmt.Errorf("remove temporary migration target workspace backup: %w", err)
	}
	// Undo begins immediately after this point. The backup is useful after a
	// host crash only if the directory entry itself is durable, not merely the
	// file bytes inside a still-volatile inode.
	if err := workspace.SyncDirectoryChain(root); err != nil {
		return fmt.Errorf("sync migration target workspace backup directory: %w", err)
	}
	return nil
}

// readMigrationTargetWorkspaceBackup validates the preserved target record
// against the current immutable task identity/policy before unlock uses it to
// reverse import-time metadata mutation. validateMigrationWorkspaceRecord is
// reused deliberately: the same fields that must match the migration package
// are exactly the fields rollback may not silently rewrite. Target-local
// topology is then compared separately because the package validator
// intentionally ignores it.
func readMigrationTargetWorkspaceBackup(root *os.Root, checkpoint string, current workspace.Workspace) (workspace.Workspace, []byte, error) {
	name := migrationTargetWorkspaceBackupName(checkpoint)
	raw, err := root.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return workspace.Workspace{}, nil, errors.New("migration target pre-import workspace metadata backup is missing")
	}
	if err != nil {
		return workspace.Workspace{}, nil, fmt.Errorf("read migration target workspace backup: %w", err)
	}
	if len(raw) > serviceMigrationManifestMaxBytes {
		return workspace.Workspace{}, nil, errors.New("migration target workspace backup exceeds fixed bounds")
	}
	backup, err := validateMigrationWorkspaceRecord(raw, current)
	if err != nil {
		return workspace.Workspace{}, nil, fmt.Errorf("validate migration target workspace backup: %w", err)
	}
	if backup.Repository != current.Repository || backup.Path != current.Path || backup.GitCommonDir != current.GitCommonDir {
		return workspace.Workspace{}, nil, errors.New("migration target workspace backup does not match target-local checkout topology")
	}
	return backup, raw, nil
}

func extractServiceMigrationBundle(data []byte) (string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return "", errors.New("migration package is missing checkpoint bundle")
		}
		if err != nil {
			return "", err
		}
		if header.Name != "migration.bundle" {
			if _, err := io.Copy(io.Discard, io.LimitReader(tr, header.Size)); err != nil {
				return "", err
			}
			continue
		}
		file, err := os.CreateTemp("", "coder-migration-import-*.bundle")
		if err != nil {
			return "", err
		}
		path := file.Name()
		if _, err := io.Copy(file, io.LimitReader(tr, header.Size)); err != nil {
			_ = file.Close()
			_ = os.Remove(path)
			return "", err
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(path)
			return "", err
		}
		return path, nil
	}
}

func extractServiceMigrationFiles(data []byte, root *os.Root) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if header.Name == "manifest.json" || header.Name == "migration.bundle" || header.Name == "workspace.json" {
			if _, err := io.Copy(io.Discard, io.LimitReader(tr, header.Size)); err != nil {
				return err
			}
			continue
		}
		name := header.Name
		if name == "restore-history.jsonl" {
			// Never replace the target's append-only audit directly during bulk
			// extraction. Stage the transported source bytes first; a later atomic
			// merge can then crash anywhere without a window in which neither the
			// old target history nor the merged replacement exists.
			name = serviceMigrationRestoreHistoryStaging
		}
		if err := writeMigrationPackageFile(root, name, tr, header.Size, header.Mode, header.ModTime); err != nil {
			return fmt.Errorf("extract migration entry %q: %w", header.Name, err)
		}
	}
}

// mergeServiceMigrationRestoreHistory atomically combines the staged source
// audit with whatever target audit exists after the destructive checkpoint has
// been applied. The source file is staged rather than extracted over the target
// precisely so crash recovery retains at least one complete copy at every step.
func mergeServiceMigrationRestoreHistory(root *os.Root) error {
	var sourceHistory []byte
	sourceExists := false
	if raw, err := root.ReadFile(serviceMigrationRestoreHistoryStaging); err == nil {
		if len(raw) > 16<<20 {
			return errors.New("transported migration restore history exceeds 16 MiB merge bound")
		}
		sourceHistory = raw
		sourceExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read staged migration restore history: %w", err)
	}
	var targetHistory []byte
	targetExists := false
	if raw, err := root.ReadFile("restore-history.jsonl"); err == nil {
		if len(raw) > 16<<20 {
			return errors.New("migration target restore history exceeds 16 MiB merge bound")
		}
		targetHistory = raw
		targetExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read migration target restore history: %w", err)
	}
	if sourceExists {
		targetHistory = stripTransportedRestoreHistoryPrefix(targetHistory, sourceHistory)
	}
	if sourceExists || targetExists {
		merged := append([]byte(nil), sourceHistory...)
		targetHistory = bytes.TrimLeft(targetHistory, "\r\n")
		if len(merged) != 0 && len(targetHistory) != 0 && merged[len(merged)-1] != '\n' {
			merged = append(merged, '\n')
		}
		merged = append(merged, targetHistory...)
		if len(merged) != 0 && merged[len(merged)-1] != '\n' {
			merged = append(merged, '\n')
		}
		if err := writeMigrationPackageFile(root, "restore-history.jsonl", bytes.NewReader(merged), int64(len(merged)), 0o600, time.Now().UTC()); err != nil {
			return fmt.Errorf("write merged migration restore history: %w", err)
		}
	}
	if err := root.Remove(serviceMigrationRestoreHistoryStaging); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove staged migration restore history: %w", err)
	}
	return nil
}

// stripTransportedRestoreHistoryPrefix removes the source history already
// merged by a previous import attempt before appending the target's preserved
// audit again on retry. The package is immutable, so an exact prefix match is
// evidence of duplication rather than independent operator history. A partial
// or different prefix is preserved verbatim because audit bytes are append-only
// evidence, not data to normalize away.
func stripTransportedRestoreHistoryPrefix(target, source []byte) []byte {
	if len(source) == 0 || !bytes.HasPrefix(target, source) {
		return target
	}
	rest := target[len(source):]
	if len(rest) == 0 {
		return nil
	}
	sourceEndsAtRecordBoundary := source[len(source)-1] == '\n'
	restStartsAtRecordBoundary := rest[0] == '\n' || rest[0] == '\r'
	if !sourceEndsAtRecordBoundary && !restStartsAtRecordBoundary {
		return target
	}
	return bytes.TrimLeft(rest, "\r\n")
}

// validateMigrationRestoreArtifactConflicts performs the immutable-evidence
// collision check before any destructive undo. The extraction path repeats the
// same check as a race guard; doing it here as well keeps a retryable evidence
// conflict from being discovered only after the target worktree was replaced.
func validateMigrationRestoreArtifactConflicts(data []byte, root *os.Root, entries map[string]serviceMigrationPackageEntry) error {
	for name, entry := range entries {
		if !strings.HasPrefix(name, workspace.RestoreArtifactDirectory+"/") {
			continue
		}
		existing, err := root.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect preserved migration restore artifact %s: %w", name, err)
		}
		payload, err := readServiceMigrationPackageEntry(data, name, entry.Size)
		if err != nil {
			return fmt.Errorf("read migration restore artifact %s for collision preflight: %w", name, err)
		}
		if !bytes.Equal(payload, existing) {
			return fmt.Errorf("migration restore artifact %s conflicts with preserved target evidence", name)
		}
	}
	return nil
}

// importServiceMigration applies a verified package at the target worker. The
// ordering is fail-closed: validate package shape and workspace identity,
// materialize checkpoint refs, create and record a target safety checkpoint,
// then mutate files. A crash after mutation leaves the migration in importing;
// retry reapplies the same immutable package instead of guessing whether it partially ran.
func importServiceMigration(ctx context.Context, state string, service *t3.Service, migration t3.ServiceMigration) error {
	artifact, err := service.ReadServiceArtifact(ctx, migration.Task, migration.ArtifactName)
	if err != nil {
		return fmt.Errorf("read migration package artifact: %w", err)
	}
	if artifact.Meta.Publisher != migration.SourcePlacement {
		return fmt.Errorf("migration package publisher %q does not match source placement", artifact.Meta.Publisher)
	}
	manifest, packageEntries, err := inspectServiceMigrationPackage(artifact.Data)
	if err != nil {
		return err
	}
	if manifest.Task != migration.Task || manifest.CheckpointID != migration.CheckpointID {
		return errors.New("migration package manifest does not match the durable migration row")
	}
	unlock, err := workspace.Lock(ctx, state, migration.Task)
	if err != nil {
		return err
	}
	defer unlock()
	item, err := workspace.Open(ctx, state, migration.Task)
	if err != nil {
		return fmt.Errorf("reopen locked migration target workspace: %w", err)
	}
	if item.InPlace {
		return errors.New("in-place workspaces cannot be migration targets")
	}
	if err := validateMigrationWorkspacePathBinding(ctx, service, item); err != nil {
		return fmt.Errorf("validate migration target workspace binding: %w", err)
	}
	if item.Base != manifest.BaseCommit {
		return errors.New("migration target workspace identity does not match package")
	}
	workspaceRaw, err := readServiceMigrationPackageEntry(artifact.Data, "workspace.json", serviceMigrationManifestMaxBytes)
	if err != nil {
		return err
	}
	packageWorkspace, err := validateMigrationWorkspaceRecord(workspaceRaw, item)
	if err != nil {
		return err
	}
	if item.Base != "" {
		if err := workspace.MigrationObjectExists(ctx, item.Path, item.Base); err != nil {
			return fmt.Errorf("migration target lacks package base object: %w", err)
		}
	}
	bundlePath, err := extractServiceMigrationBundle(artifact.Data)
	if err != nil {
		return err
	}
	defer os.Remove(bundlePath)
	checkpointIDs := append([]string(nil), manifest.CheckpointIDs...)
	if len(checkpointIDs) > serviceMigrationPackageMaxCheckpointIDs {
		return fmt.Errorf("migration package checkpoint count exceeds fixed bound of %d", serviceMigrationPackageMaxCheckpointIDs)
	}
	if len(checkpointIDs) == 0 {
		// Version-one packages written before audit checkpoint transport still
		// name only the current checkpoint. Treat that as the minimal valid set;
		// new exporters always include it explicitly.
		checkpointIDs = []string{migration.CheckpointID}
	}
	idSeen := make(map[string]bool, len(checkpointIDs))
	refs := make([]string, 0, 3*len(checkpointIDs))
	currentIncluded := false
	for _, id := range checkpointIDs {
		if id == migration.CheckpointID {
			currentIncluded = true
		}
		if idSeen[id] {
			continue
		}
		idSeen[id] = true
		commitRef, indexRef, metaRef, err := t3.CheckpointRefs(id)
		if err != nil {
			return fmt.Errorf("migration package contains malformed checkpoint id: %w", err)
		}
		refs = append(refs, commitRef, indexRef, metaRef)
	}
	if !currentIncluded {
		return errors.New("migration package checkpoint set omits the current checkpoint")
	}
	if err := workspace.FetchMigrationBundleRefs(ctx, item.Path, bundlePath, refs); err != nil {
		return err
	}
	for _, ref := range refs {
		if err := workspace.MigrationObjectExists(ctx, item.Path, ref); err != nil {
			return fmt.Errorf("migration package did not materialize %s: %w", ref, err)
		}
	}
	publicationCommitIDs, err := migrationPublicationCommitIDs(packageWorkspace)
	if err != nil {
		return fmt.Errorf("validate transported publication metadata: %w", err)
	}
	if len(manifest.PublicationCommitIDs) > serviceMigrationPackageMaxCheckpointIDs {
		return fmt.Errorf("migration package publication object count exceeds fixed bound of %d", serviceMigrationPackageMaxCheckpointIDs)
	}
	metadataPublicationIDs := make(map[string]bool, len(publicationCommitIDs))
	for _, commit := range publicationCommitIDs {
		metadataPublicationIDs[commit] = true
	}
	expectedPublicationIDs := map[string]bool{}
	for _, commit := range manifest.PublicationCommitIDs {
		if !validMigrationCommitID(commit) {
			return fmt.Errorf("migration package contains malformed publication commit id %q", commit)
		}
		if expectedPublicationIDs[commit] {
			return fmt.Errorf("migration package repeats publication commit id %s", commit)
		}
		expectedPublicationIDs[commit] = true
		if !metadataPublicationIDs[commit] {
			return fmt.Errorf("migration package expects publication commit %s not named by workspace metadata", commit)
		}
		if err := workspace.MigrationObjectExists(ctx, item.Path, commit+"^{commit}"); err != nil {
			return fmt.Errorf("migration package did not materialize publication commit %s: %w", commit, err)
		}
	}
	cfg, err := taskConfig(state, item)
	if err != nil {
		return fmt.Errorf("reconstruct migration target task config: %w", err)
	}
	processes, err := t3.CountManagedProcesses(ctx, cfg)
	if err != nil {
		return fmt.Errorf("inspect migration target background processes: %w", err)
	}
	if processes != 0 {
		return fmt.Errorf("migration target has %d managed background processes that may still write", processes)
	}
	taskDir, err := workspace.TaskDir(state, migration.Task)
	if err != nil {
		return fmt.Errorf("validate migration target task directory: %w", err)
	}
	root, err := os.OpenRoot(taskDir)
	if err != nil {
		return fmt.Errorf("open migration target task directory: %w", err)
	}
	defer root.Close()
	if err := validateMigrationRestoreArtifactConflicts(artifact.Data, root, packageEntries); err != nil {
		return err
	}
	safety := migration.TargetSafetyCheckpoint
	if safety == "" {
		// The first destructive attempt is the only one that can still know the
		// target's pre-import workspace metadata. Preserve those exact bytes before
		// creating/recording the safety checkpoint: once the SQL safety field exists,
		// a previous process may already have started Undo and the mutable metadata
		// on disk can no longer be assumed to be pre-import evidence.
		workspaceJSON, err := root.ReadFile("workspace.json")
		if err != nil {
			return fmt.Errorf("read pre-import target workspace record: %w", err)
		}
		if err := writeMigrationTargetWorkspaceBackupOnce(root, migration.CheckpointID, workspaceJSON); err != nil {
			return err
		}
		safety, err = t3.CreateCheckpoint(ctx, item.Path)
		if err != nil {
			return fmt.Errorf("create migration target safety checkpoint: %w", err)
		}
		if _, err := service.RecordServiceMigrationImportSafety(ctx, migration.Task, service.WorkerID(), safety); err != nil {
			return fmt.Errorf("record migration target safety checkpoint before mutation: %w", err)
		}
	}
	// Prove ownership after acquiring the workspace lock and immediately before
	// the first destructive mutation, even when the safety checkpoint already
	// exists. A stale import worker can otherwise wait behind an unlock rollback,
	// reacquire the lock with an otherwise valid immutable package, and overwrite
	// that rollback; rejecting only the later SQL completion would be too late.
	// Renewal is the fencing write here because it changes no semantic migration
	// state while atomically verifying state and worker ownership.
	if err := service.RenewServiceMigrationClaim(ctx, migration.Task, service.WorkerID(), t3.ServiceMigrationImporting); err != nil {
		return fmt.Errorf("confirm migration import ownership before mutation: %w", err)
	}
	// Retry must never replace the first pre-import safety checkpoint with a
	// checkpoint of the partially migrated target. The metadata backup is not
	// required for deterministic import itself: it is needed only if the
	// operator later chooses the explicit unlock branch, and unlock validates
	// it again before using it. Making import depend on that recovery artifact
	// would turn its accidental deletion into a permanent migration deadlock.
	// The SQL row names the first pre-import safety checkpoint for this migration
	// generation. Append the same pointer to local audit before Undo as well; the
	// audit survives later operator inspection even when a retry crashes before it
	// can complete the coordination-row transition.
	if err := workspace.AppendRestoreAudit(state, migration.Task, workspace.RestoreAuditEntry{
		Checkpoint:       migration.CheckpointID,
		SafetyCheckpoint: safety,
		Status:           "migration-started",
	}); err != nil {
		return fmt.Errorf("append pre-migration restore audit: %w", err)
	}
	if err := t3.UndoCheckpoint(ctx, item.Path, migration.CheckpointID); err != nil {
		return fmt.Errorf("apply migration checkpoint (target safety checkpoint %s): %w", safety, err)
	}
	// Checkpoint is operational current-restore state rather than immutable
	// identity/policy. Once the migration checkpoint has been applied, the
	// target-local record must name that exact ref; leaving the pre-migration
	// checkpoint would make ordinary restore target objects this machine may
	// never have possessed.
	// Thread and approval mode are operator-mutable session state rather than
	// immutable task identity. The package carries their source values for the
	// same reason it carries the current checkpoint: a target scan performed
	// before `/fork` or an approval-mode change must not make the migration
	// impossible, and post-migration resume must continue the exact session
	// policy the operator most recently chose. Publication metadata is likewise
	// operator-produced state; without transporting it, a migrated task would
	// forget whether the exact reviewed patch had already been published and
	// could turn a subsequent publish retry into a duplicate remote operation.
	// Merge those package fields into the freshest target record instead of
	// serializing the pre-import snapshot over a concurrent permission change.
	item, err = workspace.Update(ctx, state, item.ID, func(next *workspace.Workspace) error {
		next.Checkpoint = migration.CheckpointID
		next.Thread = packageWorkspace.Thread
		next.ApprovalMode = packageWorkspace.ApprovalMode
		next.PublishedURL = packageWorkspace.PublishedURL
		next.PublishedBranch = packageWorkspace.PublishedBranch
		next.PublishedCommit = packageWorkspace.PublishedCommit
		next.PublishedAt = packageWorkspace.PublishedAt
		next.PublishPendingCommits = append([]string(nil), packageWorkspace.PublishPendingCommits...)
		next.PublishUpdatedAt = packageWorkspace.PublishUpdatedAt
		return nil
	})
	if err != nil {
		return fmt.Errorf("record migrated checkpoint in target workspace: %w", err)
	}
	exported, err := serviceWorkspaceFor(ctx, state, item.ID)
	if err != nil {
		return fmt.Errorf("rebuild migrated workspace heartbeat metadata: %w", err)
	}
	if err := service.UpdateWorkspaceMetadata(item.ID, exported.Metadata); err != nil {
		return fmt.Errorf("refresh migrated workspace heartbeat metadata: %w", err)
	}
	if err := service.PublishWorkerHeartbeatNow(ctx, item.ID); err != nil {
		return fmt.Errorf("publish migrated workspace heartbeat before routing completion: %w", err)
	}
	// Current review artifacts describe the bytes being replaced, so package
	// omission is meaningful for them and stale target copies must not survive.
	// Restore audit history is different: it is append-only operator evidence,
	// not a description of the current patch. Keep the existing target file in
	// place while extraction stages the transported source history separately;
	// the final merge is one atomic replacement, so a crash cannot strand the
	// task with neither audit copy.
	for _, name := range []string{"patch.diff", "patch.json", "evidence.json", "artifact-errors.jsonl"} {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale migration target artifact %s: %w", name, err)
		}
	}
	if err := extractServiceMigrationFiles(artifact.Data, root); err != nil {
		return err
	}
	if err := mergeServiceMigrationRestoreHistory(root); err != nil {
		return err
	}
	// Migration import is a destructive restore even though its target bytes are
	// reconstructed from a checkpoint rather than chosen interactively. Append
	// the same safety-checkpoint pointer shape used by ordinary undo after the
	// transported source history has landed; if completion or the process then
	// crashes, the target still has a durable local path back to its pre-import
	// state. Repeated retries may append repeated truthful application records,
	// which is safer than rewriting or dropping audit history.
	if err := workspace.AppendRestoreAudit(state, migration.Task, workspace.RestoreAuditEntry{
		Checkpoint:       migration.CheckpointID,
		SafetyCheckpoint: safety,
		Status:           "migration-restored",
	}); err != nil {
		return fmt.Errorf("append migration restore audit: %w", err)
	}
	// Each extracted file was synced individually, but host-crash durability also
	// depends on the renames and parent directory entries. Flush that metadata
	// before committing the SQL completion transition; otherwise a crash could
	// leave migration completed while the evidence files it claims to transport
	// are missing or only partially reachable. Retry remains safe because the
	// same immutable package is extracted again.
	directories := make([]string, 0, len(packageEntries))
	for name := range packageEntries {
		directories = append(directories, filepath.Dir(name))
	}
	if err := workspace.SyncDirectoryChain(root, directories...); err != nil {
		return fmt.Errorf("sync migration target directories: %w", err)
	}
	// Routing completion is the point after which scan replication may normally
	// treat this execution domain as authoritative. Publish the fixed review
	// artifacts before that transition as part of import itself: the package is
	// the authoritative proof of which mutable artifacts existed at migration
	// time, so absent files may tombstone even a replica originally published by
	// the source. Scan recovery remains available, but making replication part
	// of the owned step prevents a completed migration from leaving stale remote
	// patch/evidence bytes merely because the first target scan is delayed.
	if err := replicateServiceTaskArtifactsThroughService(ctx, service, state, migration.Task); err != nil {
		return fmt.Errorf("replicate migrated review artifacts before routing completion: %w", err)
	}
	_, err = service.CompleteServiceMigrationImport(ctx, migration.Task, service.WorkerID(), safety)
	return err
}

// unlockServiceMigration performs the target-owned half of the explicit
// conflict-resolution branch. It is intentionally more than a Git undo: import
// also rewrote mutable workspace.json session/publication fields, so abandoning
// the migration must restore the exact pre-import metadata backup as well as
// the worktree bytes. The operation remains retryable; a crash or SQL ownership
// loss after local restoration merely causes the same checkpoint and backup to
// be applied again.
func unlockServiceMigration(ctx context.Context, state string, service *t3.Service, migration t3.ServiceMigration) error {
	if migration.TargetSafetyCheckpoint == "" {
		return errors.New("migration unlock requires the pre-import target safety checkpoint")
	}
	unlock, err := workspace.Lock(ctx, state, migration.Task)
	if err != nil {
		return err
	}
	defer unlock()
	item, err := workspace.Open(ctx, state, migration.Task)
	if err != nil {
		return fmt.Errorf("reopen locked migration unlock target workspace: %w", err)
	}
	if item.InPlace {
		return errors.New("in-place workspaces cannot be migration unlock targets")
	}
	taskDir, err := workspace.TaskDir(state, migration.Task)
	if err != nil {
		return fmt.Errorf("validate migration unlock target task directory: %w", err)
	}
	root, err := os.OpenRoot(taskDir)
	if err != nil {
		return fmt.Errorf("open migration unlock target task directory: %w", err)
	}
	defer root.Close()
	backupItem, backupRaw, err := readMigrationTargetWorkspaceBackup(root, migration.CheckpointID, item)
	if err != nil {
		return err
	}
	// Unlike import, unlock moves in the opposite direction from retry. A worker
	// whose claim was requeued while it was partitioned must therefore prove it
	// still owns the live unlock row after acquiring the workspace lock and
	// immediately before the first destructive restore mutation. Otherwise a
	// stale unlocker could wait behind a retried import and then undo that
	// import even though the operator had already abandoned rollback.
	if err := service.RenewServiceMigrationClaim(ctx, migration.Task, service.WorkerID(), t3.ServiceMigrationUnlocking); err != nil {
		return fmt.Errorf("confirm migration unlock ownership before mutation: %w", err)
	}

	restore := restoreTaskCheckpointWithArtifactHistoryOptions(ctx, state, backupItem, migration.TargetSafetyCheckpoint, io.Discard, taskRestoreOptions{
		ValidateRouting: false,
		SessionStore:    service.ThreadStore(),
		// Migration v0 deliberately requires active threads and the target scan
		// checkout to use the same absolute workdir spelling across machines. A
		// shared-store scan therefore cannot distinguish a paused source approval
		// (which belongs to the untouched source machine and is precisely what the
		// operator will answer after routing is released) from target-local durable
		// state. Rolling back to the first pre-import checkpoint is safe for the
		// latter too because it moves the target back toward the bytes those threads
		// expected; the migration package state being discarded is foreign to them.
		SkipThreadStatePreflight: true,
	})
	appendAudit := func(status string, cause error) error {
		if restore.Restore.SafetyCheckpoint == "" {
			// Restore creates the mandatory safety checkpoint before mutation. Its
			// absence proves no rollback mutation began, so there is no partial
			// post-unlock state that must be pointed to by append-only audit.
			return nil
		}
		entry := workspace.RestoreAuditEntry{
			Checkpoint:       migration.TargetSafetyCheckpoint,
			SafetyCheckpoint: restore.Restore.SafetyCheckpoint,
			Status:           status,
			ArtifactWarning:  restore.ArtifactWarning,
			Artifacts:        restore.Artifacts,
		}
		if cause != nil {
			entry.Error = cause.Error()
		}
		return workspace.AppendRestoreAudit(state, migration.Task, entry)
	}
	if restore.Err != nil {
		err := restore.Err
		if auditErr := appendAudit("failed", err); auditErr != nil {
			err = errors.Join(err, fmt.Errorf("append failed migration unlock audit: %w", auditErr))
		}
		return err
	}

	// Undo restored the checkout but not the task record: import may already
	// have replaced workspace.json with the source session's mutable thread,
	// approval, checkpoint and publication fields. Put back the exact validated
	// pre-import bytes before the SQL row is allowed to release routing back to
	// the source. Failure here is retryable even though Undo already ran.
	if err := writeMigrationPackageFile(root, "workspace.json", bytes.NewReader(backupRaw), int64(len(backupRaw)), 0o600, time.Now().UTC()); err != nil {
		err = fmt.Errorf("restore pre-import target workspace metadata: %w", err)
		if auditErr := appendAudit("failed", err); auditErr != nil {
			err = errors.Join(err, fmt.Errorf("append failed migration unlock audit: %w", auditErr))
		}
		return err
	}
	if err := workspace.SyncDirectoryChain(root); err != nil {
		err = fmt.Errorf("sync migration unlock target metadata: %w", err)
		if auditErr := appendAudit("failed", err); auditErr != nil {
			err = errors.Join(err, fmt.Errorf("append failed migration unlock audit: %w", auditErr))
		}
		return err
	}
	if err := appendAudit("migration-unlocked", nil); err != nil {
		return fmt.Errorf("append migration unlock audit: %w", err)
	}
	// The local rollback is complete and durable before this transition. Entering
	// cancelling hands routing release/package cleanup back to the idempotent
	// control-plane reconciliation path used by ordinary cancellation.
	_, err = service.CompleteServiceMigrationUnlock(ctx, migration.Task, service.WorkerID())
	return err
}

// runClaimedMigrationStep renews SQL claim liveness while the worker performs
// potentially large Git/archive I/O. Renewal errors are deliberately ignored:
// losing ownership is already enforced by every completion transition, and a
// transient SQL stall must not cancel otherwise correct local filesystem work.
func runClaimedMigrationStep(ctx context.Context, service *t3.Service, task, worker, workingState string, run func() error) error {
	renewCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				_ = service.RenewServiceMigrationClaim(renewCtx, task, worker, workingState)
			}
		}
	}()
	err := run()
	stop()
	<-done
	return err
}

// processServiceMigrations lets every worker scan claim only the migration
// step owned by its execution domain. Claims are short-lived compare-and-swap
// rows; the scan loop intentionally does not maintain in-memory ownership.
func migrationStepInterrupted(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func processServiceMigrations(ctx context.Context, state string, service *t3.Service) error {
	migrations, err := service.ListServiceMigrations(ctx)
	if err != nil {
		return err
	}
	placement := service.ExecutionPlacement()
	workerID := service.WorkerID()
	var out error
	for _, migration := range migrations {
		switch migration.State {
		case t3.ServiceMigrationExport:
			if migration.SourcePlacement != placement {
				continue
			}
			active, drainErr := serviceMigrationDrainActive(ctx, service, migration.Task)
			if drainErr != nil {
				out = errors.Join(out, fmt.Errorf("inspect migration %s drain: %w", migration.Task, drainErr))
				continue
			}
			if active {
				continue
			}
			claimedMigration, claimed, claimErr := service.ClaimServiceMigration(ctx, migration.Task, t3.ServiceMigrationExport, workerID, migration.Revision)
			if claimErr != nil || !claimed {
				out = errors.Join(out, claimErr)
				continue
			}
			if err := runClaimedMigrationStep(ctx, service, migration.Task, workerID, t3.ServiceMigrationExporting, func() error {
				return exportServiceMigration(ctx, state, service, claimedMigration)
			}); err != nil {
				if migrationStepInterrupted(ctx, err) {
					// Worker shutdown is not package corruption. Leave the SQL claim
					// to its normal stale-requeue path so another live worker can
					// restart the deterministic export instead of forcing an
					// operator through a spurious failed/retry lifecycle.
					out = errors.Join(out, fmt.Errorf("export migration %s interrupted: %w", migration.Task, err))
					continue
				}
				_, failErr := service.FailServiceMigration(ctx, migration.Task, workerID, err)
				out = errors.Join(out, fmt.Errorf("export migration %s: %w", migration.Task, err), failErr)
			}
		case t3.ServiceMigrationExported:
			if migration.TargetPlacement != placement {
				continue
			}
			claimedMigration, claimed, claimErr := service.ClaimServiceMigration(ctx, migration.Task, t3.ServiceMigrationExported, workerID, migration.Revision)
			if claimErr != nil || !claimed {
				out = errors.Join(out, claimErr)
				continue
			}
			if err := runClaimedMigrationStep(ctx, service, migration.Task, workerID, t3.ServiceMigrationImporting, func() error {
				return importServiceMigration(ctx, state, service, claimedMigration)
			}); err != nil {
				if migrationStepInterrupted(ctx, err) {
					// Import is intentionally re-enterable through the immutable
					// package and target safety checkpoint. A shutdown therefore
					// remains a claim-recovery event, not a deterministic failed
					// migration requiring manual retry.
					out = errors.Join(out, fmt.Errorf("import migration %s interrupted: %w", migration.Task, err))
					continue
				}
				// If the import reached its pre-mutation safety checkpoint, record
				// the failed destructive attempt in local append-only audit before
				// changing SQL state. Retry may later overwrite coordination-row
				// metadata, but operators must retain the checkpoint needed to
				// inspect or recover whatever target bytes this attempt replaced.
				if latest, readErr := service.ServiceMigration(ctx, migration.Task); readErr == nil && latest.TargetSafetyCheckpoint != "" {
					auditErr := workspace.AppendRestoreAudit(state, migration.Task, workspace.RestoreAuditEntry{
						Checkpoint:       latest.CheckpointID,
						SafetyCheckpoint: latest.TargetSafetyCheckpoint,
						Status:           "failed",
						Error:            err.Error(),
					})
					if auditErr != nil {
						err = errors.Join(err, fmt.Errorf("append failed migration restore audit: %w", auditErr))
					}
				}
				_, failErr := service.FailServiceMigration(ctx, migration.Task, workerID, err)
				out = errors.Join(out, fmt.Errorf("import migration %s: %w", migration.Task, err), failErr)
			}
		case t3.ServiceMigrationUnlock:
			if migration.TargetPlacement != placement {
				continue
			}
			claimedMigration, claimed, claimErr := service.ClaimServiceMigration(ctx, migration.Task, t3.ServiceMigrationUnlock, workerID, migration.Revision)
			if claimErr != nil || !claimed {
				out = errors.Join(out, claimErr)
				continue
			}
			if err := runClaimedMigrationStep(ctx, service, migration.Task, workerID, t3.ServiceMigrationUnlocking, func() error {
				return unlockServiceMigration(ctx, state, service, claimedMigration)
			}); err != nil {
				if migrationStepInterrupted(ctx, err) {
					// Unlock is re-enterable for the same reason as import: both the
					// checkpoint target and the metadata backup are immutable for
					// this migration generation. Shutdown therefore stays a stale
					// claim recovery event rather than an operator-visible failure.
					out = errors.Join(out, fmt.Errorf("unlock migration %s interrupted: %w", migration.Task, err))
					continue
				}
				_, failErr := service.FailServiceMigrationUnlock(ctx, migration.Task, workerID, err)
				out = errors.Join(out, fmt.Errorf("unlock migration %s: %w", migration.Task, err), failErr)
			}
		}
	}
	return out
}

func readServiceMigrationPackageEntry(data []byte, wanted string, limit int64) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("migration package is missing %s", wanted)
		}
		if err != nil {
			return nil, err
		}
		if header.Name != wanted {
			if _, err := io.Copy(io.Discard, io.LimitReader(tr, header.Size)); err != nil {
				return nil, err
			}
			continue
		}
		if header.Size > limit {
			return nil, fmt.Errorf("migration package entry %s exceeds %d bytes", wanted, limit)
		}
		out := make([]byte, header.Size)
		if _, err := io.ReadFull(tr, out); err != nil {
			return nil, fmt.Errorf("read migration package entry %s: %w", wanted, err)
		}
		return out, nil
	}
}

// validateMigrationWorkspaceRecord proves that the target scan named the same
// task identity and immutable execution policy before any destructive import.
// Path/repository/Git-directory fields are deliberately excluded because they
// are target-local topology; checkpoint, active thread, approval mode and
// publication state are excluded here because they are operator-mutable
// session state transported by the package. Everything else must match exactly so a similarly named but
// differently configured workspace cannot receive the checkout.
func validateMigrationWorkspaceRecord(packageRaw []byte, target workspace.Workspace) (workspace.Workspace, error) {
	var source workspace.Workspace
	decoder := json.NewDecoder(bytes.NewReader(packageRaw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&source); err != nil {
		return workspace.Workspace{}, fmt.Errorf("parse migration workspace record: %w", err)
	}
	if source.ID != target.ID || source.Base != target.Base || source.InPlace != target.InPlace ||
		source.SessionBackend != target.SessionBackend || source.SessionStoreBackend != target.SessionStoreBackend || source.SessionStoreEndpoint != target.SessionStoreEndpoint ||
		source.Model != target.Model ||
		source.BudgetMaxTurns != target.BudgetMaxTurns || source.BudgetMaxInputTokens != target.BudgetMaxInputTokens ||
		source.BudgetMaxOutputTokens != target.BudgetMaxOutputTokens || source.BudgetMaxDuration != target.BudgetMaxDuration || source.BudgetMaxCostUSD != target.BudgetMaxCostUSD ||
		source.SandboxNetwork != target.SandboxNetwork || source.IssueURL != target.IssueURL || source.IssueRepository != target.IssueRepository ||
		source.IssueNumber != target.IssueNumber || source.IssueTitle != target.IssueTitle ||
		!bytes.Equal(source.Policy, target.Policy) || !equalStringSlices(source.FallbackModels, target.FallbackModels) ||
		!equalStringSlices(source.SandboxReadRoots, target.SandboxReadRoots) {
		return workspace.Workspace{}, errors.New("migration target workspace record does not match the package task identity/policy")
	}
	return source, nil
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// validateLocalWorkspaceRouting closes the direct-CLI bypass around service
// migration/routing holds. x/serve admission already consults the durable
// assignment row, but coder resume/revise/restore/publish can open the same shared SQL
// thread without going through that API. This check is intentionally product
// policy rather than a distributed lock: it rejects clearly foreign or frozen
// execution, while the workspace lock and migration drain/package ordering
// remain the actual serialization mechanisms.
func validateLocalWorkspaceRouting(ctx context.Context, state string, item workspace.Workspace) error {
	if item.SessionBackend != workspace.SessionBackendSharedSQL {
		return nil
	}
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		return fmt.Errorf("open service store for local routing preflight: %w", err)
	}
	defer store.Close()
	assignment, err := t3.ReadStoreWorkerAssignment(ctx, store, item.ID)
	switch {
	case errors.Is(err, t3.ErrServiceWorkerAssignmentNotFound):
	case err != nil:
		return fmt.Errorf("inspect local worker assignment: %w", err)
	case assignment.State == t3.ServiceWorkerAssignmentRevoked:
		return fmt.Errorf("%w: task routing has been retired", t3.ErrServiceWorkerAssignmentRevoked)
	case assignment.State == t3.ServiceWorkerAssignmentMigrating:
		return fmt.Errorf("%w: checkout migration is in progress", t3.ErrServiceWorkerAssignmentMigrating)
	case assignment.Placement != "" && assignment.Placement != store.ExecutionPlacement():
		return fmt.Errorf("%w: task is assigned to a different execution domain", t3.ErrServiceWorkerAssignmentConflict)
	}
	migration, err := store.ServiceMigration(ctx, item.ID)
	if errors.Is(err, t3.ErrServiceMigrationNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect checkout migration: %w", err)
	}
	if migration.State != t3.ServiceMigrationCompleted && migration.State != t3.ServiceMigrationCancelled {
		return fmt.Errorf("%w: checkout migration is %s", t3.ErrServiceMigrationConflict, migration.State)
	}
	return nil
}

// validateLocalWorkspaceRoutingForRestore preserves one deliberate emergency
// exception to the strict migration hold: after a failed import, the operator
// may restore exactly the durable target safety checkpoint on the target
// execution domain. That is the documented reverse operation for the
// destructive import, not a way to continue ordinary work while routing is
// frozen; resume/revise/publish still use validateLocalWorkspaceRouting.
func validateLocalWorkspaceRoutingForRestore(ctx context.Context, state string, item workspace.Workspace, target string) error {
	strictErr := validateLocalWorkspaceRouting(ctx, state, item)
	if strictErr == nil {
		return nil
	}
	if item.SessionBackend != workspace.SessionBackendSharedSQL || target == "" {
		return strictErr
	}
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		return strictErr
	}
	defer store.Close()
	migration, err := store.ServiceMigration(ctx, item.ID)
	if err != nil {
		return strictErr
	}
	if (migration.State == t3.ServiceMigrationFailed || migration.State == t3.ServiceMigrationUnlock || migration.State == t3.ServiceMigrationUnlocking || migration.State == t3.ServiceMigrationUnlockFailed) &&
		migration.TargetPlacement == store.ExecutionPlacement() && migration.TargetSafetyCheckpoint != "" && target == migration.TargetSafetyCheckpoint {
		return nil
	}
	return strictErr
}

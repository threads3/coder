package t3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestServiceArtifactStoreRoundTripAndTombstones(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	patch := bytes.Repeat([]byte("x"), serviceArtifactChunkBytes+173)
	evidence := []byte(`{"version":1,"commands":["go test ./..."]}`)
	if err := store.ReplaceServiceArtifacts(ctx, "task-artifacts", []ServiceArtifactSnapshot{
		{Name: "patch.diff", Data: patch, Present: true},
		{Name: "evidence.json", Data: evidence, Present: true},
		{Name: "artifact-errors.jsonl", Present: false},
	}); err != nil {
		t.Fatal(err)
	}
	read, err := store.ReadServiceArtifact(ctx, "task-artifacts", "patch.diff")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read.Data, patch) || read.Meta.Bytes != int64(len(patch)) || read.Meta.Chunks != 2 {
		t.Fatalf("artifact round trip meta=%+v len=%d", read.Meta, len(read.Data))
	}
	digest := sha256.Sum256(patch)
	if read.Meta.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("artifact digest %q", read.Meta.SHA256)
	}
	if !strings.HasPrefix(read.Meta.Publisher, "coder-exec-") {
		t.Fatalf("artifact publisher provenance %q", read.Meta.Publisher)
	}
	meta, err := store.ServiceArtifactMetadata(ctx, "task-artifacts", "evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Bytes != int64(len(evidence)) || meta.Chunks != 1 {
		t.Fatalf("evidence metadata %+v", meta)
	}
	if _, err := store.ServiceArtifactMetadata(ctx, "task-artifacts", "artifact-errors.jsonl"); !errors.Is(err, ErrServiceArtifactNotFound) {
		t.Fatalf("tombstone metadata error %v", err)
	}

	// Replacing one generation must remove chunks from the prior larger one;
	// otherwise reassembly would mix stale trailing bytes into the new artifact.
	smaller := []byte("small patch")
	if err := store.ReplaceServiceArtifacts(ctx, "task-artifacts", []ServiceArtifactSnapshot{{Name: "patch.diff", Data: smaller, Present: true}}); err != nil {
		t.Fatal(err)
	}
	read, err = store.ReadServiceArtifact(ctx, "task-artifacts", "patch.diff")
	if err != nil || !bytes.Equal(read.Data, smaller) {
		t.Fatalf("smaller replacement read len=%d err=%v", len(read.Data), err)
	}
	if err := store.ReplaceServiceArtifacts(ctx, "task-artifacts", []ServiceArtifactSnapshot{{Name: "patch.diff", Present: false}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadServiceArtifact(ctx, "task-artifacts", "patch.diff"); !errors.Is(err, ErrServiceArtifactNotFound) {
		t.Fatalf("deleted artifact error %v", err)
	}

	// Empty patches are a valid review state (for example a no-op run). They
	// must not be confused with absence merely because they have zero chunks.
	if err := store.ReplaceServiceArtifacts(ctx, "task-artifacts", []ServiceArtifactSnapshot{{Name: "patch.diff", Present: true}}); err != nil {
		t.Fatal(err)
	}
	empty, err := store.ReadServiceArtifact(ctx, "task-artifacts", "patch.diff")
	if err != nil || len(empty.Data) != 0 || empty.Meta.Chunks != 0 {
		t.Fatalf("empty artifact read len=%d chunks=%d err=%v", len(empty.Data), empty.Meta.Chunks, err)
	}
}

func TestServiceArtifactStoreRejectsCorruptChunks(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	data := []byte("verified artifact bytes")
	if err := store.ReplaceServiceArtifacts(ctx, "task-corrupt-artifact", []ServiceArtifactSnapshot{{Name: "evidence.json", Data: data, Present: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.artifacts.store.db.ExecContext(ctx, "UPDATE coder_service_artifact_chunks SET data=? WHERE scope=? AND task_id=? AND name=? AND chunk_index=0", []byte("xerified artifact bytes"), serviceSQLScope, "task-corrupt-artifact", "evidence.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadServiceArtifact(ctx, "task-corrupt-artifact", "evidence.json"); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("corrupt artifact read error %v", err)
	}
}

func TestServiceArtifactStoreValidation(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.ReplaceServiceArtifacts(ctx, strings.Repeat("x", 192), []ServiceArtifactSnapshot{{Name: "patch.diff", Present: false}}); err == nil {
		t.Fatal("oversized task id was accepted")
	}
	if err := store.ReplaceServiceArtifacts(ctx, "task-validation", []ServiceArtifactSnapshot{{Name: "patch.diff", Data: []byte("x"), Present: true}, {Name: "patch.diff", Present: false}}); err == nil {
		t.Fatal("duplicate artifact names were accepted")
	}
	if err := store.ReplaceServiceArtifacts(ctx, "task-validation", []ServiceArtifactSnapshot{{Name: "patch.diff", Data: []byte("stale"), Present: false}}); err == nil {
		t.Fatal("tombstone carrying bytes was accepted")
	}
	oversized := make([]byte, ServiceArtifactTransportMaxBytes+1)
	if err := store.ReplaceServiceArtifacts(ctx, "task-validation", []ServiceArtifactSnapshot{{Name: "patch.diff", Data: oversized, Present: true}}); err == nil {
		t.Fatal("oversized artifact was accepted")
	}
}

func TestServiceArtifactReplicationAllowedUsesAssignmentPlacement(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "artifact-ownership-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := context.Background()
	const task = "task-artifact-ownership"
	allowed, err := service.ServiceArtifactReplicationAllowed(ctx, task)
	if err != nil || allowed {
		t.Fatalf("unassigned artifact ownership allowed=%v err=%v", allowed, err)
	}
	assignments, ok := store.Queue.(serviceWorkerAssignmentQueue)
	if !ok {
		t.Fatal("service store queue lacks assignment lifecycle")
	}
	if _, err := assignments.EnsureWorkerAssignment(ctx, task, "foreign-placement"); err != nil {
		t.Fatal(err)
	}
	allowed, err = service.ServiceArtifactReplicationAllowed(ctx, task)
	if err != nil || allowed {
		t.Fatalf("foreign artifact ownership allowed=%v err=%v", allowed, err)
	}
	if _, err := assignments.MigrateWorkerAssignment(ctx, task, "foreign-placement", store.placementKey); err != nil {
		t.Fatal(err)
	}
	allowed, err = service.ServiceArtifactReplicationAllowed(ctx, task)
	if err != nil || !allowed {
		t.Fatalf("assigned artifact ownership allowed=%v err=%v", allowed, err)
	}
	// Revocation closes future input but does not make artifacts produced by
	// already admitted drain foreign to their last authorized execution domain.
	if _, err := assignments.RevokeWorkerAssignment(ctx, task); err != nil {
		t.Fatal(err)
	}
	allowed, err = service.ServiceArtifactReplicationAllowed(ctx, task)
	if err != nil || !allowed {
		t.Fatalf("revoked same-placement artifact ownership allowed=%v err=%v", allowed, err)
	}

	const unassignedRetired = "task-artifact-retired-before-discovery"
	if _, err := assignments.RevokeWorkerAssignment(ctx, unassignedRetired); err != nil {
		t.Fatal(err)
	}
	allowed, err = service.ServiceArtifactReplicationAllowed(ctx, unassignedRetired)
	if err != nil || allowed {
		t.Fatalf("empty-placement tombstone artifact ownership allowed=%v err=%v", allowed, err)
	}
}

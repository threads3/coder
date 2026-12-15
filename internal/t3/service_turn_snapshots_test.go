package t3

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestServiceTurnSnapshotStoreRoundTripAndValidation(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	snapshots := store.turnSnapshots
	if snapshots == nil {
		t.Fatal("turn snapshot store was not initialized")
	}
	boundary := "0123456789abcdef01234567"
	first := ServiceTurnSnapshot{
		Task: "task-snapshots", Thread: ServiceThreadID("task-snapshots"), BoundaryEntry: boundary,
		Checkpoint: "0123456789abcdef01234567", CreatedAt: time.UnixMilli(1000).UTC(),
	}
	if err := snapshots.Record(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	got, err := snapshots.Lookup(t.Context(), first.Task, boundary)
	if err != nil {
		t.Fatal(err)
	}
	if got.Thread != first.Thread || got.Checkpoint != first.Checkpoint || got.Error != "" || got.CreatedAt.UnixMilli() != 1000 {
		t.Fatalf("snapshot round trip %+v", got)
	}
	// Exact UTF-8/case behavior matters because task IDs are execution-domain
	// keys rather than display labels. SQL collation must not fold case.
	other := first
	other.Task = "TASK-snapshots"
	if err := snapshots.Record(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshots.Lookup(t.Context(), "task-SNAPSHOTS", boundary); !errors.Is(err, ErrServiceTurnSnapshotNotFound) {
		t.Fatalf("case-folded lookup err=%v", err)
	}
	listed, err := snapshots.List(t.Context(), first.Task, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("task-scoped list %+v", listed)
	}
	replacement := first
	replacement.Error = "capture failed"
	replacement.Checkpoint = ""
	if err := snapshots.Record(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	got, err = snapshots.Lookup(t.Context(), first.Task, boundary)
	if err != nil {
		t.Fatal(err)
	}
	if got.Error != "capture failed" || got.Checkpoint != "" {
		t.Fatalf("replacement %+v", got)
	}
	if err := snapshots.Delete(t.Context(), first.Task, boundary); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshots.Lookup(t.Context(), first.Task, boundary); !errors.Is(err, ErrServiceTurnSnapshotNotFound) {
		t.Fatalf("deleted lookup err=%v", err)
	}
	if err := snapshots.Record(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	invalid := first
	invalid.Checkpoint = "not-hex"
	invalid.Error = ""
	if err := snapshots.Record(t.Context(), invalid); err == nil {
		t.Fatal("invalid checkpoint accepted")
	}
	both := first
	both.Error = "conflicting state"
	if err := snapshots.Record(t.Context(), both); err == nil {
		t.Fatal("checkpoint plus error accepted")
	}
}

func TestTruncateServiceTurnSnapshotErrorPreservesUTF8(t *testing.T) {
	value := strings.Repeat("界", serviceTurnSnapshotMaxErrorBytes)
	truncated := truncateServiceTurnSnapshotError(value)
	if len(truncated) > serviceTurnSnapshotMaxErrorBytes {
		t.Fatalf("truncated length %d", len(truncated))
	}
	if !utf8.ValidString(truncated) {
		t.Fatal("truncated error is invalid UTF-8")
	}
}

func TestServiceTurnSnapshotCheckpointIDs(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	snapshots := store.turnSnapshots
	task := "task-snapshot-ids"
	thread := ServiceThreadID(task)
	rows := []ServiceTurnSnapshot{
		{Task: task, Thread: thread, BoundaryEntry: "boundary-z", Checkpoint: "ffffffffffffffffffffffff"},
		{Task: task, Thread: thread, BoundaryEntry: "boundary-a", Checkpoint: "0123456789abcdef01234567"},
		{Task: task, Thread: thread, BoundaryEntry: "boundary-copy", Checkpoint: "0123456789abcdef01234567"},
		{Task: task, Thread: thread, BoundaryEntry: "boundary-error", Error: "capture failed"},
		{Task: "task-other-snapshot-ids", Thread: thread, BoundaryEntry: "boundary-other", Checkpoint: "aaaaaaaaaaaaaaaaaaaaaaaa"},
	}
	for _, row := range rows {
		if err := snapshots.Record(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := snapshots.CheckpointIDs(t.Context(), task, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "0123456789abcdef01234567" || ids[1] != "ffffffffffffffffffffffff" {
		t.Fatalf("checkpoint ids %+v", ids)
	}
	limited, err := snapshots.CheckpointIDs(t.Context(), task, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 || limited[0] != "0123456789abcdef01234567" {
		t.Fatalf("limited checkpoint ids %+v", limited)
	}
}

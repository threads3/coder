package t3

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestServiceOperatorMessageStoreOrderingAndClaims(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages := store.messages
	if messages == nil {
		t.Fatal("service store has no operator message store")
	}

	first, err := messages.CreateOperatorMessage(ctx, "task-a", "local/operator/task-a", "wrapped first", "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := messages.CreateOperatorMessage(ctx, "task-a", "local/operator/task-a", "wrapped second", "second")
	if err != nil {
		t.Fatal(err)
	}
	other, err := messages.CreateOperatorMessage(ctx, "task-b", "local/operator/task-b", "wrapped other", "other")
	if err != nil {
		t.Fatal(err)
	}
	if first.Sequence == 0 || second.Sequence <= first.Sequence || other.Sequence <= second.Sequence {
		t.Fatalf("message sequences are not monotonic: first=%d second=%d other=%d", first.Sequence, second.Sequence, other.Sequence)
	}
	listed, err := messages.OperatorMessagesForTask(ctx, "task-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].ID != first.ID || listed[1].ID != second.ID || listed[0].OperatorPrompt != "first" {
		t.Fatalf("task messages out of order: %+v", listed)
	}
	openings, err := messages.OpeningOperatorPrompts(ctx, []string{"task-b", "task-a", "task-a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(openings) != 2 || openings[0].Task != "task-a" || openings[0].OperatorPrompt != "first" || openings[1].Task != "task-b" || openings[1].OperatorPrompt != "other" {
		t.Fatalf("opening prompts %+v", openings)
	}

	earlier, err := messages.HasEarlierPendingOperatorMessage(ctx, second)
	if err != nil || !earlier {
		t.Fatalf("second message missing first predecessor: %v %v", earlier, err)
	}
	earlier, err = messages.HasEarlierPendingOperatorMessage(ctx, first)
	if err != nil || earlier {
		t.Fatalf("first message reported a predecessor: %v %v", earlier, err)
	}

	if err := messages.ClaimOperatorMessage(ctx, first, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := messages.ClaimOperatorMessage(ctx, first, "worker-b", time.Second); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("conflicting claim err=%v", err)
	}
	if err := messages.MarkOperatorMessageAdmitted(ctx, first.ID, "worker-a", "run-a"); err != nil {
		t.Fatal(err)
	}
	earlier, err = messages.HasEarlierPendingOperatorMessage(ctx, second)
	if err != nil || earlier {
		t.Fatalf("admitted first message still blocks second: %v %v", earlier, err)
	}

	if err := messages.ClaimOperatorMessage(ctx, second, "worker-a", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	if err := messages.ClaimOperatorMessage(ctx, second, "worker-b", time.Second); err != nil {
		t.Fatalf("expired claim was not recoverable: %v", err)
	}
	if err := messages.FailOperatorMessageClaim(ctx, second.ID, "worker-b", "denied"); err != nil {
		t.Fatal(err)
	}
	failed, err := messages.OperatorMessage(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != ServiceOperatorMessageFailed || failed.Error != "denied" {
		t.Fatalf("failed message projection %+v", failed)
	}
}

func TestServiceAdmittableOperatorMessagesIncludeOldestPerTask(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages := store.messages

	// A task can accumulate many queued follow-ups while it is paused. The scan
	// window is task-fair so those rows cannot crowd out the first waiting row
	// for every unrelated task.
	for i := 0; i < 101; i++ {
		if _, err := messages.CreateOperatorMessage(ctx, "task-blocked", "local/operator/task-blocked", "wrapped", "blocked"); err != nil {
			t.Fatal(err)
		}
	}
	ready, err := messages.CreateOperatorMessage(ctx, "task-ready", "local/operator/task-ready", "wrapped", "ready")
	if err != nil {
		t.Fatal(err)
	}
	admittable, err := messages.AdmittableOperatorMessages(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	foundReady := false
	for _, message := range admittable {
		if message.ID == ready.ID {
			foundReady = true
		}
	}
	if len(admittable) != 2 || !foundReady {
		t.Fatalf("task-fair admittable scan len=%d ready=%v rows=%+v", len(admittable), foundReady, admittable)
	}
}

func TestServiceOperatorMessagesForTaskReturnsLatestWindow(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages := store.messages

	// The console window must behave like a chat client: once history exceeds
	// the fetch budget, keep the newest rows because those are the queued or
	// failed lifecycle rows the operator still needs to see.
	for i := 0; i < 201; i++ {
		if _, err := messages.CreateOperatorMessage(ctx, "task-many", "local/operator/task-many", "wrapped", "chat"); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := messages.OperatorMessagesForTask(ctx, "task-many", 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 200 || listed[0].Sequence != 2 || listed[199].Sequence != 201 {
		t.Fatalf("latest task window first/last/len=%d/%d/%d", listed[0].Sequence, listed[len(listed)-1].Sequence, len(listed))
	}
	for i, message := range listed {
		if message.Sequence != int64(i+2) {
			t.Fatalf("latest window out of order at %d: %+v", i, message)
		}
	}
}

func TestServiceOperatorMessageCancelOrderingAndClaimRace(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages := store.messages

	first, err := messages.CreateOperatorMessage(ctx, "task-cancel", "local/operator/task-cancel", "wrapped first", "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := messages.CreateOperatorMessage(ctx, "task-cancel", "local/operator/task-cancel", "wrapped second", "second")
	if err != nil {
		t.Fatal(err)
	}
	if err := messages.CancelQueuedOperatorMessage(ctx, "task-cancel", first.ID); err != nil {
		t.Fatal(err)
	}
	cancelled, err := messages.OperatorMessage(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != ServiceOperatorMessageCancelled {
		t.Fatalf("cancelled message projection %+v", cancelled)
	}
	earlier, err := messages.HasEarlierPendingOperatorMessage(ctx, second)
	if err != nil || earlier {
		t.Fatalf("cancelled predecessor still blocks successor: %v %v", earlier, err)
	}

	// Once an admission claim wins, cancellation must lose atomically. The
	// input may already be inside queue publication, so pretending it was
	// recalled would be a correctness bug rather than a UX improvement.
	if err := messages.ClaimOperatorMessage(ctx, second, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := messages.CancelQueuedOperatorMessage(ctx, "task-cancel", second.ID); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("claimed message cancellation err=%v", err)
	}

	// A retryable queue-publication error is outcome-unknown: the enqueue
	// transaction may have committed even though the controller observed an
	// error. Returning that row to queued must not make it recallable as if it
	// had never reached the publication boundary.
	if err := messages.ReleaseOperatorMessageClaim(ctx, second.ID, "worker-a", "publication outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	if err := messages.CancelQueuedOperatorMessage(ctx, "task-cancel", second.ID); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("requeued after publication attempt cancellation err=%v", err)
	}
}

func TestServiceOperatorMessageEditOrderingAndClaimRace(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages := store.messages

	message, err := messages.CreateOperatorMessage(ctx, "task-edit", "local/operator/task-edit", "wrapped before", "before")
	if err != nil {
		t.Fatal(err)
	}
	if err := messages.UpdateQueuedOperatorMessage(ctx, "task-edit", message.ID, "wrapped before", "before", "wrapped after", "after"); err != nil {
		t.Fatal(err)
	}
	edited, err := messages.OperatorMessage(ctx, message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if edited.Sequence != message.Sequence || edited.Prompt != "wrapped after" || edited.OperatorPrompt != "after" || edited.State != ServiceOperatorMessageQueued {
		t.Fatalf("edited queued message projection %+v", edited)
	}
	if err := messages.UpdateQueuedOperatorMessage(ctx, "task-edit", message.ID, "wrapped before", "before", "wrapped stale overwrite", "stale overwrite"); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("stale edit err=%v", err)
	}
	unchanged, err := messages.OperatorMessage(ctx, message.ID)
	if err != nil || unchanged.Prompt != "wrapped after" || unchanged.OperatorPrompt != "after" {
		t.Fatalf("stale edit changed durable row %+v err=%v", unchanged, err)
	}

	// The scan/claim race must be ordered in the opposite direction as well: if
	// the edit commits after a controller scanned the row, the scanned copy must
	// not be allowed to publish stale bytes under this row's stable input key.
	// The claim therefore carries exact content compare-and-swap semantics.
	if err := messages.ClaimOperatorMessage(ctx, message, "worker-a", time.Second); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("stale scanned message claim err=%v", err)
	}
	if err := messages.ClaimOperatorMessage(ctx, edited, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	// Once the exact-content admission claim wins, editing must lose atomically
	// for the same reason cancellation does: queue publication may already
	// contain these bytes under the row's stable input key.
	if err := messages.UpdateQueuedOperatorMessage(ctx, "task-edit", message.ID, "wrapped after", "after", "wrapped too late", "too late"); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("claimed message edit err=%v", err)
	}
	if err := messages.ReleaseOperatorMessageClaim(ctx, message.ID, "worker-a", "publication outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	if err := messages.UpdateQueuedOperatorMessage(ctx, "task-edit", message.ID, "wrapped after", "after", "wrapped too late", "too late"); !errors.Is(err, ErrServiceOperatorMessageConflict) {
		t.Fatalf("requeued after publication attempt edit err=%v", err)
	}
}

func TestServiceCancelOperatorMessageIdempotentAndStateAware(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	message, err := store.messages.CreateOperatorMessage(ctx, "task-cancel-service", "local/operator/task-cancel-service", "wrapped", "cancel me")
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := service.CancelOperatorMessage(ctx, "task-cancel-service", message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != ServiceOperatorMessageCancelled {
		t.Fatalf("service cancellation projection %+v", cancelled)
	}
	again, err := service.CancelOperatorMessage(ctx, "task-cancel-service", message.ID)
	if err != nil || again.State != ServiceOperatorMessageCancelled {
		t.Fatalf("idempotent cancellation %+v err=%v", again, err)
	}
	if _, err := service.CancelOperatorMessage(ctx, "other-task", message.ID); !errors.Is(err, ErrServiceOperatorMessageNotFound) {
		t.Fatalf("cross-task cancellation err=%v", err)
	}

	claimed, err := store.messages.CreateOperatorMessage(ctx, "task-cancel-service", "local/operator/task-cancel-service", "wrapped", "claimed")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.messages.ClaimOperatorMessage(ctx, claimed, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelOperatorMessage(ctx, "task-cancel-service", claimed.ID); !errors.Is(err, ErrServiceOperatorMessageNotCancelable) {
		t.Fatalf("claiming cancellation err=%v", err)
	}

	retried, err := store.messages.CreateOperatorMessage(ctx, "task-cancel-service", "local/operator/task-cancel-service", "wrapped", "retried")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.messages.ClaimOperatorMessage(ctx, retried, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.messages.ReleaseOperatorMessageClaim(ctx, retried.ID, "worker-a", "publication outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelOperatorMessage(ctx, "task-cancel-service", retried.ID); !errors.Is(err, ErrServiceOperatorMessageNotCancelable) {
		t.Fatalf("requeued cancellation err=%v", err)
	}
}

func TestServiceEditOperatorMessageStateAware(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	message, err := store.messages.CreateOperatorMessage(ctx, "task-edit-service", "local/operator/task-edit-service", "wrapped before", "before")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := service.EditOperatorMessage(ctx, "task-edit-service", message.ID, "before", "after")
	if err != nil {
		t.Fatal(err)
	}
	if edited.Prompt != "wrapped after" || edited.OperatorPrompt != "after" || edited.Sequence != message.Sequence {
		t.Fatalf("service edit projection %+v", edited)
	}
	again, err := service.EditOperatorMessage(ctx, "task-edit-service", message.ID, "before", "after")
	if err != nil || again.ID != message.ID {
		t.Fatalf("same-byte edit is not idempotently safe %+v err=%v", again, err)
	}
	if _, err := service.EditOperatorMessage(ctx, "task-edit-service", message.ID, "before", "stale overwrite"); !errors.Is(err, ErrServiceOperatorMessageNotEditable) {
		t.Fatalf("stale sequential edit err=%v", err)
	}
	unchanged, err := store.messages.OperatorMessage(ctx, message.ID)
	if err != nil || unchanged.Prompt != "wrapped after" || unchanged.OperatorPrompt != "after" {
		t.Fatalf("stale sequential edit changed row %+v err=%v", unchanged, err)
	}

	// Opening input is stored without the revision safety envelope. Editing it
	// must preserve that form exactly rather than silently turning the first
	// task instruction into a revision prompt.
	opening, err := store.messages.CreateOperatorMessage(ctx, "task-edit-service", "local/operator/task-edit-service", "opening before", "opening before")
	if err != nil {
		t.Fatal(err)
	}
	editedOpening, err := service.EditOperatorMessage(ctx, "task-edit-service", opening.ID, "opening before", "opening after")
	if err != nil {
		t.Fatal(err)
	}
	if editedOpening.Prompt != "opening after" || editedOpening.OperatorPrompt != "opening after" {
		t.Fatalf("opening edit changed the prompt envelope %+v", editedOpening)
	}

	ambiguous, err := store.messages.CreateOperatorMessage(ctx, "task-edit-service", "local/operator/task-edit-service", "wrapped without the operator suffix", "different operator text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EditOperatorMessage(ctx, "task-edit-service", ambiguous.ID, "different operator text", "replacement"); !errors.Is(err, ErrServiceOperatorMessageNotEditable) {
		t.Fatalf("ambiguous prompt envelope edit err=%v", err)
	}
	if _, err := service.EditOperatorMessage(ctx, "other-task", message.ID, "before", "after"); !errors.Is(err, ErrServiceOperatorMessageNotFound) {
		t.Fatalf("cross-task edit err=%v", err)
	}

	claimed, err := store.messages.CreateOperatorMessage(ctx, "task-edit-service", "local/operator/task-edit-service", "wrapped", "claimed")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.messages.ClaimOperatorMessage(ctx, claimed, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EditOperatorMessage(ctx, "task-edit-service", claimed.ID, "claimed", "changed"); !errors.Is(err, ErrServiceOperatorMessageNotEditable) {
		t.Fatalf("claiming edit err=%v", err)
	}

	retried, err := store.messages.CreateOperatorMessage(ctx, "task-edit-service", "local/operator/task-edit-service", "wrapped", "retried")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.messages.ClaimOperatorMessage(ctx, retried, "worker-a", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.messages.ReleaseOperatorMessageClaim(ctx, retried.ID, "worker-a", "publication outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EditOperatorMessage(ctx, "task-edit-service", retried.ID, "retried", "changed"); !errors.Is(err, ErrServiceOperatorMessageNotEditable) {
		t.Fatalf("requeued edit err=%v", err)
	}
}

func TestServiceOpeningOperatorPromptsAreBounded(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	longPrompt := strings.Repeat("界面", 300)
	if _, err := store.messages.CreateOperatorMessage(ctx, "task-long", "local/operator/task-long", "wrapped", longPrompt); err != nil {
		t.Fatal(err)
	}
	openings, err := store.messages.OpeningOperatorPrompts(ctx, []string{"task-long"})
	if err != nil {
		t.Fatal(err)
	}
	if len(openings) != 1 {
		t.Fatalf("opening prompts %+v", openings)
	}
	if got := len([]rune(openings[0].OperatorPrompt)); got != 512 {
		t.Fatalf("opening prompt runes=%d want 512", got)
	}
}

func TestServiceOpeningOperatorPromptsChunkLargeInventories(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tasks := make([]string, 0, 201)
	for i := 0; i < 201; i++ {
		task := fmt.Sprintf("task-chunk-%03d", i)
		tasks = append(tasks, task)
		if _, err := store.messages.CreateOperatorMessage(ctx, task, "local/operator/"+task, "wrapped", "opening "+task); err != nil {
			t.Fatal(err)
		}
	}
	openings, err := store.messages.OpeningOperatorPrompts(ctx, tasks)
	if err != nil {
		t.Fatal(err)
	}
	if len(openings) != len(tasks) || openings[0].Task != tasks[0] || openings[len(openings)-1].Task != tasks[len(tasks)-1] {
		t.Fatalf("chunked opening prompts len=%d first=%+v last=%+v", len(openings), openings[0], openings[len(openings)-1])
	}
	for i, opening := range openings {
		if opening.OperatorPrompt != "opening "+tasks[i] {
			t.Fatalf("chunked opening prompt %d %+v", i, opening)
		}
	}
}

// TestServiceOperatorMessageSteeringLaneOrdering pins the lane semantics:
// steering bypasses queued next-turn input because its purpose is to affect
// work already in progress, but steering rows preserve order among themselves,
// and later input still waits behind an older unconsumed steering row because
// a steering row that misses its turn becomes the next user input.
func TestServiceOperatorMessageSteeringLaneOrdering(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages := store.messages

	input1, err := messages.CreateOperatorMessage(ctx, "task-lanes", "local/operator/task-lanes", "wrapped", "input one")
	if err != nil {
		t.Fatal(err)
	}
	steer1, err := messages.CreateOperatorMessageKind(ctx, "task-lanes", "local/operator/task-lanes", "wrapped", "steer one", ServiceOperatorMessageKindSteer)
	if err != nil {
		t.Fatal(err)
	}
	steer2, err := messages.CreateOperatorMessageKind(ctx, "task-lanes", "local/operator/task-lanes", "wrapped", "steer two", ServiceOperatorMessageKindSteer)
	if err != nil {
		t.Fatal(err)
	}
	input2, err := messages.CreateOperatorMessage(ctx, "task-lanes", "local/operator/task-lanes", "wrapped", "input two")
	if err != nil {
		t.Fatal(err)
	}
	if input1.Kind != ServiceOperatorMessageKindInput || steer1.Kind != ServiceOperatorMessageKindSteer {
		t.Fatalf("kinds input1=%q steer1=%q", input1.Kind, steer1.Kind)
	}
	earlier := func(m ServiceOperatorMessage) bool {
		t.Helper()
		has, err := messages.HasEarlierPendingOperatorMessage(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return has
	}
	if earlier(input1) {
		t.Fatal("first input has no earlier pending message")
	}
	if earlier(steer1) {
		t.Fatal("steering must bypass queued next-turn input")
	}
	if !earlier(steer2) {
		t.Fatal("steering rows must preserve order among themselves")
	}
	if !earlier(input2) {
		t.Fatal("later input must wait behind an older unconsumed steering row")
	}

	admittable, err := messages.AdmittableOperatorMessages(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, row := range admittable {
		if row.Task == "task-lanes" {
			kinds = append(kinds, row.Kind)
		}
	}
	if len(kinds) != 2 {
		t.Fatalf("one row per lane must be admittable in the same scan, got %v", kinds)
	}
}

// TestServiceOperatorMessageKindMigration reproduces an installation created
// before the steering lane existed: the additive migration must backfill the
// legacy input semantics without rewriting any other row content.
func TestServiceOperatorMessageKindMigration(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.messages.store.db.ExecContext(ctx, `ALTER TABLE coder_service_operator_messages DROP COLUMN message_kind`); err != nil {
		t.Fatalf("simulate legacy schema: %v", err)
	}
	now := 1000
	if _, err := store.messages.store.db.ExecContext(ctx, `INSERT INTO coder_service_operator_messages
		(scope,message_id,message_seq,task_id,thread_id,prompt,operator_prompt,message_state,run_id,message_error,attempt_count,claim_owner,claim_until_ms,next_attempt_ms,created_ms,updated_ms,admitted_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		store.messages.store.scope, "legacy-1", 1, "task-legacy", "thread-legacy", "wrapped", "legacy text", ServiceOperatorMessageQueued, "", "", 0, "", 0, 0, now, now, 0); err != nil {
		t.Fatal(err)
	}
	if err := ensureServiceOperatorMessageKindColumn(ctx, store.messages.store.db, store.messages.store.d); err != nil {
		t.Fatal(err)
	}
	row, err := store.messages.OperatorMessage(ctx, "legacy-1")
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != ServiceOperatorMessageKindInput || row.OperatorPrompt != "legacy text" {
		t.Fatalf("migrated row %+v", row)
	}
	// Re-running migration on the current schema is a no-op, which is what two
	// racing service processes rely on during a rolling upgrade.
	if err := ensureServiceOperatorMessageKindColumn(ctx, store.messages.store.db, store.messages.store.d); err != nil {
		t.Fatal(err)
	}
}

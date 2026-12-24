package t3

import (
	"errors"
	"testing"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/integrations/model/fake"
	"github.com/threads3/threads3/schema"
)

func TestServiceActiveSteeringRetryAndReceipt(t *testing.T) {
	ctx := t.Context()
	const task = "task-live-steering"
	thread := ServiceThreadID(task)
	s, store := steeringTestService(t, task)
	if _, err := EnsureStoreWorkerAssignment(ctx, store, task, store.placementKey); err != nil {
		t.Fatal(err)
	}
	queue := store.messages
	input, err := queue.CreateOperatorMessage(ctx, task, thread, "later", "later")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, text := range []string{"use 130", "keep Wednesday"} {
		row, err := queue.CreateOperatorMessageKind(ctx, task, thread, "wrapped "+text, text, ServiceOperatorMessageKindSteer)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.ID)
	}
	build := func(fm *fake.Model) *agent.Agent {
		a, err := agent.New(agent.Config{
			Model: fm, Store: store.Threads,
			Middleware: []agent.Middleware{s.workspaceFactoryFor(task).steering},
		})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	broken := fake.New(fake.Config{Steps: []fake.Step{{Err: schema.Errorf(schema.CodeRateLimited, "retry")}}})
	if _, err := build(broken).Invoke(ctx, thread, agent.Prompt("start")); err == nil {
		t.Fatal("expected provider failure")
	}
	for _, id := range ids {
		row, err := queue.OperatorMessage(ctx, id)
		if err != nil || row.State != ServiceOperatorMessageAdmitting || row.AttemptCount != 1 {
			t.Fatalf("uncommitted message=%+v err=%v", row, err)
		}
		if count := countInboxEntries(scanThreadEntries(t, store, thread), "operator-message/"+id); count != 0 {
			t.Fatalf("failure created %d receipts", count)
		}
		if err := queue.CancelQueuedOperatorMessage(ctx, task, id); !errors.Is(err, ErrServiceOperatorMessageConflict) {
			t.Fatalf("recalled after publication started: %v", err)
		}
		if err := queue.UpdateQueuedOperatorMessage(ctx, task, id, row.Prompt, row.OperatorPrompt, "new", "new"); !errors.Is(err, ErrServiceOperatorMessageConflict) {
			t.Fatalf("edited after publication started: %v", err)
		}
	}
	fm := fake.New(fake.Config{Steps: []fake.Step{steeringTextStep("updated")}})
	res, err := build(fm).Continue(ctx, thread)
	if err != nil || res.Status != agent.StatusReady {
		t.Fatalf("retry=%+v err=%v", res, err)
	}
	for _, provider := range []*fake.Model{broken, fm} {
		requests := provider.Requests()
		if len(requests) != 1 {
			t.Fatalf("requests=%d", len(requests))
		}
		msgs := requests[0].Messages
		if len(msgs) != 3 || schema.Text(msgs[1].Content) != "wrapped use 130" || schema.Text(msgs[2].Content) != "wrapped keep Wednesday" {
			t.Fatalf("prompt order or authority changed: %+v", msgs)
		}
	}
	// Admission now sees an input wait. It must acknowledge inbox evidence
	// instead of publishing another queued run for either row.
	for _, id := range ids {
		pending, err := queue.OperatorMessage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.admitOperatorMessage(ctx, pending); err != nil {
			t.Fatal(err)
		}
		row, err := queue.OperatorMessage(ctx, id)
		if err != nil || row.State != ServiceOperatorMessageAdmitted || row.RunID != "" {
			t.Fatalf("expected a guidance receipt, got %+v err=%v", row, err)
		}
		if count := countInboxEntries(scanThreadEntries(t, store, thread), "operator-message/"+id); count != 1 {
			t.Fatalf("wrong receipt count: %d", count)
		}
	}
	if row, err := queue.OperatorMessage(ctx, input.ID); err != nil || row.State != ServiceOperatorMessageQueued {
		t.Fatalf("earlier next-turn input was consumed: %+v %v", row, err)
	}
}

func TestServiceActiveSteeringBoundaries(t *testing.T) {
	ctx := t.Context()
	const task = "task-steering-boundary"
	thread := ServiceThreadID(task)
	s, store := steeringTestService(t, task)
	queue := store.messages
	row, err := queue.CreateOperatorMessageKind(ctx, task, thread, "wrapped", "text", ServiceOperatorMessageKindSteer)
	if err != nil {
		t.Fatal(err)
	}
	poll := s.activeSteering(task).(agent.SteeringSource).PendingSteering
	checkEmpty := func(thread string) {
		t.Helper()
		if m, err := poll(ctx, thread); err != nil || len(m) != 0 {
			t.Fatalf("unexpected guidance=%+v err=%v", m, err)
		}
	}
	checkEmpty(thread) // No placement authority yet.
	if _, err := EnsureStoreWorkerAssignment(ctx, store, task, store.placementKey); err != nil {
		t.Fatal(err)
	}
	checkEmpty(thread + "/child")
	if err := queue.UpdateQueuedOperatorMessage(ctx, task, row.ID, row.Prompt, row.OperatorPrompt, "edited", "new"); err != nil {
		t.Fatal(err)
	}
	if ok, err := queue.freezeSteering(ctx, row); err != nil || ok {
		t.Fatalf("stale text reached the model: %v, %v", ok, err)
	}
	current, err := queue.OperatorMessage(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.ClaimOperatorMessage(ctx, current, "other", time.Minute); err != nil {
		t.Fatal(err)
	}
	checkEmpty(thread)
	if err := queue.ReleaseOperatorMessageClaim(ctx, current.ID, "other", "uncertain write", 0); err != nil {
		t.Fatal(err)
	}
	checkEmpty(thread)
}

func TestServiceActiveSteeringRecallRace(t *testing.T) {
	ctx := t.Context()
	path := ServiceStorePath(serviceTestRoot(t))
	a, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const task = "task-steering-race"
	for i := 0; i < 8; i++ {
		row, err := a.messages.CreateOperatorMessageKind(ctx, task, ServiceThreadID(task), "wrapped", "text", ServiceOperatorMessageKindSteer)
		if err != nil {
			t.Fatal(err)
		}
		recall := make(chan error, 1)
		go func() { recall <- b.messages.CancelQueuedOperatorMessage(ctx, task, row.ID) }()
		frozen, err := a.messages.freezeSteering(ctx, row)
		cancelErr := <-recall
		if err != nil || (frozen && !errors.Is(cancelErr, ErrServiceOperatorMessageConflict)) || (!frozen && cancelErr != nil) {
			t.Fatalf("freeze=%v err=%v recall=%v", frozen, err, cancelErr)
		}
		current, err := a.messages.OperatorMessage(ctx, row.ID)
		if err != nil || (frozen && current.State != ServiceOperatorMessageAdmitting) || (!frozen && current.State != ServiceOperatorMessageCancelled) {
			t.Fatalf("inconsistent lifecycle: %+v err=%v", current, err)
		}
	}
}

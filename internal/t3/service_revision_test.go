package t3

import (
	"errors"
	"strings"
	"testing"
)

func TestKeyedRevisionSerializesAcrossControlPlanes(t *testing.T) {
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
	const task = "task-revision"
	thread := ServiceThreadID(task)
	key := strings.Repeat("b", 32)
	input := ServiceOperatorMessageKindInput
	steer := ServiceOperatorMessageKindSteer
	type result struct {
		row     ServiceOperatorMessage
		created bool
		err     error
	}
	start := make(chan struct{})
	done := make(chan result, 2)
	for _, store := range []*ServiceStore{a, b} {
		go func() {
			<-start
			row, created, err := store.messages.createMessage(ctx, task, thread, "wrapped", "change", input, key)
			done <- result{row, created, err}
		}()
	}
	close(start)
	first, second := <-done, <-done
	if first.err != nil || second.err != nil || first.created == second.created ||
		first.row.ID == "" || first.row.ID != second.row.ID || first.row.Sequence != second.row.Sequence {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	for _, test := range []struct{ thread, text, kind string }{
		{thread, "change", steer}, {thread, "different", input}, {thread + "/fork", "change", input},
	} {
		if _, _, err := b.messages.createMessage(ctx, task, test.thread, "wrapped", test.text, test.kind, key); !errors.Is(err, ErrRevisionKeyConflict) {
			t.Fatalf("collision accepted for %+v: %v", test, err)
		}
	}

	// A lost response followed by a recall must not resubmit the cancelled
	// row, even from another process. A distinct key may repeat the same text.
	if err := a.messages.CancelQueuedOperatorMessage(ctx, task, first.row.ID); err != nil {
		t.Fatal(err)
	}
	retry, created, err := b.messages.createMessage(ctx, task, thread, "wrapped", "change", input, key)
	if err != nil || created || retry.ID != first.row.ID || retry.State != ServiceOperatorMessageCancelled {
		t.Fatalf("cancelled retry: %+v created=%v err=%v", retry, created, err)
	}
	next, created, err := a.messages.createMessage(ctx, task, thread, "wrapped", "change", steer, strings.Repeat("a", 32))
	if err != nil || !created || next.ID == retry.ID || next.Sequence != retry.Sequence+1 {
		t.Fatalf("new request: %+v created=%v err=%v", next, created, err)
	}
	if err := a.messages.UpdateQueuedOperatorMessage(ctx, task, next.ID, "wrapped", "change", "wrapped edit", "edit"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.messages.createMessage(ctx, task, thread, "wrapped", "change", steer, strings.Repeat("a", 32)); !errors.Is(err, ErrRevisionKeyConflict) {
		t.Fatalf("an edited message was submitted again: %v", err)
	}
	rows, err := b.messages.OperatorMessagesForTask(ctx, task, 200)
	if err != nil || len(rows) != 2 || rows[1].OperatorPrompt != "edit" {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
}

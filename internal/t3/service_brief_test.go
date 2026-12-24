package t3

import (
	"errors"
	"strings"
	"testing"
)

func TestTaskBriefCompetingEditorsAndMessageReceipts(t *testing.T) {
	ctx := t.Context()
	path := ServiceStorePath(serviceTestRoot(t))
	open := func() *Service {
		t.Helper()
		store, err := OpenServiceStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		return &Service{store: store}
	}
	a, b := open(), open()
	const task = "task-brief"
	thread := ServiceThreadID(task)
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, service := range []*Service{a, b} {
		go func() {
			<-start
			_, err := service.SaveTaskBrief(ctx, task, thread, []string{"week one", "week two"}[i], 0)
			results <- err
		}()
	}
	close(start)
	err1, err2 := <-results, <-results
	if (err1 == nil) == (err2 == nil) || !errors.Is(errors.Join(err1, err2), ErrBriefChanged) {
		t.Fatalf("expected a single winning edit: %v and %v", err1, err2)
	}
	saved, err := b.TaskBrief(ctx, task, thread)
	if err != nil || saved.Revision != 1 || saved.Text == "" {
		t.Fatalf("saved %+v, err %v", saved, err)
	}
	unchanged, err := b.SaveTaskBrief(ctx, task, thread, saved.Text, 1)
	if err != nil || unchanged != saved {
		t.Fatalf("unchanged %+v, err %v", unchanged, err)
	}
	for _, pair := range [][2]string{{task, thread + "-fork"}, {"other", thread}} {
		if brief, err := a.TaskBrief(ctx, pair[0], pair[1]); err != nil || brief != (TaskBrief{}) {
			t.Fatalf("cross-task or cross-thread read %+v err %v", brief, err)
		}
	}
	create := func(s *Service, key string) (ServiceOperatorMessage, bool, error) {
		return s.store.messages.createCheckedMessage(ctx, task, thread, "wrapped "+saved.Text, saved.Text,
			ServiceOperatorMessageKindSteer, strings.Repeat(key, 32), &saved.Revision)
	}
	first, created, err := create(a, "a")
	if err != nil || !created {
		t.Fatalf("first %+v err %v", first, err)
	}
	if clear, err := b.SaveTaskBrief(ctx, task, thread, "", 1); err != nil || clear != (TaskBrief{Revision: 2}) {
		t.Fatalf("clear %+v err %v", clear, err)
	}
	if _, _, err := create(b, "b"); !errors.Is(err, ErrBriefChanged) {
		t.Fatalf("accepted stale brief: %v", err)
	}
	reopened := open()
	if retry, created, err := create(reopened, "a"); err != nil || created || retry.ID != first.ID || retry.Prompt != first.Prompt {
		t.Fatalf("receipt after clear %+v created %t err %v", retry, created, err)
	}
	if rows, err := a.OperatorMessagesForTask(ctx, task); err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if _, err := b.SaveTaskBrief(ctx, task, thread, "new", 0); !errors.Is(err, ErrBriefChanged) {
		t.Fatalf("a stale editor restored a cleared brief: %v", err)
	}
}

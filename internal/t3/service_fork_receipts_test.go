package t3

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

func TestForkMessagesUseReceiptsThroughTheCopiedBoundary(t *testing.T) {
	ctx := t.Context()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	const first = "task-first"
	const second = "task-second"
	const third = "task-third"
	thread := ServiceThreadID
	user := func(task, text string) log.Entry {
		row, err := store.messages.CreateOperatorMessage(ctx, task, thread(task), "wrapped "+text, text)
		if err != nil {
			t.Fatal(err)
		}
		entry, err := log.Message.New(schema.Message{ID: "operator-message/" + row.ID, Role: schema.RoleUser,
			Content: []schema.Block{{Type: schema.BlockText, Text: row.Prompt}}})
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	fork := func(h log.Handle, from, to string, entries ...log.Entry) string {
		await, err := log.Await.New(log.AwaitData{Key: "agent/input/" + from, Prompt: json.RawMessage("null")})
		if err != nil {
			t.Fatal(err)
		}
		appended, err := h.Append(ctx, append(entries, await)...)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		at := appended[len(appended)-1].ID
		if err := service.ForkInputBoundary(ctx, thread(from), at, thread(to), to, "/"+to); err != nil {
			t.Fatal(err)
		}
		return at
	}

	h, err := store.Threads.Create(ctx, log.Header{ID: thread(first)})
	if err != nil {
		t.Fatal(err)
	}
	// An earlier submission with no matching durable user entry is not
	// inherited. Neither is a reference to a different task's message ID.
	_ = user(first, "not admitted")
	b1 := fork(h, first, second, user(first, "original"), user("task-other", "foreign"))
	h, err = store.Threads.Open(ctx, thread(second), log.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	b2 := fork(h, second, third, user(second, "alternative"))
	for i := 0; i < maxForkReceipts+1; i++ {
		_ = user(first, fmt.Sprintf("later %d", i))
	}
	for i := 0; i < 2; i++ {
		rows, err := service.ForkOperatorMessages(ctx, thread(second), first, b1)
		if err != nil || len(rows) != 1 || rows[0].OperatorPrompt != "original" {
			t.Fatalf("first fork rows=%+v err=%v", rows, err)
		}
		rows, err = service.ForkOperatorMessages(ctx, thread(third), second, b2)
		if err != nil || len(rows) != 2 || rows[0].OperatorPrompt != "original" || rows[1].OperatorPrompt != "alternative" {
			t.Fatalf("nested fork rows=%+v err=%v", rows, err)
		}
	}
	if rows, err := service.ForkOperatorMessages(ctx, thread(third), first, b2); err == nil || len(rows) != 0 {
		t.Fatalf("mismatched parent rows=%+v err=%v", rows, err)
	}
	if rows, err := service.ForkOperatorMessages(ctx, thread(second), first, b2); err == nil || len(rows) != 0 {
		t.Fatalf("mismatched boundary rows=%+v err=%v", rows, err)
	}
}

func TestForkReceiptAcceptsOnlyOperatorIdentities(t *testing.T) {
	for _, sample := range []struct{ kind, data, want string }{
		{"agent.inbox", `{"role":"user","id":"operator-message/steer"}`, "steer"},
		{"agent/input", `{"key":"operator-message/queued"}`, "queued"},
		{"message", `{"role":"user","id":"operator-message/reply"}`, "reply"},
		{"message", `{"role":"assistant","id":"operator-message/reply"}`, ""},
		{"message", `{"role":"user","id":"inbox-123"}`, ""},
		{"injected", `{"key":"operator-message/injected"}`, ""},
		{"agent/input", `{"key":null}`, ""},
	} {
		if got := forkReceipt(log.Entry{Type: sample.kind, Data: json.RawMessage(sample.data)}); got != sample.want {
			t.Errorf("%s: got %q, want %q", sample.data, got, sample.want)
		}
	}
}

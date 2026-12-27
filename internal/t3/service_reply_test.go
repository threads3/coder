package t3

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/model"
)

func TestLiveReplyCursorChecksSplitClaims(t *testing.T) {
	var cursor previewCursor
	var text string
	s := acceptanceState{rows: []checkRow{{Status: "passed"}}, proof: turnProof{observed: true}}
	for _, delta := range []string{"Verification passed.\n```text\n", "All tests passed.\n", "```\n", "本次测试"} {
		text += delta
		if !cursor.supported(s, text) {
			t.Fatalf("withheld supported or quoted evidence: %q", text)
		}
	}
	if cursor.supported(s, text+"均已通过。\nAlready done.") {
		t.Fatal("published a split unsupported claim")
	}
}

func TestLiveReplyAcrossWorkers(t *testing.T) {
	path := ServiceStorePath(serviceTestRoot(t))
	worker, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	console, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	service := &Service{store: console}
	observer := replyObserver{task: "example", store: worker}
	thread := ServiceThreadID("example") + "/fork"
	info := agent.RunInfo{Kind: agent.KindModel, Thread: thread, Path: []string{"example"}, StepKey: "model"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, skip := range []agent.RunInfo{
		{Kind: agent.KindTool, Thread: thread, StepKey: "model"},
		{Kind: agent.KindModel, Thread: thread, StepKey: "model", Replay: true},
		{Kind: agent.KindModel, Thread: thread, StepKey: "model", Path: []string{"example", "nested"}},
	} {
		if observer.OnStart(ctx, skip, nil) != ctx {
			t.Fatalf("unexpected preview for %+v", skip)
		}
	}
	active := observer.OnStart(ctx, info, nil)
	for _, kind := range []string{model.EventToolCallDelta, model.EventThinkingDelta, model.EventMessageDone} {
		observer.OnStream(active, info, model.StreamEvent{Type: kind, Delta: "hidden"})
	}
	await := func(want string) LiveReply {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got, err := service.CurrentReply(t.Context(), "example", thread)
			if err != nil {
				t.Fatal(err)
			}
			if got.Text == want {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("want %q, got %+v", want, got)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	text := func(s string) model.StreamEvent { return model.StreamEvent{Type: model.EventTextDelta, Delta: s} }
	observer.OnStream(active, info, text("first"))
	first := await("first")
	if first.ID == "" {
		t.Fatal("missing generation")
	}
	for _, pair := range [][2]string{{"wrong", thread}, {"example", ServiceThreadID("example")}} {
		got, err := service.CurrentReply(ctx, pair[0], pair[1])
		if err != nil || got.ID != "" {
			t.Fatalf("preview escaped task or thread: %+v %v", got, err)
		}
	}
	observer.OnStream(active, info, text(" 🌦️"))
	if got := await("first 🌦️"); got.ID != first.ID {
		t.Fatal("prefix changed generation")
	}
	observer.OnError(active, info, errors.New("interrupted"))
	await("")

	// Do not publish even a transient unsupported claim. Continue to
	// stream a supported reply normally, including after a split delta.
	for _, verified := range []bool{false, true} {
		stream := observer.OnStart(ctx, info, nil)
		guardReplyPreview(stream, acceptanceState{proof: turnProof{tested: verified, observed: verified}})
		observer.OnStream(stream, info, text("All tests "))
		await("All tests ")
		observer.OnStream(stream, info, text("passed."))
		if verified {
			await("All tests passed.")
		} else {
			await("")
		}
		observer.OnEnd(stream, info, nil)
		await("")
	}
	unresolved := observer.OnStart(ctx, info, nil)
	guardReplyPreview(unresolved, acceptanceState{handoff: &handoffChecks{}})
	observer.OnStream(unresolved, info, text("Draft"))
	if b := unresolved.Value(replyKey{}).(*replyBuffer); b.cancel != nil || b.text.Len() != 0 {
		t.Fatal("started a preview before rechecking the handoff")
	}
	observer.OnEnd(unresolved, info, nil)
	next := observer.OnStart(ctx, info, nil)
	observer.OnStream(next, info, text("retry"))
	if got := await("retry"); got.ID == first.ID {
		t.Fatal("retry reused generation")
	}
	observer.OnEnd(next, info, nil)
	await("")
	last := observer.OnStart(ctx, info, nil)
	observer.OnStream(last, info, text("cancel"))
	await("cancel")
	cancel()
	await("")
	// A crashed worker cannot leave a visible draft indefinitely.
	db := worker.messages.store
	_, err = db.db.ExecContext(t.Context(), `INSERT INTO coder_service_live_replies
        (scope,task_id,call_id,thread_id,from_seq,preview,expires_ms) VALUES(?,?,?,?,0,'expired',0)`, db.scope, "example", "stale", thread)
	if err != nil {
		t.Fatal(err)
	}
	await("")
	bounded := observer.OnStart(t.Context(), info, nil)
	observer.OnStream(bounded, info, text(strings.Repeat("x", 256<<10+1)))
	observer.OnStream(bounded, info, text("suffix"))
	if !bounded.Value(replyKey{}).(*replyBuffer).full {
		t.Fatal("unbounded preview")
	}
	observer.OnEnd(bounded, info, nil)
}

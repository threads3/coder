package t3

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/integrations/model/fake"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/tool"
	"github.com/threads3/threads3/x/serve"
)

func steeringTextStep(value string) fake.Step {
	return fake.Step{Message: &schema.Message{
		Role: schema.RoleAssistant, StopReason: schema.StopEndTurn,
		Content: []schema.Block{{Type: schema.BlockText, Text: value}},
	}}
}

func steeringToolStep(id, name, args string) fake.Step {
	return fake.Step{Message: &schema.Message{
		Role: schema.RoleAssistant, StopReason: schema.StopToolUse,
		Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: id, ToolName: name, Input: json.RawMessage(args)}},
	}}
}

func steeringTestService(t *testing.T, task string) (*Service, *ServiceStore) {
	t.Helper()
	// The workspace factory validates provider configuration at construction
	// even though these tests never invoke its model; the steering write path
	// itself is exercised through the shared thread store.
	t.Setenv("OPENAI_API_KEY", "fixture")
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, []ServiceWorkspace{{
		Name: task,
		Config: Config{
			Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: "auto",
		},
		Lock: func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}})
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	return service, store
}

func steeringFakeAgent(t *testing.T, store *ServiceStore, steps ...fake.Step) *agent.Agent {
	t.Helper()
	lookup := tool.Func(tool.Spec{Name: "lookup", Idempotent: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, tool.Call) (tool.Result, error) { return tool.TextResult("answer", false), nil })
	a, err := agent.New(agent.Config{
		Model:      fake.New(fake.Config{Steps: steps}),
		Tools:      []tool.Tool{lookup},
		Middleware: []agent.Middleware{agent.RequireApproval("lookup")},
		Store:      store.Threads,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func scanThreadEntries(t *testing.T, store *ServiceStore, thread string) []log.Entry {
	t.Helper()
	h, err := store.Threads.Open(context.Background(), thread, log.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	all, err := log.All(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func countInboxEntries(entries []log.Entry, key string) int {
	count := 0
	for _, e := range entries {
		if e.Type != "agent.inbox" {
			continue
		}
		var message schema.Message
		data, err := json.Marshal(e.Data)
		if err != nil {
			continue
		}
		if json.Unmarshal(data, &message) == nil && message.ID == key {
			count++
		}
	}
	return count
}

// TestServiceSteerPromptWritesInboxDuringApprovalPause reproduces the central
// mid-turn steering case: a turn paused for tool approval is still in
// progress, so operator guidance must land in the durable inbox rather than
// becoming a new turn. The stable message ID makes transport retries safe.
func TestServiceSteerPromptWritesInboxDuringApprovalPause(t *testing.T) {
	ctx := context.Background()
	const task = "task-steer-inbox"
	service, store := steeringTestService(t, task)
	thread := ServiceThreadID(task)
	if _, err := EnsureStoreWorkerAssignment(ctx, store, task, store.placementKey); err != nil {
		t.Fatal(err)
	}
	a := steeringFakeAgent(t, store, steeringToolStep("c1", "lookup", `{}`), steeringTextStep("done"))
	res, err := a.Invoke(ctx, thread, agent.Prompt("start"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != agent.StatusPaused || len(res.Pending) == 0 {
		t.Fatalf("expected approval pause: %+v", res)
	}

	const key = "operator-message/steer-inbox-1"
	if err := service.SteerPrompt(ctx, task, thread, "wrapped steering guidance", key); err != nil {
		t.Fatal(err)
	}
	entries := scanThreadEntries(t, store, thread)
	if count := countInboxEntries(entries, key); count != 1 {
		t.Fatalf("inbox entries for key = %d, want 1", count)
	}
	answered, err := service.steeringAnsweredInput(ctx, thread, key)
	if err != nil || answered {
		t.Fatalf("inbox steering must not count as input answer: answered=%v err=%v", answered, err)
	}

	// Outcome-unknown transport retries with the same key and exact bytes are
	// framework-level no-ops; a conflicting reuse of the key must fail loudly.
	if err := service.SteerPrompt(ctx, task, thread, "wrapped steering guidance", key); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if count := countInboxEntries(scanThreadEntries(t, store, thread), key); count != 1 {
		t.Fatalf("retry duplicated inbox entries: count=%d", count)
	}
	if err := service.SteerPrompt(ctx, task, thread, "different content", key); err == nil {
		t.Fatal("conflicting reuse of steering key must fail")
	}
}

// TestServiceSteerPromptAnswersInputWait reproduces the race where the turn
// finishes before the steering write lands: Steer answers the durable input
// wait instead of writing the inbox, and the admission controller must detect
// that boundary crossing to enqueue continuation.
func TestServiceSteerPromptAnswersInputWait(t *testing.T) {
	ctx := context.Background()
	const task = "task-steer-input"
	service, store := steeringTestService(t, task)
	thread := ServiceThreadID(task)
	if _, err := EnsureStoreWorkerAssignment(ctx, store, task, store.placementKey); err != nil {
		t.Fatal(err)
	}
	a := steeringFakeAgent(t, store, steeringTextStep("done"))
	res, err := a.Invoke(ctx, thread, agent.Prompt("start"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != agent.StatusReady {
		t.Fatalf("expected ready input wait: %+v", res)
	}

	const key = "operator-message/steer-input-1"
	if err := service.SteerPrompt(ctx, task, thread, "wrapped next instruction", key); err != nil {
		t.Fatal(err)
	}
	answered, err := service.steeringAnsweredInput(ctx, thread, key)
	if err != nil || !answered {
		t.Fatalf("input-wait steering must be detected: answered=%v err=%v", answered, err)
	}
	if count := countInboxEntries(scanThreadEntries(t, store, thread), key); count != 0 {
		t.Fatalf("input answer must not write inbox entries: count=%d", count)
	}
	if err := service.SteerPrompt(ctx, task, thread, "wrapped next instruction", key); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
}

// TestServiceSteerPromptRejectsUnassignedAndRemoteWorkspaces covers the
// routing fail-closed boundary: direct thread writes must never bypass the
// durable assignment authority.
func TestServiceSteerPromptRejectsUnassignedAndRemoteWorkspaces(t *testing.T) {
	ctx := context.Background()
	const task = "task-steer-routing"
	service, store := steeringTestService(t, task)
	thread := ServiceThreadID(task)

	err := service.SteerPrompt(ctx, task, thread, "guidance", "operator-message/unassigned-1")
	if !errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		t.Fatalf("unassigned steering error = %v", err)
	}
	if _, err := EnsureStoreWorkerAssignment(ctx, store, task, "foreign-placement"); err != nil {
		t.Fatal(err)
	}
	err = service.SteerPrompt(ctx, task, thread, "guidance", "operator-message/remote-1")
	if !errors.Is(err, ErrServiceSteeringRemoteWorkspace) {
		t.Fatalf("remote steering error = %v", err)
	}
}

// TestServiceSteeringAdmissionFallsBackToInputAtBoundary reproduces the race
// resolution where no current turn exists: the steering row must use the
// ordinary keyed input path rather than being dropped or mislabeled.
func TestServiceSteeringAdmissionFallsBackToInputAtBoundary(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	service.registry.RegisterInfo(serve.AgentInfo{Name: "task-steer-ready"}, func(context.Context) (serve.Agent, error) { return nil, nil })
	thread := ServiceThreadID("task-steer-ready")
	message, err := store.messages.CreateOperatorMessageKind(t.Context(), "task-steer-ready", thread, "wrapped steering", "steering", ServiceOperatorMessageKindSteer)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.admitOperatorMessage(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	admitted, err := store.messages.OperatorMessage(t.Context(), message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.State != ServiceOperatorMessageAdmitted || admitted.RunID == "" {
		t.Fatalf("input-boundary steering fallback must admit as keyed input: %+v", admitted)
	}
}

// TestServiceSteeringAdmissionMidTurnLifecycle exercises the full product
// lane: claim, durable steering write, and lifecycle completion with no run
// ID because guidance joined the existing invocation rather than starting a
// new one.
func TestServiceSteeringAdmissionMidTurnLifecycle(t *testing.T) {
	ctx := context.Background()
	const task = "task-steer-admit"
	service, store := steeringTestService(t, task)
	thread := ServiceThreadID(task)
	if _, err := EnsureStoreWorkerAssignment(ctx, store, task, store.placementKey); err != nil {
		t.Fatal(err)
	}
	a := steeringFakeAgent(t, store, steeringToolStep("c1", "lookup", `{}`), steeringTextStep("done"))
	res, err := a.Invoke(ctx, thread, agent.Prompt("start"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != agent.StatusPaused {
		t.Fatalf("expected approval pause: %+v", res)
	}

	message, err := store.messages.CreateOperatorMessageKind(ctx, task, thread, "wrapped steering", "steering", ServiceOperatorMessageKindSteer)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.admitOperatorMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	admitted, err := store.messages.OperatorMessage(ctx, message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.State != ServiceOperatorMessageAdmitted || admitted.RunID != "" {
		t.Fatalf("mid-turn steering lifecycle = %+v, want admitted with empty run id", admitted)
	}
	key := "operator-message/" + message.ID
	if count := countInboxEntries(scanThreadEntries(t, store, thread), key); count != 1 {
		t.Fatalf("admission inbox entries for key = %d, want 1", count)
	}
}

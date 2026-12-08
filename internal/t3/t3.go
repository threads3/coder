package t3

import (
	"context"
	"fmt"
	"iter"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/integrations/model/provider"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/sandbox"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/x/code"
	"github.com/threads3/threads3/x/code/tui"
)

type Config struct {
	Workdir, ConfigDir, Model, ApprovalMode, GitCommonDir string
	OnThreadChange                                        func(string) error
	OnApprovalModeChange                                  func(string) error
}

type Event struct {
	Type        string                    `json:"type"`
	Text        string                    `json:"text,omitempty"`
	ToolCallID  string                    `json:"tool_call_id,omitempty"`
	ToolName    string                    `json:"tool_name,omitempty"`
	IsError     *bool                     `json:"is_error,omitempty"`
	ApprovalKey string                    `json:"approval_key,omitempty"`
	Allowed     []deep.DecisionType       `json:"allowed,omitempty"`
	Nested      map[string]ApprovalOption `json:"nested,omitempty"`
	SubtaskID   string                    `json:"subtask_id,omitempty"`
	Agent       string                    `json:"agent,omitempty"`
}

type Status string

const (
	Completed     Status = "completed"
	NeedsApproval Status = "needs_approval"
	Blocked       Status = "blocked"
	Failed        Status = "failed"
	Cancelled     Status = "cancelled"
)

type Result struct {
	Status Status
	Text   string
	Reason string
}

type Session interface {
	Run(ctx context.Context, thread, prompt string, emit func(Event) error) (Result, error)
	Resume(ctx context.Context, thread, answers string, emit func(Event) error) (Result, error)
	Interactive(ctx context.Context, thread string) error
	Close() error
}

type session struct {
	a     *code.Agent
	cfg   Config
	model string
	mode  code.ApprovalMode
}

func ValidateApprovalMode(s string) error {
	_, err := code.ParseApprovalMode(s)
	return err
}

func ResolveModel(s string) (string, error) {
	spec, err := provider.Parse(s)
	if err != nil {
		return "", err
	}
	return spec.ProviderName + ":" + spec.Model, nil
}

func Open(cfg Config) (Session, error) {
	mode, err := code.ParseApprovalMode(cfg.ApprovalMode)
	if err != nil {
		return nil, err
	}
	s := &session{cfg: cfg, mode: mode}
	if _, err := s.rebuild(cfg.Model); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *session) rebuild(spec string) (*code.Agent, error) {
	return s.rebuildWithMode(spec, s.mode)
}

func (s *session) rebuildWithMode(spec string, mode code.ApprovalMode) (*code.Agent, error) {
	m, err := provider.Open(spec)
	if err != nil {
		return nil, err
	}
	cfg := s.cfg
	// deep keeps apply_patch opt-in for embedders. coder enables it as its
	// multi-file edit tool; the pinned threads3 version executes those patches
	// with snapshot-based rollback when a backend operation fails.
	fileTools := append(append([]string(nil), deep.FileTools...), deep.ToolApplyPatch)
	coding := code.Config{
		Name: "coder", Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: mode,
		Rules: []policy.Rule{
			{Tool: "web_fetch", Decision: policy.DecisionDeny},
			{Tool: "web_search", Decision: policy.DecisionDeny},
		},
		SystemPrompt: workflowPrompt,
		DeepOptions:  []deep.Option{deep.WithFileTools(fileTools...)},
	}
	env, err := code.Prepare(coding)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "linux" && isWithin("/tmp", cfg.GitCommonDir) && !isWithin(env.Workdir, cfg.GitCommonDir) {
		env.Sandbox.Impl = gitMetadataSandbox{Sandbox: env.Sandbox.ImplOrDefault(), path: cfg.GitCommonDir}
	}
	a, err := code.NewWithEnvironment(m, env, coding)
	if err != nil {
		return nil, err
	}
	if mode != s.mode && cfg.OnApprovalModeChange != nil {
		if err := cfg.OnApprovalModeChange(string(mode)); err != nil {
			_ = a.Close()
			return nil, fmt.Errorf("persist approval mode: %w", err)
		}
	}
	if s.a != nil {
		_ = s.a.Close()
	}
	s.a, s.model, s.mode = a, spec, mode
	return a, nil
}

func isWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

type gitMetadataSandbox struct {
	sandbox.Sandbox
	path string
}

func (s gitMetadataSandbox) Wrap(ctx context.Context, spec sandbox.Spec, argv []string) (*exec.Cmd, error) {
	if len(argv) > 0 && argv[0] == "git" {
		spec.RestrictReads = true
		spec.ReadRoots = append(spec.ReadRoots[:len(spec.ReadRoots):len(spec.ReadRoots)], s.path)
	}
	return s.Sandbox.Wrap(ctx, spec, argv)
}

func (s *session) Close() error { return s.a.Close() }

func (s *session) interactiveConfig(thread string) tui.Config {
	return tui.Config{
		Agent: s.a, Workdir: s.a.Env.Workdir, Thread: thread, Model: s.model, ApprovalMode: s.mode,
		SetModel: s.rebuild,
		SetApprovalMode: func(mode code.ApprovalMode) (*code.Agent, error) {
			mode, err := code.ParseApprovalMode(string(mode))
			if err != nil {
				return nil, err
			}
			return s.rebuildWithMode(s.model, mode)
		},
	}
}

func (s *session) Run(ctx context.Context, thread, prompt string, emit func(Event) error) (Result, error) {
	return consume(ctx, emit, func(ctx context.Context) iter.Seq2[agent.Event, error] {
		return s.a.Stream(ctx, thread, deep.UserMessages(deep.UserText(prompt)))
	})
}

func consume(ctx context.Context, emit func(Event) error, stream func(context.Context) iter.Seq2[agent.Event, error]) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var sinkErr error
	for ev, err := range stream(ctx) {
		if sinkErr != nil {
			// Keep consuming after cancellation so the stream can collect the invocation outcome.
			continue
		}
		if err != nil {
			return Result{}, err
		}
		switch ev.Kind {
		case agent.EventMessage:
			if ev.Message != nil {
				sinkErr = emitMessage(ev, emit)
			}
		case agent.EventResult:
			if ev.Result == nil {
				return Result{}, fmt.Errorf("threads3 stream returned no result")
			}
			return finish(ev.Result, emit)
		}
		if sinkErr != nil {
			cancel()
		}
	}
	if sinkErr != nil {
		return Result{}, sinkErr
	}
	return Result{}, fmt.Errorf("threads3 stream ended without a result")
}

// Project tool events from committed messages rather than the best-effort live broker.
func emitMessage(ev agent.Event, emit func(Event) error) error {
	send := func(e Event) error {
		if ev.Task != "" {
			e.SubtaskID, e.Agent = ev.Task, ev.Agent
		}
		return emit(e)
	}
	m := ev.Message
	var message strings.Builder
	for _, b := range m.Content {
		switch b.Type {
		case schema.BlockText:
			if m.Role == schema.RoleAssistant {
				message.WriteString(b.Text)
			}
		case schema.BlockToolUse:
			if err := send(Event{Type: "tool.call", ToolCallID: b.ToolCallID, ToolName: b.ToolName}); err != nil {
				return err
			}
		case schema.BlockToolResult:
			if err := send(Event{Type: "tool.result", ToolCallID: b.ToolCallID, IsError: &b.IsError}); err != nil {
				return err
			}
		}
	}
	if message.Len() > 0 {
		return send(Event{Type: "message", Text: message.String()})
	}
	return nil
}

func finish(r *agent.Result, emit func(Event) error) (Result, error) {
	result := Result{Status: Blocked, Text: r.Text()}
	switch r.Status {
	case agent.StatusReady:
		switch {
		case r.Message != nil && r.Message.StopReason == schema.StopMaxTokens:
			result.Status, result.Reason = Failed, schema.StopMaxTokens
		case r.Message != nil && r.Message.StopReason == schema.StopRefusal:
		default:
			result.Status = Completed
		}
	case agent.StatusPaused:
		requests := deep.Requests(r)
		for _, p := range r.Pending {
			if req, ok := requests[p.Key]; ok {
				result.Status = NeedsApproval
				if err := emit(approvalEvent(p.Key, req)); err != nil {
					return Result{}, err
				}
			}
		}
	case agent.StatusOutcomeUnknown:
		result.Reason = "outcome_unknown"
	}
	return result, nil
}

func delegationCallID(key string) string {
	tail, ok := strings.CutPrefix(key, "deep/task-approval/")
	if i := strings.LastIndexByte(tail, '/'); ok && i > 0 {
		return tail[:i]
	}
	return ""
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "task" {
		return taskCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "resume" {
		return resumeCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "eval" {
		return evalCommand(ctx, args[1:], stdout, stderr)
	}
	flags := flag.NewFlagSet("coder", flag.ContinueOnError)
	flags.SetOutput(stderr)
	prompt := flags.String("p", "", "run a single prompt without the terminal UI")
	model := flags.String("model", "", "model in provider:name form (default: provider from environment)")
	mode := flags.String("approve-mode", "ask", "approval mode: plan, ask, auto, or yolo")
	output := flags.String("output", "text", "headless output format: text or jsonl")
	inPlace := flags.Bool("in-place", false, "use the current Git checkout instead of a new worktree")
	governance := addBudgetFlags(flags)
	safetyFlags := addPolicyFlags(flags)
	sandbox := addSandboxFlags(flags)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int {
		return commandError(ctx, stderr, err)
	}
	headless := false
	flags.Visit(func(f *flag.Flag) { headless = headless || f.Name == "p" })
	if flags.NArg() != 0 || headless && strings.TrimSpace(*prompt) == "" {
		return fail(errors.New("pass a non-empty prompt with -p; positional arguments are not accepted"))
	}
	if *output != "text" && (*output != "jsonl" || !headless) {
		return fail(errors.New("--output accepts text, or jsonl with -p"))
	}
	if err := t3.ValidateApprovalMode(*mode); err != nil {
		return fail(err)
	}
	resolvedModel, err := t3.ResolveModel(*model)
	if err != nil {
		return fail(err)
	}
	budget, fallbackModels, err := governance.config()
	if err != nil {
		return fail(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	state, err := workspace.StateDir()
	if err != nil {
		return fail(err)
	}
	policySnapshot, err := safetyFlags.snapshot(state)
	if err != nil {
		return fail(err)
	}
	sandboxNetwork, sandboxReadRoots, err := sandbox.config()
	if err != nil {
		return fail(err)
	}
	w, err := workspace.Prepare(ctx, dir, state, *inPlace)
	if err != nil {
		return fail(err)
	}
	unlock, err := workspace.Lock(ctx, state, w.ID)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	w.Thread, w.Model, w.ApprovalMode = w.ID, resolvedModel, *mode
	w.BudgetMaxTurns, w.BudgetMaxInputTokens, w.BudgetMaxOutputTokens = budget.MaxTurns, budget.MaxInputTokens, budget.MaxOutputTokens
	w.BudgetMaxDuration, w.BudgetMaxCostUSD = budget.MaxDuration, budget.MaxCostUSD
	w.FallbackModels = append([]string(nil), fallbackModels...)
	w.SandboxNetwork = sandboxNetwork
	w.SandboxReadRoots = append([]string(nil), sandboxReadRoots...)
	w.Policy = append(json.RawMessage(nil), policySnapshot...)
	w.Checkpoint, err = t3.CreateCheckpoint(ctx, w.Path)
	if err != nil {
		if ctx.Err() != nil {
			return fail(err)
		}
		fmt.Fprintln(stderr, "coder: task checkpoint unavailable:", err)
	}
	if err := w.Save(state); err != nil {
		return fail(err)
	}
	cfg := taskConfig(state, w)
	if headless {
		return runHeadless(ctx, w, cfg, *output == "jsonl", false, stdout, stderr, func(s t3.Session, emit func(t3.Event) error) (t3.Result, error) {
			return s.Run(ctx, w.Thread, *prompt, emit)
		})
	}
	fmt.Fprintln(stderr, "coder workspace:", w.Path)
	save := func(next workspace.Workspace) error {
		if err := next.Save(state); err != nil {
			return err
		}
		w = next
		return nil
	}
	cfg.OnThreadChange = func(thread string) error {
		next := w
		next.Thread = thread
		return save(next)
	}
	cfg.OnApprovalModeChange = func(mode string) error {
		next := w
		next.ApprovalMode = mode
		return save(next)
	}
	s, err := t3.Open(cfg)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if err := s.Interactive(ctx, w.Thread); err != nil {
		return fail(err)
	}
	if ctx.Err() != nil {
		return exitCode(t3.Cancelled)
	}
	return exitCode(t3.Completed)
}

func commandError(ctx context.Context, stderr io.Writer, err error) int {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return exitCode(t3.Cancelled)
	}
	fmt.Fprintln(stderr, "coder:", err)
	return exitCode(t3.Failed)
}

type wireEvent struct {
	Version      int       `json:"version"`
	TaskID       string    `json:"task_id"`
	ThreadID     string    `json:"thread_id"`
	Workspace    string    `json:"workspace,omitempty"`
	BaseCommit   string    `json:"base_commit,omitempty"`
	Status       t3.Status `json:"status,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	TurnLimitKey string    `json:"turn_limit_key,omitempty"`
	MaxTurns     int       `json:"max_turns,omitempty"`
	Resumed      bool      `json:"resumed,omitempty"`
	t3.Event
}

func runHeadless(ctx context.Context, w workspace.Workspace, cfg t3.Config, jsonl, resumed bool, stdout, stderr io.Writer, invoke func(t3.Session, func(t3.Event) error) (t3.Result, error)) int {
	enc := json.NewEncoder(stdout)
	encode := func(ev wireEvent) error {
		ev.Version, ev.TaskID, ev.ThreadID = 1, w.ID, w.Thread
		return enc.Encode(ev)
	}
	emit := func(ev t3.Event) error {
		if jsonl {
			return encode(wireEvent{Event: ev})
		}
		if ev.Type == "approval.needed" {
			fmt.Fprintf(stderr, "coder: approval needed for %s (%s)\n", ev.ToolName, ev.ApprovalKey)
			printNestedApprovals(stderr, "  ", ev.Nested)
		}
		return nil
	}
	if jsonl {
		err := encode(wireEvent{Event: t3.Event{Type: "run.started"}, Workspace: w.Path, BaseCommit: w.Base, Resumed: resumed})
		if err != nil {
			fmt.Fprintln(stderr, "coder:", err)
			return exitCode(t3.Failed)
		}
	} else {
		fmt.Fprintln(stderr, "coder workspace:", w.Path)
	}
	var result t3.Result
	s, err := t3.Open(cfg)
	if err == nil {
		result, err = invoke(s, emit)
		err = errors.Join(err, s.Close())
	}
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		result.Status = t3.Cancelled
	case err != nil:
		fmt.Fprintln(stderr, "coder:", err)
		result.Status = t3.Failed
	}
	if jsonl {
		if err := encode(wireEvent{Event: t3.Event{Type: "run.finished"}, Status: result.Status, Reason: result.Reason, TurnLimitKey: result.TurnLimitKey, MaxTurns: result.MaxTurns}); err != nil {
			fmt.Fprintln(stderr, "coder:", err)
			return exitCode(t3.Failed)
		}
	} else {
		if result.Text != "" {
			if _, err := fmt.Fprintln(stdout, result.Text); err != nil {
				fmt.Fprintln(stderr, "coder:", err)
				return exitCode(t3.Failed)
			}
		}
		if result.Status == t3.Blocked {
			fmt.Fprintln(stderr, "coder: the run is blocked")
		}
		if result.Reason != "" {
			fmt.Fprintln(stderr, "coder:", result.Reason)
		}
		if result.TurnLimitKey != "" {
			fmt.Fprintf(stderr, "coder: turn checkpoint %s (max_turns=%d)\n", result.TurnLimitKey, result.MaxTurns)
		}
	}
	return exitCode(result.Status)
}

func exitCode(status t3.Status) int {
	switch status {
	case t3.Completed:
		return 0
	case t3.NeedsApproval:
		return 10
	case t3.Blocked:
		return 11
	case t3.Cancelled:
		return 130
	default:
		return 1
	}
}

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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// fetchGitHubIssue is a function variable solely so CLI tests can substitute
// the network boundary with a local fixture. Production uses the small GitHub
// client directly; task records and prompts never receive its token.
var fetchGitHubIssue = func(ctx context.Context, rawURL string) (codergithub.Issue, error) {
	ref, err := codergithub.ParseIssueURL(rawURL)
	if err != nil {
		return codergithub.Issue{}, err
	}
	return codergithub.ClientFromEnv().FetchIssue(ctx, ref)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "team" {
		return teamCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "task" {
		return taskCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "resume" {
		return resumeCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "eval" {
		return evalCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "pair-device" {
		return pairDeviceCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "authorize-browser" {
		return authorizeBrowserCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "serve" {
		return serveCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "worker" {
		return workerCommand(ctx, args[1:], stdout, stderr)
	}
	flags := flag.NewFlagSet("coder", flag.ContinueOnError)
	flags.SetOutput(stderr)
	prompt := flags.String("p", "", "run a single prompt without the terminal UI")
	issueURL := flags.String("issue", "", "run a GitHub issue URL headlessly (https://github.com/owner/repo/issues/N)")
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
	flags.Visit(func(f *flag.Flag) { headless = headless || f.Name == "p" || f.Name == "issue" })
	if flags.NArg() != 0 || headless && strings.TrimSpace(*prompt) == "" && strings.TrimSpace(*issueURL) == "" {
		return fail(errors.New("pass a non-empty prompt with -p or an issue URL with --issue; positional arguments are not accepted"))
	}
	if strings.TrimSpace(*prompt) != "" && strings.TrimSpace(*issueURL) != "" {
		return fail(errors.New("pass either -p or --issue, not both"))
	}
	if *output != "text" && (*output != "jsonl" || !headless) {
		return fail(errors.New("--output accepts text, or jsonl with -p/--issue"))
	}
	*mode = t3.CanonicalApprovalMode(*mode)
	if err := t3.ValidateApprovalMode(*mode); err != nil {
		return fail(err)
	}
	state, err := workspace.StateDir()
	if err != nil {
		return fail(err)
	}
	budget, fallbackModels, err := governance.config(filepath.Join(state, "threads3"))
	if err != nil {
		return fail(err)
	}
	input := *prompt
	var issue codergithub.Issue
	if strings.TrimSpace(*issueURL) != "" {
		issue, err = fetchGitHubIssue(ctx, *issueURL)
		if err != nil {
			return fail(err)
		}
		input = codergithub.IssuePrompt(issue)
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	modelSpec := *model
	if modelSpec == "" {
		// An operator-configured default model outranks environment-based
		// provider auto-selection; the flag still wins over both.
		if configured, err := t3.DefaultModel(filepath.Join(state, "threads3")); err != nil {
			return fail(err)
		} else if configured != "" {
			modelSpec = configured
		}
	}
	resolvedModel, err := t3.ResolveModelWithConfig(filepath.Join(state, "threads3"), modelSpec)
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
	w.SessionBackend = workspace.SessionBackendSharedSQL
	storeCfg, err := t3.LoadServiceStoreConfig(state)
	if err != nil {
		return fail(err)
	}
	w.SessionStoreBackend = storeCfg.Backend
	w.SessionStoreEndpoint, err = t3.ServiceStoreEndpoint(storeCfg)
	if err != nil {
		return fail(err)
	}
	launch := taskLaunchSettings{
		Model:            resolvedModel,
		ApprovalMode:     *mode,
		Budget:           budget,
		FallbackModels:   fallbackModels,
		SandboxNetwork:   sandboxNetwork,
		SandboxReadRoots: sandboxReadRoots,
		Policy:           policySnapshot,
	}
	checkpointErr := launch.apply(ctx, &w)
	if issue.Reference.Number != 0 {
		w.IssueURL = issue.HTMLURL
		if w.IssueURL == "" {
			w.IssueURL = strings.TrimSpace(*issueURL)
		}
		w.IssueRepository = issue.Reference.Repository()
		w.IssueNumber = issue.Reference.Number
		w.IssueTitle = issue.Title
	}
	if checkpointErr != nil {
		if ctx.Err() != nil {
			return fail(checkpointErr)
		}
		fmt.Fprintln(stderr, "coder: task checkpoint unavailable:", checkpointErr)
	}
	if err := w.Save(state); err != nil {
		return fail(err)
	}
	cfg, err := taskConfig(state, w)
	if err != nil {
		return fail(err)
	}
	if headless {
		return runHeadless(ctx, w, cfg, state, *output == "jsonl", false, stdout, stderr, func(s t3.Session, emit func(t3.Event) error) (t3.Result, error) {
			return s.Run(ctx, w.Thread, input, emit)
		})
	}
	fmt.Fprintln(stderr, "coder workspace:", w.Path)
	save := func(mutate func(*workspace.Workspace)) error {
		next, err := workspace.Update(ctx, state, w.ID, func(record *workspace.Workspace) error {
			mutate(record)
			return nil
		})
		if err != nil {
			return err
		}
		w = next
		return nil
	}
	cfg.OnThreadChange = func(thread string) error {
		return save(func(next *workspace.Workspace) { next.Thread = thread })
	}
	cfg.OnApprovalModeChange = func(mode string) error {
		return save(func(next *workspace.Workspace) { next.ApprovalMode = mode })
	}
	s, err := t3.OpenContext(ctx, cfg)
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
	Version       int       `json:"version"`
	TaskID        string    `json:"task_id"`
	ThreadID      string    `json:"thread_id"`
	Workspace     string    `json:"workspace,omitempty"`
	BaseCommit    string    `json:"base_commit,omitempty"`
	Status        t3.Status `json:"status,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	TurnLimitKey  string    `json:"turn_limit_key,omitempty"`
	MaxTurns      int       `json:"max_turns,omitempty"`
	Resumed       bool      `json:"resumed,omitempty"`
	PatchFile     string    `json:"patch_file,omitempty"`
	PatchError    string    `json:"patch_error,omitempty"`
	EvidenceFile  string    `json:"evidence_file,omitempty"`
	EvidenceError string    `json:"evidence_error,omitempty"`
	t3.Event
}

func runHeadless(ctx context.Context, w workspace.Workspace, cfg t3.Config, state string, jsonl, resumed bool, stdout, stderr io.Writer, invoke func(t3.Session, func(t3.Event) error) (t3.Result, error)) int {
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
	s, err := t3.OpenContext(ctx, cfg)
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
	patchFile, patchError := writeIssuePatchArtifact(ctx, state, w, stderr)
	evidenceFile, evidenceError := writeIssueEvidenceArtifact(state, w, result)
	if evidenceError != nil {
		fmt.Fprintln(stderr, "coder: test evidence artifact unavailable:", evidenceError)
	}
	if jsonl {
		if err := encode(wireEvent{Event: t3.Event{Type: "run.finished"}, Status: result.Status, Reason: result.Reason, TurnLimitKey: result.TurnLimitKey, MaxTurns: result.MaxTurns, PatchFile: patchFile, PatchError: patchError, EvidenceFile: evidenceFile, EvidenceError: errorString(evidenceError)}); err != nil {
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
		if patchFile != "" {
			fmt.Fprintln(stderr, "coder patch:", patchFile)
		}
		if evidenceFile != "" {
			fmt.Fprintln(stderr, "coder evidence:", evidenceFile)
		}
	}
	return exitCode(result.Status)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// writeCurrentPatchArtifact snapshots the current reviewable workspace diff.
// Extraction gets a short cancellation-independent deadline for the same
// reason as evaluation artifact writes: losing the artifact merely because
// the operator interrupted the model or disconnected a browser would defeat
// pause/resume/undo auditability. Extraction failures are diagnostics rather
// than a new execution failure; durable events remain the primary record.
//
// The helper deliberately does not require an issue URL. Restore and explicit
// `task patch` both make patch.diff part of the review surface, and leaving a
// stale pre-rollback diff would be worse than recording an explicitly empty
// current patch.
func writeCurrentPatchArtifact(ctx context.Context, state string, w workspace.Workspace, stderr io.Writer) (string, string) {
	extractCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	artifact, err := workspace.WritePatchArtifact(extractCtx, state, w)
	stop()
	if err != nil {
		fmt.Fprintln(stderr, "coder: patch artifact unavailable:", err)
		return "", err.Error()
	}
	return artifact.Path, ""
}

// writeIssuePatchArtifact is the legacy headless automatic artifact path. The
// CLI compatibility contract still pays for automatic patch extraction only on
// GitHub-issue tasks; the service console uses writeCurrentPatchArtifact for
// every general-agent task because its review surface depends on that signal.
func writeIssuePatchArtifact(ctx context.Context, state string, w workspace.Workspace, stderr io.Writer) (string, string) {
	if w.IssueURL == "" {
		return "", ""
	}
	return writeCurrentPatchArtifact(ctx, state, w, stderr)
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

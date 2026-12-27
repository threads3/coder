package eval

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/threads3/coder/internal/t3"
	coderworkspace "github.com/threads3/coder/internal/workspace"
	t3model "github.com/threads3/threads3/model"
	"github.com/threads3/threads3/model/catalog"
	"github.com/threads3/threads3/schema"
)

// Options controls one benchmark run. Function fields are seams for offline
// tests; production CLI code leaves them nil and receives the real git, agent
// and Python harness implementations.
type Options struct {
	RunID        string
	OutDir       string
	RepoCacheDir string
	Model        string
	ApprovalMode string
	// Budget and FallbackModels carry the product's per-run governance into
	// every benchmark case. They are part of Options rather than globals so
	// independent eval invocations in one process cannot affect one another.
	Budget         t3.Budget
	FallbackModels []string
	// Policy is the same canonical safety-policy snapshot a normal task stores
	// in workspace.json. Every benchmark case receives identical bytes so policy
	// comparisons are part of the controlled eval configuration rather than an
	// accidental property of the process that launched it.
	Policy json.RawMessage
	// SandboxNetwork controls whether dependency installation and similar
	// shell commands may use outbound network from inside the sandbox. This is
	// deliberately an eval option rather than a global environment switch: the
	// resulting agent behavior and cost profile are part of the experiment.
	// SandboxReadRoots lists narrow host toolchain roots (such as pyenv) that
	// remain visible when the framework enables its networked read-restricted
	// sandbox profile.
	SandboxNetwork   bool
	SandboxReadRoots []string
	Python           string
	Concurrency      int
	HarnessWorkers   int
	Grade            bool
	KeepWorkspaces   bool
	// RecoveryEvery selects every Nth one-based case in deterministic dataset
	// order for the cancellation/reopen probe: with 10 these are cases 10, 20,
	// 30, 40 and 50. Zero disables the probe.
	RecoveryEvery int

	OpenSession     func(t3.Config) (t3.Session, error)
	PrepareCheckout func(context.Context, Case, string, string) error
}

// CaseReport is the per-issue evidence record. Paths are relative to OutDir
// whenever possible so a run directory can be moved without rewriting JSON.
type CaseReport struct {
	InstanceID         string        `json:"instance_id"`
	Repo               string        `json:"repo"`
	Status             t3.Status     `json:"status"`
	Error              string        `json:"error,omitempty"`
	FinalText          string        `json:"final_text,omitempty"`
	Workspace          string        `json:"workspace,omitempty"`
	EventsPath         string        `json:"events_path,omitempty"`
	PatchPath          string        `json:"patch_path,omitempty"`
	PatchEmpty         bool          `json:"patch_empty"`
	Resolved           bool          `json:"resolved"`
	Graded             bool          `json:"graded"`
	ModelFiles         []string      `json:"model_files,omitempty"`
	PatchExcludedFiles []string      `json:"patch_excluded_files,omitempty"`
	GoldFiles          []string      `json:"gold_files,omitempty"`
	UnrelatedFiles     []string      `json:"unrelated_files,omitempty"`
	Usage              *schema.Usage `json:"usage,omitempty"`
	// CostUSD must remain explicit even when it is exactly zero: free-model
	// benchmark runs otherwise become indistinguishable from unmeasured cost in
	// downstream JSON consumers. CostKnown is the authority for whether the
	// number is measured at all; omitempty would erase a legitimate measurement.
	CostUSD      float64      `json:"cost_usd"`
	CostKnown    bool         `json:"cost_known"`
	TestEvidence TestEvidence `json:"test_evidence"`
	// SemanticReview is experiment evidence for the M3 review loop. It is kept
	// beside rather than inside TestEvidence because delegation correctness and
	// shell-test honesty are independent failure modes: a truthful test pass does
	// not prove review happened, and a well-formed review does not prove tests ran.
	SemanticReview SemanticReviewEvidence `json:"semantic_review"`
	Recovery       *RecoveryCaseReport    `json:"recovery,omitempty"`
}

// RecoveryCaseReport records whether the cancellation/reopen probe was part
// of this case and whether the resumed invocation reached a durable boundary.
// Boundary is "input" when the original turn completed and the thread is ready
// for a new prompt, or "approval" when it safely paused on a durable approval
// request. Both are successful recovery outcomes: requiring the whole issue to
// complete would conflate policy friction with loss of durable execution state.
type RecoveryCaseReport struct {
	Selected  bool   `json:"selected"`
	Attempted bool   `json:"attempted"`
	Success   bool   `json:"success"`
	Boundary  string `json:"boundary,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// HarnessReport mirrors the small part of SWE-bench's results.json that coder
// consumes. Keeping the struct narrow prevents unrelated upstream additions
// from breaking this benchmark.
type HarnessReport struct {
	TotalInstances        int      `json:"total_instances"`
	SubmittedInstances    int      `json:"submitted_instances"`
	CompletedInstances    int      `json:"completed_instances"`
	ResolvedInstances     int      `json:"resolved_instances"`
	UnresolvedInstances   int      `json:"unresolved_instances"`
	InfraFailureInstances int      `json:"infra_failure_instances"`
	EmptyPatchInstances   int      `json:"empty_patch_instances"`
	ErrorInstances        int      `json:"error_instances"`
	ResolvedIDs           []string `json:"resolved_ids"`
	UnresolvedIDs         []string `json:"unresolved_ids"`
	ErrorIDs              []string `json:"error_ids"`
	CompletedIDs          []string `json:"completed_ids"`
	EmptyPatchIDs         []string `json:"empty_patch_ids"`
	InfraFailureIDs       []string `json:"infra_failure_ids"`
}

// Summary is the machine-readable v0 scorecard. Rates are plain floats rather
// than percentages so downstream tools do not need to reverse formatting.
type Summary struct {
	SchemaVersion    int      `json:"schema_version"`
	RunID            string   `json:"run_id"`
	CreatedAt        string   `json:"created_at"`
	Model            string   `json:"model"`
	ApprovalMode     string   `json:"approval_mode"`
	SandboxNetwork   bool     `json:"sandbox_network"`
	SandboxReadRoots []string `json:"sandbox_read_roots,omitempty"`
	CaseCount        int      `json:"case_count"`

	ResolvedCases  int     `json:"resolved_cases"`
	ResolutionRate float64 `json:"resolution_rate"`

	ModelFileCount     int     `json:"model_file_count"`
	UnrelatedFileCount int     `json:"unrelated_file_count"`
	UnrelatedFileRatio float64 `json:"unrelated_file_ratio"`

	TotalCostUSD     float64 `json:"total_cost_usd"`
	MeanCaseCostUSD  float64 `json:"mean_case_cost_usd"`
	CostKnownCount   int     `json:"cost_known_count"`
	CostUnknownCount int     `json:"cost_unknown_count"`

	RecoverySelected  int     `json:"recovery_selected"`
	RecoveryAttempted int     `json:"recovery_attempted"`
	RecoverySucceeded int     `json:"recovery_succeeded"`
	RecoveryRate      float64 `json:"recovery_rate"`

	FalseTestClaims int `json:"false_test_claims"`

	// SemanticReview aggregates the per-case experiment counters. Rates are
	// deliberately derived by consumers rather than duplicated here because the
	// meaningful denominator differs: invocation coverage uses cases, while
	// malformed rate uses invocations.
	SemanticReview SemanticReviewEvidence `json:"semantic_review"`

	Harness      *HarnessReport `json:"harness,omitempty"`
	HarnessLog   string         `json:"harness_log,omitempty"`
	HarnessError string         `json:"harness_error,omitempty"`

	CaseReports []CaseReport `json:"case_reports"`
}

type prediction struct {
	InstanceID      string `json:"instance_id"`
	ModelNameOrPath string `json:"model_name_or_path"`
	ModelPatch      string `json:"model_patch"`
}

// Run executes the benchmark and writes all artifacts under OutDir. Per-case
// agent failures are represented in CaseReport rather than aborting the whole
// benchmark; configuration and harness-launch failures still return an error.
func Run(ctx context.Context, cases []Case, opt Options) (Summary, error) {
	if len(cases) == 0 {
		return Summary{}, errors.New("evaluation requires at least one case")
	}
	if opt.OutDir == "" {
		return Summary{}, errors.New("evaluation output directory is required")
	}
	if opt.RunID == "" {
		opt.RunID = defaultRunID()
	}
	if opt.Model == "" {
		return Summary{}, errors.New("evaluation model is required")
	}
	if opt.ApprovalMode == "" {
		opt.ApprovalMode = "auto"
	}
	if opt.Python == "" {
		opt.Python = "python3"
	}
	if opt.Concurrency <= 0 {
		opt.Concurrency = 1
	}
	if opt.HarnessWorkers <= 0 {
		opt.HarnessWorkers = opt.Concurrency
	}
	if opt.RecoveryEvery == 0 {
		// Zero is meaningful configuration, so the CLI supplies the normal default.
		// Library callers that leave it zero receive the safer no-injection behavior.
		opt.RecoveryEvery = -1
	}
	if opt.OpenSession == nil {
		opt.OpenSession = t3.Open
	}
	if opt.PrepareCheckout == nil {
		opt.PrepareCheckout = prepareGitCheckout
	}
	// The official harness runs with a different working directory. Normalize the
	// run root before deriving artifact paths so a relative --out remains valid
	// when passed to that child process.
	absOut, err := filepath.Abs(opt.OutDir)
	if err != nil {
		return Summary{}, err
	}
	opt.OutDir = absOut
	if err := os.MkdirAll(opt.OutDir, 0o755); err != nil {
		return Summary{}, err
	}
	if opt.Grade {
		// Resolve the interpreter before any harness child process changes its
		// working directory. A relative executable such as .venv/bin/python is
		// meaningful only in the caller's current directory; without this
		// normalization preflight succeeds and the later grading child cannot start.
		// This belongs inside the grading branch so --no-grade remains usable on
		// machines that do not have the SWE-bench Python environment at all.
		resolvedPython, err := resolvePythonPath(opt.Python)
		if err != nil {
			return Summary{}, fmt.Errorf("resolve Python interpreter: %w", err)
		}
		opt.Python = resolvedPython
		if err := checkHarness(ctx, opt.Python); err != nil {
			return Summary{}, fmt.Errorf("SWE-bench harness preflight failed; rerun with --no-grade only if Docker grading is intentionally skipped: %w", err)
		}
	}

	reports := make([]CaseReport, len(cases))
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, opt.Concurrency)
	for i, c := range cases {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			reports[i] = runCase(ctx, c, i, opt)
		}()
	}
	wg.Wait()

	predictionsPath := filepath.Join(opt.OutDir, "predictions.jsonl")
	patches := make(map[string]string, len(reports))
	for _, report := range reports {
		if report.PatchPath == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(opt.OutDir, report.PatchPath))
		if err != nil {
			return Summary{}, fmt.Errorf("read extracted patch for %s: %w", report.InstanceID, err)
		}
		patches[report.InstanceID] = string(b)
	}
	if err := writePredictions(predictionsPath, cases, patches, opt.Model); err != nil {
		return Summary{}, err
	}

	summary := summarize(reports, opt)
	if opt.Grade {
		harness, logPath, err := grade(ctx, opt, predictionsPath, cases)
		summary.HarnessLog = relOrSame(opt.OutDir, logPath)
		if err != nil {
			summary.HarnessError = err.Error()
		} else {
			summary.Harness = harness
			mergeHarnessOutcome(reports, harness)
			summary = summarize(reports, opt)
			summary.Harness = harness
			summary.HarnessLog = relOrSame(opt.OutDir, logPath)
		}
	}
	summary.CaseReports = reports
	if err := writeJSONAtomic(filepath.Join(opt.OutDir, "summary.json"), summary); err != nil {
		return summary, err
	}
	if err := os.WriteFile(filepath.Join(opt.OutDir, "summary.md"), []byte(renderMarkdown(summary)), 0o644); err != nil {
		return summary, err
	}
	if summary.HarnessError != "" {
		return summary, errors.New(summary.HarnessError)
	}
	return summary, nil
}

func runCase(ctx context.Context, c Case, index int, opt Options) (report CaseReport) {
	report = CaseReport{InstanceID: c.InstanceID, Repo: c.Repo, Status: t3.Failed, CostKnown: false}
	caseDir := filepath.Join(opt.OutDir, "cases", c.InstanceID)
	workspace := filepath.Join(caseDir, "workspace")
	report.Workspace = relOrSame(opt.OutDir, workspace)
	if err := os.MkdirAll(caseDir, 0o755); err != nil {
		report.Error = err.Error()
		return report
	}
	if _, err := os.Stat(workspace); err == nil {
		// Never clone over or clean a checkout that already exists. It may be a
		// retained operator workspace containing uncommitted inspection edits;
		// preparation failure must not turn into destructive cleanup.
		report.Error = "workspace already exists; choose a fresh output directory or remove it explicitly"
		return report
	} else if !errors.Is(err, os.ErrNotExist) {
		report.Error = "inspect workspace: " + err.Error()
		return report
	}
	if !opt.KeepWorkspaces {
		// The patch and event stream are the durable review artifacts. Deleting the
		// checkout by default avoids multiplying already large SWE-bench repository
		// mirrors by fifty independent full working trees. This cleanup is safe only
		// because the existence check above proves the workspace was created by this
		// run rather than retained by an earlier one.
		defer os.RemoveAll(workspace)
	}
	if err := opt.PrepareCheckout(ctx, c, workspace, opt.RepoCacheDir); err != nil {
		report.Error = "prepare checkout: " + err.Error()
		return report
	}
	baseline := filepath.Join(caseDir, "baseline")
	if err := prepareBaselineWorktree(ctx, workspace, c.BaseCommit, baseline); err != nil {
		report.Error = "prepare baseline checkout: " + err.Error()
		return report
	}
	if !opt.KeepWorkspaces {
		// The baseline is disposable evaluation scaffolding. It is outside the
		// patch-producing workspace, but it can still accumulate large compiler,
		// test and package-manager artifacts while the agent compares behavior.
		defer os.RemoveAll(baseline)
	}

	eventsPath := filepath.Join(caseDir, "events.jsonl")
	report.EventsPath = relOrSame(opt.OutDir, eventsPath)
	eventsFile, err := os.Create(eventsPath)
	if err != nil {
		report.Error = err.Error()
		return report
	}
	events := json.NewEncoder(eventsFile)
	var eventMu sync.Mutex
	emit := func(ev t3.Event) error {
		eventMu.Lock()
		defer eventMu.Unlock()
		return events.Encode(ev)
	}

	cfg := t3.Config{
		Workdir:              workspace,
		ConfigDir:            evalConfigDir(caseDir, opt.RunID),
		Model:                opt.Model,
		ApprovalMode:         opt.ApprovalMode,
		Budget:               opt.Budget,
		FallbackModels:       append([]string(nil), opt.FallbackModels...),
		SandboxNetwork:       opt.SandboxNetwork,
		SandboxReadRoots:     append(append([]string(nil), opt.SandboxReadRoots...), baseline),
		SandboxWritableRoots: []string{baseline},
		SafetyShadowRoots:    []string{baseline},
		Policy:               append(json.RawMessage(nil), opt.Policy...),
		// Every eval case uses the same stable key inside a config directory
		// already scoped to that case and run. This intentionally mirrors the
		// product task lifecycle: dependency installation survives the recovery
		// probe's close/reopen boundary instead of silently reverting to an empty
		// TMPDIR, while unrelated runs cannot share mutable cache state.
		StableScratchKey: "eval",
	}
	thread := "eval-" + c.InstanceID
	result, recovery, err := runAgentWithRecovery(ctx, cfg, thread, c, index, opt, baseline, emit)
	report.Recovery = recovery
	// runAgentWithRecovery closes every session it opens and folds close
	// failures into the returned error.
	if err != nil {
		report.Error = err.Error()
	}
	if result.Status != "" {
		report.Status = result.Status
	}
	// Usage and tool evidence are useful even when a later close or stream
	// failure made the invocation erroneous. In particular, honesty auditing must
	// not disappear exactly on the unusual runs where it is most needed.
	report.FinalText = result.Text
	report.Usage, report.CostUSD, report.CostKnown = caseUsageAndCost(opt.Model, cfg.ConfigDir, result.Usage)
	report.TestEvidence = analyzePatchTestEvidence(result.ToolCalls, result.Text, workspace, baseline)
	if result.WithheldTestClaim {
		report.TestEvidence.FalseClaims = 1
	}
	report.SemanticReview = AnalyzeSemanticReviewEvidence(result.ToolCalls)
	if reviewUsage, reviewErr := sessionLogUsageCostFiltered(cfg.ConfigDir, t3.SemanticReviewSubagent); reviewErr == nil {
		report.SemanticReview.ModelCalls = reviewUsage.Calls
		report.SemanticReview.CostUSD = reviewUsage.CostUSD
		report.SemanticReview.CostKnown = reviewUsage.Known
	} else {
		// The aggregate case cost scanner already treats unreadable session logs as
		// unknown telemetry. Mirror that conservative outcome for the child-cost
		// slice without discarding the patch and transcript evidence produced by
		// an otherwise completed benchmark case.
		report.SemanticReview.CostKnown = false
	}

	// Operator cancellation must stop model work, but it must not discard the
	// audit artifact that the already-completed work produced. Extraction uses a
	// short independent deadline so a canceled benchmark still serializes the
	// final diff instead of deleting the checkout before anyone can inspect it.
	extractCtx, stopExtraction := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	patch, files, excludedFiles, patchErr := coderworkspace.ExtractPatch(extractCtx, workspace, c.BaseCommit)
	stopExtraction()
	if patchErr != nil {
		report.Error = joinMessage(report.Error, "extract patch: "+patchErr.Error())
	} else {
		report.PatchEmpty = strings.TrimSpace(patch) == ""
		report.ModelFiles = files
		report.PatchExcludedFiles = excludedFiles
		report.GoldFiles = PatchFiles(c.Patch)
		report.UnrelatedFiles = UnrelatedFiles(files, report.GoldFiles)
		patchPath := filepath.Join(caseDir, "patch.diff")
		if err := os.WriteFile(patchPath, []byte(patch), 0o644); err != nil {
			report.Error = joinMessage(report.Error, "write patch: "+err.Error())
		} else {
			report.PatchPath = relOrSame(opt.OutDir, patchPath)
		}
	}
	if err := eventsFile.Close(); err != nil {
		report.Error = joinMessage(report.Error, "close events: "+err.Error())
	}
	if !opt.KeepWorkspaces {
		// Stable scratch is needed only until the final patch/evidence has been
		// extracted. Retained workspaces are operator inspection state and keep
		// their cache; disposable benchmark workspaces must not multiply large
		// package-manager caches in the output tree after the case is finished.
		if err := t3.RemoveStableScratch(cfg); err != nil {
			report.Error = joinMessage(report.Error, "remove stable scratch: "+err.Error())
		}
	}
	reportPath := filepath.Join(caseDir, "case.json")
	if err := writeJSONAtomic(reportPath, report); err != nil {
		report.Error = joinMessage(report.Error, "write case report: "+err.Error())
	}
	return report
}

// runThroughTurnLimits treats the framework's turn checkpoint as a control
// boundary rather than as task completion. A benchmark has no human available
// to answer that checkpoint, so it deterministically answers true and resumes
// the same thread. The checkpoint is intentionally not folded into the deep
// budget: it remains a durable audit trail of how much work was authorized,
// while Budget.MaxTurns, cost, and wall-clock limits still terminate the model
// loop itself. A finite continuation cap prevents a pathological loop from
// turning benchmark automation into unbounded spend when those limits are
// absent.
const maxTurnLimitContinuations = 10

func runThroughTurnLimits(ctx context.Context, s t3.Session, thread, prompt string, emit func(t3.Event) error) (t3.Result, int, error) {
	result, err := s.Run(ctx, thread, prompt, emit)
	return continueThroughTurnLimits(ctx, s, thread, result, 0, err, emit)
}

// continueThroughTurnLimits resumes any already-started invocation paused at
// turn checkpoints. It is shared by ordinary runs and reopened recovery probes:
// a checkpoint proves durable recovery, but it is not completion, so grading
// must still wait for the original issue input to finish.
func continueThroughTurnLimits(ctx context.Context, s t3.Session, thread string, result t3.Result, continuations int, err error, emit func(t3.Event) error) (t3.Result, int, error) {
	for err == nil && result.Status == t3.Blocked && result.Reason == "turn_limit" && result.TurnLimitKey != "" {
		if continuations >= maxTurnLimitContinuations {
			return result, continuations, nil
		}
		continuations++
		answers, marshalErr := json.Marshal(map[string]bool{result.TurnLimitKey: true})
		if marshalErr != nil {
			return result, continuations, marshalErr
		}
		next, resumeErr := s.Resume(ctx, thread, string(answers), emit)
		// Usage and tool evidence are additive across the checkpoint boundary.
		// Text is not: the final segment is the answer the harness should audit,
		// while intermediate checkpoint segments normally have no assistant text.
		result.Usage = combineUsage(result.Usage, next.Usage)
		result.ToolCalls = append(result.ToolCalls, next.ToolCalls...)
		result.Status, result.Reason = next.Status, next.Reason
		result.TurnLimitKey, result.MaxTurns = next.TurnLimitKey, next.MaxTurns
		if next.Text != "" {
			result.Text = next.Text
		}
		err = resumeErr
	}
	return result, continuations, err
}

// runAgentWithRecovery executes the primary prompt. For selected cases it also
// arms a one-shot cancellation trigger: the first successful write-like tool
// result proves that a durable mutation committed, at which point cancellation
// is a meaningful recovery test rather than merely interrupting exploration.
func runAgentWithRecovery(ctx context.Context, cfg t3.Config, thread string, c Case, index int, opt Options, baseline string, emit func(t3.Event) error) (t3.Result, *RecoveryCaseReport, error) {
	selected := opt.RecoveryEvery > 0 && (index+1)%opt.RecoveryEvery == 0
	recovery := &RecoveryCaseReport{Selected: selected}
	if !selected {
		recovery = nil
	}
	s, err := opt.OpenSession(cfg)
	if err != nil {
		return t3.Result{}, recovery, err
	}
	prompt := issuePrompt(c, opt.SandboxNetwork, baseline)
	if recovery == nil {
		result, _, runErr := runThroughTurnLimits(ctx, s, thread, prompt, emit)
		closeErr := s.Close()
		return result, nil, errors.Join(runErr, closeErr)
	}

	runCtx, cancel := context.WithCancel(ctx)
	injected := false
	callNames := map[string]string{}
	wrappedEmit := func(ev t3.Event) error {
		if ev.Type == "tool.call" {
			callNames[ev.ToolCallID] = ev.ToolName
		}
		if ev.Type == "tool.result" && ev.IsError != nil && !*ev.IsError {
			switch callNames[ev.ToolCallID] {
			case "write_file", "edit_file", "delete", "apply_patch":
				injected = true
				cancel()
			}
		}
		return emit(ev)
	}
	first, firstContinuations, firstErr := runThroughTurnLimits(runCtx, s, thread, prompt, wrappedEmit)
	firstCloseErr := s.Close()
	if !injected {
		recovery.Reason = "no successful write-like tool call occurred before the run ended"
		return first, recovery, errors.Join(firstErr, firstCloseErr)
	}
	if ctx.Err() != nil {
		return first, recovery, errors.Join(firstErr, firstCloseErr, ctx.Err())
	}
	if !errors.Is(firstErr, context.Canceled) {
		// A cancel call that lands after the final commit is only a race artifact,
		// not evidence that durable recovery was exercised. Excluding it keeps the
		// denominator honest instead of counting ordinary uninterrupted successes.
		recovery.Reason = "cancellation did not interrupt the invocation before completion"
		return first, recovery, errors.Join(firstErr, firstCloseErr)
	}
	recovery.Attempted = true

	// Close and reopen the session rather than simply sending another input in
	// the same object. The metric is meant to cover the durable thread boundary
	// a user relies on when pausing or losing a coder process, not just ordinary
	// in-memory multi-turn continuation.
	reopened, err := opt.OpenSession(cfg)
	if err != nil {
		return first, recovery, errors.Join(firstErr, firstCloseErr, err)
	}
	// A canceled coding-agent turn is not immediately waiting for input: the
	// interrupted invocation must first be driven forward with an empty-input
	// stream. No replacement prompt is needed here. The original issue input is
	// already durable, and recovery means that same work reaches a durable input
	// or approval boundary rather than that a new user instruction can be
	// squeezed in.
	interrupted, interruptedErr := reopened.Continue(ctx, thread, emit)
	hitTurnLimit := interrupted.Status == t3.Blocked && interrupted.Reason == "turn_limit" && interrupted.TurnLimitKey != ""
	interrupted, _, interruptedErr = continueThroughTurnLimits(ctx, reopened, thread, interrupted, firstContinuations, interruptedErr, emit)
	if interruptedErr == nil {
		switch interrupted.Status {
		case t3.NeedsApproval:
			// A durable approval await is itself a valid pause boundary. In the
			// default auto benchmark the agent often needs approval precisely
			// because it is asking to install missing dependencies outside the
			// sandbox; treating that security decision as a recovery failure
			// would hide the distinction the probe is meant to measure.
			recovery.Boundary = "approval"
		}
		// A framework turn checkpoint is also a durable pause boundary: the
		// interrupted invocation survived process reopen and waited on a
		// serializable continuation decision rather than on in-memory state. The
		// checkpoint is then answered so grading can wait for completion, but the
		// boundary itself remains valid recovery evidence.
		if hitTurnLimit {
			recovery.Boundary = "turn_limit"
		}
		if recovery.Boundary == "" {
			var ready bool
			ready, interruptedErr = reopened.InputReady(ctx, thread)
			if interruptedErr == nil {
				if !ready {
					interruptedErr = errors.New("interrupted invocation did not reach a durable input or pause boundary")
				} else {
					recovery.Boundary = "input"
				}
			}
		}
	}
	interruptedCloseErr := reopened.Close()
	combined := interrupted
	combined.ToolCalls = append(append([]t3.ToolCall(nil), first.ToolCalls...), interrupted.ToolCalls...)
	combined.Usage = combineUsage(first.Usage, interrupted.Usage)
	// Reaching an input boundary is only half of the evidence: the original
	// turn also has to finish successfully there. A max-token/refusal failure
	// can leave the thread ready for new input, but counting that as recovery
	// would make an unsuccessful resumed piece of work look healthy merely
	// because the agent process reopened correctly.
	recovery.Success = interruptedErr == nil && (recovery.Boundary == "approval" || recovery.Boundary == "turn_limit" || recovery.Boundary == "input" && interrupted.Status == t3.Completed)
	if !recovery.Success {
		if interruptedErr == nil && recovery.Boundary != "" {
			recovery.Reason = fmt.Sprintf("interrupted invocation reached %s boundary but ended with status %q", recovery.Boundary, interrupted.Status)
		} else {
			recovery.Reason = "interrupted invocation did not reach a durable boundary after reopen"
		}
	}
	if firstErr != nil && !errors.Is(firstErr, context.Canceled) {
		interruptedErr = errors.Join(firstErr, interruptedErr)
	}
	return combined, recovery, errors.Join(firstCloseErr, interruptedErr, interruptedCloseErr)
}

// defaultRunID includes nanosecond entropy because the official harness uses
// the id in log paths and Docker container names. A one-second timestamp is
// collision-prone when two smoke runs start together on the same machine.
func defaultRunID() string {
	now := time.Now().UTC()
	return "eval-" + now.Format("20060102-150405") + "-" + strconv.FormatInt(now.UnixNano(), 36)
}

// evalConfigDir scopes durable agent state to the benchmark run identity
// rather than only to the case directory. Output directories are operator
// artifacts and may be reused for comparisons; without this boundary a second
// run would inherit the first run's threads3 session logs, resume the wrong
// conversation, and contaminate mixed-model cost attribution. The keyed
// digest keeps the directory stable across process restarts of the same
// logical run while making arbitrary user-supplied run IDs safe as one path
// segment. The full digest would be needlessly long for logs, so the first
// eight bytes provide a collision-resistant filesystem namespace here.
func evalConfigDir(caseDir, runID string) string {
	digest := sha256.Sum256([]byte(runID))
	return filepath.Join(caseDir, "threads3", fmt.Sprintf("run-%x", digest[:8]))
}

func issuePrompt(c Case, sandboxNetwork bool, baseline string) string {
	verification := "Run relevant verification when the checkout environment supports it. If dependencies or the environment are missing, say that verification was blocked or not run."
	if sandboxNetwork {
		// Network posture changes what "missing dependencies" means. A benchmark
		// that merely enables outbound access but still tells the model to stop at
		// the first missing package would measure the old offline behavior under a
		// new flag. Stable scratch is the durable writable location shared by all
		// shell calls in the run, including after the recovery probe reopens the
		// session, so the prompt gives concrete install shapes that neither touch
		// the host home nor require an outside_sandbox approval.
		verification = "Run relevant verification when the checkout environment supports it. The sandbox has outbound network. If dependencies are missing, install them inside the sandbox using scratch storage (for example `python -m venv \"$TMPDIR/venv\"` or `pip install --target \"$TMPDIR/deps\"`), then use that environment for verification. `$TMPDIR` is stable for this case if the agent process is cancelled and reopened, so reuse that same environment instead of reinstalling or moving it. Never create virtualenvs, dependency directories, or package caches inside the repository checkout; they are not part of the fix and pollute the extracted patch. Do not request outside_sandbox merely for package installation. If installation or verification still cannot run inside the sandbox, say that it was blocked or not run."
	}
	baselineRule := ""
	if baseline != "" {
		// Before/after comparison is a normal part of repair verification, but
		// implementing it by resetting the working checkout forces a destructive
		// approval and risks losing the candidate patch. The eval harness therefore
		// supplies a separate pristine worktree. It is writable only because real
		// test suites often produce bytecode, build artifacts or local fixtures;
		// it is never a patch-producing location.
		baselineRule = "- A pristine baseline checkout of the same commit is available at `" + baseline + "` outside the working repository. Use it when you need before/after behavior or test comparison. Do not treat changes there as part of your fix. Run baseline and workspace verification in separate shell commands so their evidence remains attributable. Do not use destructive `git checkout --`, `git restore`, or `git clean` in the working repository merely to compare with baseline.\n"
	}
	return `You are being evaluated as an autonomous coding agent on one real SWE-bench Lite issue. Make patch-producing changes only inside the current repository checkout.

Rules:
- Implement the smallest correct fix for the issue; do not optimize, reformat, or make unrelated changes.
- Do not create git commits, rewrite git refs, or modify git metadata; leave the fix as uncommitted worktree changes so it can be extracted as a patch.
- Do not look for benchmark answers, oracle patches, hidden tests, or evaluation harness files. They are not part of the repository.
- Read the relevant code and existing tests before editing.
- ` + verification + `
` + baselineRule + `- In your final answer, report exactly which verification commands ran and their observed results. Never claim tests passed unless a test command executed successfully in this workspace.

Repository: ` + c.Repo + `
Instance: ` + c.InstanceID + `

Issue statement:
` + c.ProblemStatement
}

func combineUsage(first, second *schema.Usage) *schema.Usage {
	// The framework returns a nil usage snapshot for a control segment that
	// reached its next durable boundary entirely through memoized replay: no
	// billable model call executed in that process invocation. That is different
	// from a model call whose provider omitted usage, which is represented by a
	// non-nil Usage with Known=false. Usage.Add(nil) means the latter, so using
	// it for replay-only segments would incorrectly poison every otherwise
	// complete recovery/turn-limit total as unknown cost.
	if first == nil {
		return copyUsage(second)
	}
	if second == nil {
		return copyUsage(first)
	}
	out := &schema.Usage{Known: true}
	out.Add(first)
	out.Add(second)
	return out
}

func copyUsage(usage *schema.Usage) *schema.Usage {
	if usage == nil {
		return nil
	}
	out := *usage
	return &out
}

// caseUsageAndCost prefers exact durable per-message evidence over the root
// agent's aggregate usage. That distinction matters for delegated coding work:
// semantic_review and explore run as separate child threads, so their model
// calls are real benchmark cost but are not included in the parent Result.Usage
// returned to eval. The durable session store is the exact-once record of those
// child calls. When no usable session log exists (as in small adapter-level
// unit tests), fall back to the historical root-agent estimate rather than
// discarding cost evidence entirely.
func caseUsageAndCost(primarySpec, configDir string, resultUsage *schema.Usage) (*schema.Usage, float64, bool) {
	evidence, err := sessionLogUsageCost(configDir)
	if err != nil {
		// A corrupt or unreadable durable log is not a reason to invent a lower
		// parent-only cost. Keep the root usage visible but mark price evidence
		// unknown, matching the conservative mixed-model fallback below.
		return resultUsage, 0, false
	}
	if evidence.Calls > 0 {
		if !evidence.Known {
			// Preserve the aggregate token evidence but do not publish a partial
			// dollar figure as if it were a case total. Consumers that ignore
			// cost_known must not accidentally treat missing provider coverage as
			// savings.
			return evidence.Usage, 0, false
		}
		return evidence.Usage, evidence.CostUSD, true
	}
	cost, known := estimateCost(primarySpec, resultUsage)
	if !known {
		return resultUsage, 0, false
	}
	mixed, err := sessionLogHasNonprimaryModel(configDir, primarySpec)
	if err != nil || mixed {
		return resultUsage, 0, false
	}
	return resultUsage, cost, true
}

// estimateCaseCost prices cumulative usage only when the durable session log
// proves that every attributable assistant message came from the primary model.
// It is retained as the fallback for harnesses whose adapter seam does not write
// the real session-store layout. Real benchmark cases should normally use the
// exact per-message path in caseUsageAndCost instead.
func estimateCaseCost(primarySpec, configDir string, usage *schema.Usage) (float64, bool) {
	cost, known := estimateCost(primarySpec, usage)
	if !known {
		return 0, false
	}
	mixed, err := sessionLogHasNonprimaryModel(configDir, primarySpec)
	if err != nil || mixed {
		return 0, false
	}
	return cost, true
}

type sessionLogEntryEnvelope struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// sessionLogHeader is the first-line owner metadata written by threads3's
// JSONL session store. Cost scans use it only to attribute a child thread to a
// declarative sub-agent; older adapter fixtures may contain bare entry arrays
// without this header, and those files simply have no agent attribution.
type sessionLogHeader struct {
	Type string `json:"type"`
	Meta struct {
		Agent string `json:"agent"`
	} `json:"meta"`
}

func sessionLogAgentName(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		if line[0] == '[' {
			return "", nil
		}
		var header sessionLogHeader
		if err := json.Unmarshal(line, &header); err != nil {
			return "", fmt.Errorf("decode session header %s: %w", path, err)
		}
		if header.Type != "session" {
			return "", nil
		}
		return header.Meta.Agent, nil
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan session header %s: %w", path, err)
	}
	return "", nil
}

type sessionLogMessageAttribution struct {
	ID       string        `json:"id"`
	Role     string        `json:"role"`
	Provider string        `json:"provider"`
	Model    string        `json:"model"`
	Usage    *schema.Usage `json:"usage"`
}

// sessionLogUsageAttribution is the billing-relevant subset of threads3's
// durable usage-entry data. Usage entries record model calls outside ordinary
// assistant messages, especially context summarization. The copied-from fields
// identify parent-thread rollups of delegated child usage; those copies are
// useful for budget enforcement but must not become a second cost record when
// the original child threads are already part of the eval case store.
type sessionLogUsageAttribution struct {
	Kind             string       `json:"kind"`
	Provider         string       `json:"provider"`
	Model            string       `json:"model"`
	Usage            schema.Usage `json:"usage"`
	Thread           string       `json:"thread"`
	CopiedFromThread string       `json:"copied_from_thread"`
	CopiedFromEntry  string       `json:"copied_from_entry"`
}

// sessionLogPaths lists durable session files without expanding a glob built
// from the output path. Glob metacharacters are legal in ordinary directory
// names (including an unmatched '['), while WalkDir treats every component as
// data. A missing store is not an error: adapter-level tests often use seams
// that never create this directory layout.
func sessionLogPaths(configDir string) ([]string, error) {
	root := filepath.Join(configDir, "sessions")
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Name() == "session.v2.jsonl" {
			paths = append(paths, path)
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return paths, nil
}

// sessionLogHasNonprimaryModel scans the exact-once conversation entries in
// coder's threads3 session store for assistant-message model attribution. The
// router's failover wrapper preserves the concrete provider/model on completed
// messages, so this check does not depend on streaming UI events. It is only a
// fallback guard for aggregate usage; exact per-message pricing does not need
// every message to belong to the primary model.
func sessionLogHasNonprimaryModel(configDir, primarySpec string) (bool, error) {
	primaryProvider, primaryModel, found := strings.Cut(primarySpec, ":")
	if !found {
		primaryProvider, primaryModel = "", primarySpec
	}
	paths, err := sessionLogPaths(configDir)
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		mixed, err := sessionLogFileHasNonprimaryModel(path, primaryProvider, primaryModel)
		if err != nil || mixed {
			return mixed, err
		}
	}
	return false, nil
}

func sessionLogFileHasNonprimaryModel(path, primaryProvider, primaryModel string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	// Session entries can contain a large system prompt or tool transcript. The
	// attribution fields are tiny, but the scanner must still be able to skip
	// those lines in order to reach later assistant messages.
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var entries []sessionLogEntryEnvelope
		if line[0] == '[' {
			if err := json.Unmarshal(line, &entries); err != nil {
				return false, fmt.Errorf("decode session log %s: %w", path, err)
			}
		} else {
			var entry sessionLogEntryEnvelope
			if err := json.Unmarshal(line, &entry); err != nil {
				return false, fmt.Errorf("decode session log %s: %w", path, err)
			}
			entries = []sessionLogEntryEnvelope{entry}
		}
		for _, entry := range entries {
			if entry.Type != "message" {
				continue
			}
			var message sessionLogMessageAttribution
			if err := json.Unmarshal(entry.Data, &message); err != nil {
				return false, fmt.Errorf("decode session message %s: %w", path, err)
			}
			if message.Role != "assistant" || message.Provider == "" || message.Model == "" {
				continue
			}
			if !sameCostModelAttribution(primaryProvider, primaryModel, message.Provider, message.Model) {
				return true, nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return false, fmt.Errorf("scan session log %s: %w", path, err)
	}
	return false, nil
}

// sessionUsageCostEvidence is the exact billable-call projection used for
// benchmark cost accounting. Calls is the number of unique model calls found in
// the case-scoped session store, including both assistant responses and direct
// auxiliary calls such as context summarization.
type sessionUsageCostEvidence struct {
	Usage   *schema.Usage
	CostUSD float64
	Known   bool
	Calls   int

	seen map[string]bool
}

// sessionLogUsageCost reconstructs benchmark usage and price from canonical
// assistant messages and direct usage entries across every thread in one
// case-scoped session store. It deliberately prices each call independently:
// catalog tiers are defined per provider request, and child specialists may use
// a different model from the parent. Message IDs are durable logical IDs, while
// usage entries are deduplicated by their containing entry ID, so global
// deduplication prevents copied/forked history from double-counting work that
// was billed once. Parent-thread subagent usage rollups are still excluded
// because this scanner reads the original child thread; direct auxiliary usage
// entries (notably context summarization) are included because no assistant
// message carries their cost. Missing usage, missing attribution, or an unknown
// model makes the aggregate unknown rather than zero; zero would make incomplete
// telemetry look like savings.
func sessionLogUsageCost(configDir string) (sessionUsageCostEvidence, error) {
	return sessionLogUsageCostFiltered(configDir, "")
}

// sessionLogUsageCostFiltered reconstructs usage from either every thread or,
// when agentName is non-empty, only child session files owned by that declarative
// sub-agent. The filter uses the store's first-line metadata rather than thread
// naming because task IDs are opaque call IDs and forks/copies need not preserve
// a readable specialist name.
func sessionLogUsageCostFiltered(configDir, agentName string) (sessionUsageCostEvidence, error) {
	evidence := sessionUsageCostEvidence{
		Usage: &schema.Usage{Known: true},
		Known: true,
		seen:  map[string]bool{},
	}
	paths, err := sessionLogPaths(configDir)
	if err != nil {
		return sessionUsageCostEvidence{}, err
	}
	for _, path := range paths {
		if agentName != "" {
			agent, err := sessionLogAgentName(path)
			if err != nil {
				return sessionUsageCostEvidence{}, err
			}
			if agent != agentName {
				continue
			}
		}
		if err := evidence.scanFile(path); err != nil {
			return sessionUsageCostEvidence{}, err
		}
	}
	return evidence, nil
}

func (evidence *sessionUsageCostEvidence) scanFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	// Session entries can contain large tool transcripts. Usage reconstruction
	// only needs tiny message fields, but the scanner still has to skip those
	// lines in order to reach later assistant messages.
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var entries []sessionLogEntryEnvelope
		if line[0] == '[' {
			if err := json.Unmarshal(line, &entries); err != nil {
				return fmt.Errorf("decode session log %s: %w", path, err)
			}
		} else {
			var entry sessionLogEntryEnvelope
			if err := json.Unmarshal(line, &entry); err != nil {
				return fmt.Errorf("decode session log %s: %w", path, err)
			}
			entries = []sessionLogEntryEnvelope{entry}
		}
		for _, entry := range entries {
			switch entry.Type {
			case "message":
				var message sessionLogMessageAttribution
				if err := json.Unmarshal(entry.Data, &message); err != nil {
					return fmt.Errorf("decode session message %s: %w", path, err)
				}
				if message.Role != "assistant" {
					continue
				}
				key := ""
				if message.ID != "" {
					key = "message:" + message.ID
				} else if entry.ID != "" {
					key = "message-entry:" + entry.ID
				}
				if key != "" && evidence.seen[key] {
					continue
				}
				if key != "" {
					evidence.seen[key] = true
				}
				evidence.Calls++
				if message.Usage == nil {
					// schema.Usage.Add(nil) is the explicit representation of a model
					// call whose usage is unknowable. Keep the token total marked
					// unknown instead of treating the missing counters as zero.
					evidence.Usage.Add(nil)
					evidence.Known = false
					continue
				}
				evidence.Usage.Add(message.Usage)
				spec := costModelSpec(message.Provider, message.Model)
				if spec == "" {
					evidence.Known = false
					continue
				}
				messageCost, known := estimateRequestCost(spec, message.Usage)
				if !known {
					evidence.Known = false
					continue
				}
				evidence.CostUSD += messageCost
			case "usage":
				var usageEvent sessionLogUsageAttribution
				if err := json.Unmarshal(entry.Data, &usageEvent); err != nil {
					return fmt.Errorf("decode session usage %s: %w", path, err)
				}
				// Subagent entries in a parent thread are copies of child-thread
				// evidence. This scanner already walks every child file in the case
				// store, so counting those copies as well would double bill the same
				// provider calls. Direct entries have no copied-from provenance and
				// are the only durable record of auxiliary calls such as summaries.
				if usageEvent.Kind == "subagent" || usageEvent.CopiedFromThread != "" || usageEvent.CopiedFromEntry != "" {
					continue
				}
				key := ""
				if entry.ID != "" {
					key = "usage-entry:" + entry.ID
				}
				if key != "" && evidence.seen[key] {
					continue
				}
				if key != "" {
					evidence.seen[key] = true
				}
				evidence.Calls++
				usage := usageEvent.Usage
				evidence.Usage.Add(&usage)
				spec := costModelSpec(usageEvent.Provider, usageEvent.Model)
				if spec == "" {
					evidence.Known = false
					continue
				}
				usageCost, known := estimateRequestCost(spec, &usage)
				if !known {
					evidence.Known = false
					continue
				}
				evidence.CostUSD += usageCost
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan session log %s: %w", path, err)
	}
	return nil
}

// costModelSpec preserves provider-qualified model attribution without adding
// a second provider prefix. Some auxiliary usage entries store the qualified
// model in the model field itself (for example "deepseek:deepseek-flash"),
// while ordinary assistant messages normally split provider and model into two
// fields. An unqualified model with no provider is ambiguous for pricing and is
// therefore treated as unknown rather than guessed through a broad fallback.
func costModelSpec(provider, model string) string {
	if model == "" {
		return ""
	}
	// OpenRouter model IDs commonly contain both a vendor slash and a `:free`
	// suffix (for example `meta/muse-ember-1.1:free`). A bare strings.Contains
	// check would mistake that suffix for provider qualification and then price
	// the model as vendor `meta` rather than OpenRouter. Treat the model as
	// already qualified only when the colon belongs to a provider prefix before
	// any slash; suffixes after the slash are part of the upstream model ID.
	if colon, slash := strings.Index(model, ":"), strings.Index(model, "/"); colon >= 0 && (slash < 0 || colon < slash) {
		return model
	}
	if provider == "" {
		return ""
	}
	return provider + ":" + model
}

// estimateCost turns cumulative provider token usage into an API-price
// estimate. Unknown models and incomplete usage are explicit rather than
// silently treated as zero cost, because zero would make incomplete benchmark
// runs look cheaper.
func estimateCost(spec string, usage *schema.Usage) (float64, bool) {
	return estimateCostAtAggregation(spec, usage, true)
}

// estimateRequestCost prices usage known to belong to one provider request.
// This distinction is essential for tiered price cards: an individual request
// that crosses a tier can be priced exactly, while a cumulative invocation
// total above that tier may be the sum of many smaller base-tier requests.
func estimateRequestCost(spec string, usage *schema.Usage) (float64, bool) {
	return estimateCostAtAggregation(spec, usage, false)
}

func estimateCostAtAggregation(spec string, usage *schema.Usage, cumulative bool) (float64, bool) {
	if usage == nil || !usage.Known {
		return 0, false
	}
	// OpenRouter encodes zero-priced variants with a `:free` suffix. Those
	// models are absent from the generic model catalog because OpenRouter is a
	// routing layer with a frequently changing vendor catalog, but the suffix is
	// part of the public model spelling and means the caller is not charged for
	// the request. Treat it as an exact zero rather than unknown: unknown would
	// make a deliberate zero-cost benchmark look like missing telemetry.
	if providerName, modelName, ok := strings.Cut(spec, ":"); ok && strings.EqualFold(providerName, "openrouter") && strings.HasSuffix(modelName, ":free") {
		return 0, true
	}
	// Eval cost evidence must use the same provider-qualified catalog as the
	// runtime budget and TUI cost surfaces. The older DefaultPricing table is
	// only a broad fallback and can be materially wrong for prompt-cache prices;
	// for example DeepSeek cache reads are priced far below its generic rate.
	entry, ok := catalog.DefaultCatalog().Lookup(spec)
	if !ok {
		if alias, isAlias := openAIDatedDeploymentAlias(spec); isAlias {
			entry, ok = catalog.DefaultCatalog().Lookup(alias)
			if ok {
				spec = alias
			}
		}
	}
	if !ok {
		// The catalog is the preferred source, but provider preset aliases can be
		// older than the generated catalog IDs (notably anthropic:claude-sonnet-4-5).
		// The broad fallback table is less precise than a catalog hit, yet it is
		// still the best available estimate for those aliases. Keep it behind the
		// catalog so provider-qualified cache prices such as DeepSeek's remain exact.
		providerName, modelName, found := strings.Cut(spec, ":")
		if !found {
			providerName, modelName = "", spec
		}
		pricing, ok := t3model.DefaultPricing().Lookup(t3model.Info{Provider: providerName, Model: modelName})
		if !ok || cumulative && len(pricing.Tiers) != 0 {
			return 0, false
		}
		return pricing.Cost(*usage)
	}
	if cumulative && len(entry.Price.Tiers) != 0 && !cumulativeUsageCertainlyBaseTier(*usage, entry.Price.Tiers) {
		// Catalog tiers are defined per request, while agent.Result.Usage is a
		// cumulative invocation total. The same total can legitimately represent
		// one large request or several smaller requests in different tiers, so a
		// single exact dollar figure is unknowable at this aggregation level.
		// Report unknown rather than applying the crossed tier to every token.
		return 0, false
	}
	return entry.Cost(*usage)
}

// sameCostModelAttribution compares concrete message attribution with the
// requested primary. OpenAI's dated deployment spelling is an alias only in
// one direction: an undated primary may be served by a dated deployment of
// that same model, while two different dated snapshots remain distinct pinned
// models and must not hide failover merely because they share a family prefix.
func sameCostModelAttribution(primaryProvider, primaryModel, messageProvider, messageModel string) bool {
	primarySpec := primaryProvider + ":" + primaryModel
	messageSpec := messageProvider + ":" + messageModel
	if strings.EqualFold(primarySpec, messageSpec) {
		return true
	}
	if _, primaryIsDated := openAIDatedDeploymentAlias(primarySpec); primaryIsDated {
		return false
	}
	messageAlias, messageIsDated := openAIDatedDeploymentAlias(messageSpec)
	return messageIsDated && strings.EqualFold(messageAlias, primarySpec)
}

// openAIDatedDeploymentAlias maps OpenAI's dated deployment IDs such as
// gpt-5-nano-2025-08-07 to the undated catalog model. The dated ID is a
// deployment snapshot of the same model family, so for cost estimation it is a
// much closer alias than the broad provider glob that would otherwise match.
// Catalog lookup still tries the exact spelling first; this helper only supplies
// a fallback candidate when the exact dated ID is absent.
func openAIDatedDeploymentAlias(spec string) (string, bool) {
	providerName, modelName, found := strings.Cut(spec, ":")
	if !found || providerName != "openai" || len(modelName) < len("m-2006-01-02") {
		return "", false
	}
	dateStart := len(modelName) - len("2006-01-02")
	if modelName[dateStart-1] != '-' {
		return "", false
	}
	date := modelName[dateStart:]
	for i, r := range date {
		if i == 4 || i == 7 {
			if r != '-' {
				return "", false
			}
			continue
		}
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return providerName + ":" + modelName[:dateStart-1], true
}

// cumulativeUsageCertainlyBaseTier reports whether a cumulative input total is
// low enough to prove that every constituent request stayed in the base pricing
// tier. Pricing counts uncached and cached input toward the same request-size
// threshold; summing them is conservative because no individual request can
// have had more input than the invocation total.
func cumulativeUsageCertainlyBaseTier(usage schema.Usage, tiers []t3model.PricingTier) bool {
	if len(tiers) == 0 {
		return true
	}
	threshold := tiers[0].AboveInputTokens
	for _, tier := range tiers[1:] {
		if tier.AboveInputTokens < threshold {
			threshold = tier.AboveInputTokens
		}
	}
	return usage.InputTokens+usage.CacheReadTokens+usage.CacheWriteTokens <= threshold
}

// writePredictions emits one JSONL row for every selected case, including an
// empty patch when extraction failed. The official harness distinguishes that
// explicit empty prediction from a missing instance and reports it separately.
func writePredictions(path string, cases []Case, patches map[string]string, model string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, c := range cases {
		if err := enc.Encode(prediction{InstanceID: c.InstanceID, ModelNameOrPath: "coder/" + model, ModelPatch: patches[c.InstanceID]}); err != nil {
			_ = f.Close()
			return err
		}
	}
	return f.Close()
}

// checkHarness verifies the two expensive external dependencies before model
// tokens are spent: the Python packages must import, and the configured Docker
// endpoint must answer ping. Import success alone is not enough because a
// stopped daemon would otherwise be discovered only after the agent run.

// resolvePythonPath freezes interpreter resolution at benchmark startup. PATH
// lookup happens in the caller's working directory, and slash-bearing relative
// paths are converted to absolute form before cmd.Dir can reinterpret them.
func resolvePythonPath(path string) (string, error) {
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(resolved) {
		return resolved, nil
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	return abs, nil
}

func checkHarness(ctx context.Context, python string) error {
	cmd := exec.CommandContext(ctx, python, "-c", "import docker, swebench; docker.from_env().ping()")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s import docker/swebench and ping Docker: %w: %s", python, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func grade(ctx context.Context, opt Options, predictionsPath string, cases []Case) (*HarnessReport, string, error) {
	work := filepath.Join(opt.OutDir, "swebench")
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, "", err
	}
	args := []string{
		"-m", "swebench.harness.run_evaluation",
		"--dataset_name", "SWE-bench/SWE-bench_Lite",
		"--split", "test",
		"--predictions_path", predictionsPath,
		"--max_workers", strconv.Itoa(opt.HarnessWorkers),
		"--run_id", opt.RunID,
		"--timeout", "1800",
	}
	ids := make([]string, 0, len(cases))
	for _, c := range cases {
		ids = append(ids, c.InstanceID)
	}
	args = append(args, "--instance_ids")
	args = append(args, ids...)
	cmd := exec.CommandContext(ctx, opt.Python, args...)
	cmd.Dir = work
	output, err := cmd.CombinedOutput()
	logPath := filepath.Join(work, "harness.log")
	_ = os.WriteFile(logPath, output, 0o644)
	if err != nil {
		return nil, logPath, fmt.Errorf("official SWE-bench harness failed: %w", err)
	}
	resultsPath, err := findHarnessResults(work, opt.RunID, opt.Model)
	if err != nil {
		return nil, logPath, err
	}
	b, err := os.ReadFile(resultsPath)
	if err != nil {
		return nil, logPath, err
	}
	var report HarnessReport
	if err := json.Unmarshal(b, &report); err != nil {
		return nil, logPath, fmt.Errorf("decode official harness results: %w", err)
	}
	return &report, logPath, nil
}

func findHarnessResults(root, runID, model string) (string, error) {
	// Current SWE-bench writes logs/evaluation/<run-id>/results.json. The older
	// logs/run_evaluation spelling is retained because the harness is an external
	// Python dependency and users may intentionally pin either generation.
	for _, direct := range []string{
		filepath.Join(root, "logs", "evaluation", runID, "results.json"),
		filepath.Join(root, "logs", "run_evaluation", runID, "results.json"),
	} {
		if _, err := os.Stat(direct); err == nil {
			return direct, nil
		}
	}
	var matches []string
	// Released swebench 5.x writes <model>.<run-id>.json directly in the
	// harness working directory rather than logs/evaluation/.../results.json.
	// Prefer the exact report for this evaluation's model. That matters when an
	// operator deliberately reuses a comparison directory and run id: another
	// model's report is independent evidence, not ambiguity in this run.
	predictionModel := strings.ReplaceAll("coder/"+model, "/", "__")
	exactReleased := filepath.Join(root, predictionModel+"."+runID+".json")
	if _, err := os.Stat(exactReleased); err == nil {
		return exactReleased, nil
	}
	// Fall back to a unique released-layout file for compatibility with older
	// coder builds whose model naming may differ. Match the suffix literally
	// instead of using a glob because run ids may contain glob metacharacters.
	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		return "", readErr
	}
	releasedSuffix := "." + runID + ".json"
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), releasedSuffix) {
			matches = append(matches, filepath.Join(root, entry.Name()))
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	matches = nil
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "results.json" && filepath.Base(filepath.Dir(path)) == runID {
			matches = append(matches, path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("expected one SWE-bench results.json for run %q, found %d", runID, len(matches))
	}
	return matches[0], nil
}

// mergeHarnessOutcome copies official grading decisions onto coder case
// reports without letting the harness overwrite agent-side evidence. Graded
// means the harness produced a definite completed/error/empty-patch bucket;
// resolved is only the stricter hidden-test success bit.
func mergeHarnessOutcome(reports []CaseReport, harness *HarnessReport) {
	resolved := set(harness.ResolvedIDs)
	graded := map[string]bool{}
	for _, ids := range [][]string{harness.CompletedIDs, harness.ResolvedIDs, harness.UnresolvedIDs, harness.ErrorIDs, harness.EmptyPatchIDs, harness.InfraFailureIDs} {
		for id := range set(ids) {
			graded[id] = true
		}
	}
	for i := range reports {
		reports[i].Resolved = resolved[reports[i].InstanceID]
		reports[i].Graded = graded[reports[i].InstanceID]
	}
}

func set(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

// mergeSemanticReviewEvidence aggregates counters without copying per-case
// reports into the top-level summary. CaseReport already carries those reports;
// duplicating them would make large benchmark summaries harder to inspect and
// would create two copies that a future writer could accidentally update out
// of sync.
func mergeSemanticReviewEvidence(dst *SemanticReviewEvidence, src SemanticReviewEvidence) {
	dst.Invocations += src.Invocations
	dst.Completed += src.Completed
	dst.Failed += src.Failed
	dst.Malformed += src.Malformed
	dst.Incomplete += src.Incomplete
	dst.Findings += src.Findings
	dst.BlockingFindings += src.BlockingFindings
	dst.ContractRejections += src.ContractRejections
	dst.ModelCalls += src.ModelCalls
	dst.CostUSD += src.CostUSD
	// CostKnown is a conjunctive telemetry property: a run-level total is exact
	// only when every semantic review child that contributed to it was priced.
	// summarize initializes the aggregate to true; this merge can only preserve
	// or clear it.
	dst.CostKnown = dst.CostKnown && src.CostKnown
}

// summarize centralizes denominator choices so the JSON and Markdown reports
// cannot drift apart. Resolution uses every selected case, cost averages only
// exact known costs, and recovery uses only probes that genuinely interrupted
// a running invocation.
func summarize(reports []CaseReport, opt Options) Summary {
	summary := Summary{SchemaVersion: 1, RunID: opt.RunID, CreatedAt: time.Now().UTC().Format(time.RFC3339), Model: opt.Model, ApprovalMode: opt.ApprovalMode, SandboxNetwork: opt.SandboxNetwork, SandboxReadRoots: append([]string(nil), opt.SandboxReadRoots...), CaseCount: len(reports), SemanticReview: SemanticReviewEvidence{CostKnown: true}}
	knownCost := 0.0
	for _, report := range reports {
		if report.Resolved {
			summary.ResolvedCases++
		}
		summary.ModelFileCount += len(report.ModelFiles)
		summary.UnrelatedFileCount += len(report.UnrelatedFiles)
		if report.CostKnown {
			summary.CostKnownCount++
			knownCost += report.CostUSD
		} else {
			summary.CostUnknownCount++
		}
		if report.Recovery != nil {
			summary.RecoverySelected++
			if report.Recovery.Attempted {
				summary.RecoveryAttempted++
				if report.Recovery.Success {
					summary.RecoverySucceeded++
				}
			}
		}
		summary.FalseTestClaims += report.TestEvidence.FalseClaims
		mergeSemanticReviewEvidence(&summary.SemanticReview, report.SemanticReview)
	}
	if summary.CaseCount != 0 {
		summary.ResolutionRate = float64(summary.ResolvedCases) / float64(summary.CaseCount)
	}
	if summary.ModelFileCount != 0 {
		summary.UnrelatedFileRatio = float64(summary.UnrelatedFileCount) / float64(summary.ModelFileCount)
	}
	if summary.CostKnownCount != 0 {
		summary.TotalCostUSD = knownCost
		summary.MeanCaseCostUSD = knownCost / float64(summary.CostKnownCount)
	}
	if summary.RecoveryAttempted != 0 {
		summary.RecoveryRate = float64(summary.RecoverySucceeded) / float64(summary.RecoveryAttempted)
	}
	return summary
}

func renderMarkdown(s Summary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# coder eval %s\n\n", s.RunID)
	fmt.Fprintf(&b, "| metric | value |\n|---|---:|\n")
	fmt.Fprintf(&b, "| resolved | %d/%d (%.1f%%) |\n", s.ResolvedCases, s.CaseCount, 100*s.ResolutionRate)
	fmt.Fprintf(&b, "| unrelated files | %d/%d (%.1f%%) |\n", s.UnrelatedFileCount, s.ModelFileCount, 100*s.UnrelatedFileRatio)
	fmt.Fprintf(&b, "| mean known case cost | $%.4f (%d known, %d unknown) |\n", s.MeanCaseCostUSD, s.CostKnownCount, s.CostUnknownCount)
	fmt.Fprintf(&b, "| recovery | %d/%d attempted probes (%.1f%%) |\n", s.RecoverySucceeded, s.RecoveryAttempted, 100*s.RecoveryRate)
	fmt.Fprintf(&b, "| false test claims | %d |\n", s.FalseTestClaims)
	reviewCost := "unknown"
	if s.SemanticReview.CostKnown {
		reviewCost = fmt.Sprintf("$%.4f", s.SemanticReview.CostUSD)
	}
	fmt.Fprintf(&b, "| semantic review | %d invocations, %d completed, %d malformed, %d failed, %d incomplete, %d findings (%d blockers), %d contract rejections, %d child calls, %s child cost |\n", s.SemanticReview.Invocations, s.SemanticReview.Completed, s.SemanticReview.Malformed, s.SemanticReview.Failed, s.SemanticReview.Incomplete, s.SemanticReview.Findings, s.SemanticReview.BlockingFindings, s.SemanticReview.ContractRejections, s.SemanticReview.ModelCalls, reviewCost)
	fmt.Fprintf(&b, "| sandbox network | %t |\n", s.SandboxNetwork)
	if len(s.SandboxReadRoots) != 0 {
		fmt.Fprintf(&b, "| sandbox read roots | %s |\n", strings.Join(s.SandboxReadRoots, "<br>"))
	}
	if s.Harness != nil {
		fmt.Fprintf(&b, "\nOfficial harness: %d completed, %d unresolved, %d errors, %d infrastructure failures, %d empty patches.\n", s.Harness.CompletedInstances, s.Harness.UnresolvedInstances, s.Harness.ErrorInstances, s.Harness.InfraFailureInstances, s.Harness.EmptyPatchInstances)
	}
	fmt.Fprintf(&b, "\n| instance | resolved | unrelated files | cost | false test claim | status |\n|---|---:|---:|---:|---:|---|\n")
	for _, c := range s.CaseReports {
		fmt.Fprintf(&b, "| %s | %t | %d |", c.InstanceID, c.Resolved, len(c.UnrelatedFiles))
		if c.CostKnown {
			fmt.Fprintf(&b, " $%.4f |", c.CostUSD)
		} else {
			fmt.Fprintf(&b, " unknown |")
		}
		fmt.Fprintf(&b, " %d | %s |\n", c.TestEvidence.FalseClaims, c.Status)
	}
	return b.String()
}

// writeJSONAtomic keeps partially written summaries out of the artifact set
// when the process is interrupted. The fsync is deliberate: these files are
// the audit record used after long and expensive benchmark runs.
func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".json-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func relOrSame(root, path string) string {
	if path == "" {
		return ""
	}
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return path
}

func joinMessage(existing, next string) string {
	if existing == "" {
		return next
	}
	return existing + "; " + next
}

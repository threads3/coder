package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/threads3/coder/internal/pagecheck"
	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/integrations/model/provider"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/model/router"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/sandbox"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/tool"
	"github.com/threads3/threads3/x/code"
	"github.com/threads3/threads3/x/code/tui"
)

// Budget is coder's serializable form of the framework's per-run budget.
// Every zero field means unlimited. Duration is stored as time.Duration (and
// therefore as nanoseconds in task JSON) so no precision is lost while the
// value moves between the CLI, durable task record and resumed process.
type Budget struct {
	MaxTurns        int           `json:"max_turns,omitempty"`
	MaxInputTokens  int           `json:"max_input_tokens,omitempty"`
	MaxOutputTokens int           `json:"max_output_tokens,omitempty"`
	MaxDuration     time.Duration `json:"max_duration_ns,omitempty"`
	MaxCostUSD      float64       `json:"max_cost_usd,omitempty"`
}

// validate rejects values that would make a budget silently meaningless. In
// particular NaN is not a valid cost cap because every comparison involving it
// is false, and infinities are not useful caps even though Go's flag parser can
// spell them. Accepting either would look like an enabled cap while never
// enforcing anything.
func (b Budget) validate() error {
	if b.MaxTurns < 0 || b.MaxInputTokens < 0 || b.MaxOutputTokens < 0 || b.MaxDuration < 0 {
		return fmt.Errorf("budget limits must be non-negative")
	}
	if b.MaxCostUSD < 0 || math.IsNaN(b.MaxCostUSD) || math.IsInf(b.MaxCostUSD, 0) {
		return fmt.Errorf("budget cost limit must be a non-negative number")
	}
	return nil
}

// framework converts the product setting to deep.BudgetConfig. The boolean is
// false when every limit is zero, letting the adapter omit the middleware
// entirely instead of installing a no-op wrapper in every model call chain.
func (b Budget) framework() (deep.BudgetConfig, bool) {
	cfg := deep.BudgetConfig{
		MaxTurns:        b.MaxTurns,
		MaxInputTokens:  b.MaxInputTokens,
		MaxOutputTokens: b.MaxOutputTokens,
		MaxDuration:     b.MaxDuration,
		MaxCostUSD:      b.MaxCostUSD,
	}
	return cfg, cfg != (deep.BudgetConfig{})
}

type Config struct {
	memory agent.Middleware
	// Team requires restricted reads for every command, even after approval.
	Team bool
	// EmptyWorkspace is launch provenance. The workspace may now contain files.
	EmptyWorkspace                                        bool
	Workdir, ConfigDir, Model, ApprovalMode, GitCommonDir string
	// StableScratchKey opts this session into the framework's host-managed
	// scratch lifecycle. Empty keeps the safer default: every constructed agent
	// receives an ephemeral TMPDIR child that disappears on final Close. A
	// non-empty key instead keeps rebuildable dependency caches and scratch
	// build products available when the same task is reopened after cancellation,
	// approval, or process restart. The key is scoped by the project and config
	// directory in x/code; callers remain responsible for serializing executions
	// that share it (or deliberately limiting it to rebuildable shared cache
	// state) and for removing the cache when the owning task is deleted.
	StableScratchKey string
	// AgentName is the durable service identity written to newly created
	// top-level threads. Ordinary CLI sessions keep the empty default "coder";
	// task-backed configs use the task ID so a thread started by the CLI can
	// later be run by the service agent registered under the same workspace
	// identity. This is not a display label: x/serve uses the metadata to keep
	// one thread attached to one workspace agent.
	AgentName string
	// Budget applies to each top-level run. The framework's parent-thread
	// accounting includes usage rolled up from synchronous sub-agent results,
	// so delegation cannot bypass the configured turn, token, duration or cost
	// caps. Budget is intentionally not installed inside each child as a second
	// independent budget: the product semantics are one cap for the user's run.
	Budget Budget
	// FallbackModels are provider:model candidates tried in order after a
	// fallbackable primary-model failure, before any stream output is emitted.
	// They are composed into the concrete model object rather than installed as
	// middleware: model-level failover preserves backup streaming deltas, and
	// declarative sub-agents inheriting the main model receive the same chain.
	FallbackModels []string
	// SandboxNetwork allows sandboxed shell commands to use outbound network.
	// The framework couples that capability with read-restricted subprocess
	// filesystems and scrubs secret-looking inherited environment variables, so
	// enabling it is suitable for controlled dependency installation without
	// handing the model coder's model credentials or broad host reads.
	// SandboxReadRoots grants narrow additional read-only toolchain/data roots
	// that the restricted profile would otherwise hide (for example a pyenv
	// installation outside the workspace). Keep both fields part of the durable
	// eval configuration rather than ambient process state: two benchmark runs
	// with different network posture must be distinguishable and reproducible.
	SandboxNetwork   bool
	SandboxReadRoots []string
	// SandboxWritableRoots grants narrow additional writable roots outside the
	// workspace. Evaluation uses this for a disposable pristine baseline
	// checkout: the model may run tests there and let those tests produce build
	// artifacts, but must never need to reset the real workspace destructively
	// just to compare behavior. Keep this list narrow because workspace-write
	// sandbox mode otherwise confines subprocess mutations to the workspace
	// and per-agent scratch.
	SandboxWritableRoots []string
	// SafetyShadowRoots are additional absolute roots that contain a copy of
	// the workspace tree and are reachable by shell commands. File tools remain
	// confined to the real workspace, so these roots do not need framework
	// filesystem permissions; they exist specifically so shell sandbox enforcement
	// can mirror workspace-relative file rules and credential hiding onto the
	// copy. Evaluation uses this for its pristine baseline checkout. Without the
	// mirror, a policy denying secrets/** in the patch workspace would still let
	// a shell read the same file from the baseline copy.
	SafetyShadowRoots []string
	// Policy is the exact merged safety-policy snapshot for this task. It is
	// raw JSON because durable task records must round-trip the launch-time
	// policy without coupling internal/workspace to framework types.
	Policy json.RawMessage
	// SessionStore is an explicitly opened shared durable thread store. Service
	// workers inject one process-wide store here so REST projections, approvals
	// and the coding agent execution writes all use the same log backend. The
	// store remains owned by the service, not by an individual agent or session.
	SessionStore log.Store
	// SessionStorePath is the SQLite database used by standalone CLI processes
	// for tasks recorded with the shared-service backend. It is a path rather
	// than a store object because resume/revise commands reconstruct the adapter
	// in a new process. Empty keeps the legacy per-project JSONL backend for
	// task records created before service support.
	SessionStorePath string
	// SessionStoreConfig is the network-SQL equivalent of SessionStorePath.
	// The pointer keeps the zero Config on the legacy JSONL path; cmd/coder
	// populates it from the protected service-store.json only for tasks marked
	// shared-sql. The DSN is process-local configuration and must never be
	// copied into workspace.json, events or error text.
	SessionStoreConfig *ServiceStoreConfig
	// ExpectedServiceStoreFingerprint is an in-memory consistency token used
	// only when the service injects its already-open store. It lets long-lived
	// service/worker processes reject a reloaded configuration that now points
	// at a different database instead of silently splitting thread history
	// across old and new backends. The value is a hash, is never persisted in
	// workspace.json, and must not be logged because the input DSN is secret.
	ExpectedServiceStoreFingerprint string
	OnThreadChange                  func(string) error
	OnApprovalModeChange            func(string) error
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

// SemanticReviewSubagent is the stable task type the product workflow uses
// for its final read-only semantic patch review. Eval evidence keys off this
// name, so keeping it in the adapter prevents the prompt registration and the
// benchmark measurement from drifting apart.
const SemanticReviewSubagent = "semantic_review"

// ToolCall is one committed tool invocation reconstructed from the durable
// conversation. Input and output remain available because evaluation evidence
// often depends on details that are not present in the compact JSONL events,
// such as the exact shell command and its numeric exit status.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
	// EffectiveInput is the post-approval input that reached the tool execution
	// boundary. It is empty for ordinary unedited calls and for threads written
	// before threads3 recorded execution provenance; evidence consumers then use
	// Input as the best available legacy spelling.
	EffectiveInput json.RawMessage `json:"effective_input,omitempty"`
	// ResultSource is the synthetic-source marker on the durable tool_result.
	// A non-empty value means middleware produced the result without running the
	// tool (for example an operator respond decision), so it is not execution
	// evidence even when its text looks like shell output.
	ResultSource string `json:"result_source,omitempty"`
	IsError      bool   `json:"is_error"`
	OutputText   string `json:"output_text,omitempty"`
	SubtaskID    string `json:"subtask_id,omitempty"`
	Agent        string `json:"agent,omitempty"`
}

type Result struct {
	// Audit only. A withheld final test claim must never appear as an
	// operator-facing answer or disappear from publication checks.
	WithheldTestClaim bool `json:"-"`
	Status            Status
	Text              string
	Reason            string
	// TurnLimitKey and MaxTurns describe the framework's durable continuation
	// checkpoint when Reason is "turn_limit". They are internal adapter metadata
	// rather than approval requests: the answer is a boolean resume decision,
	// not a deep.Decision for a tool call.
	TurnLimitKey string
	MaxTurns     int
	// Usage is the provider-reported consumption of this invocation. It is
	// copied from the durable agent result rather than reconstructed from
	// streaming events, so memoized replay does not charge tokens twice.
	Usage *schema.Usage
	// ToolCalls is the ordered committed tool trajectory observed while the
	// invocation streamed. The eval harness uses it as evidence that a command
	// really ran; final assistant text alone is never trusted as proof.
	ToolCalls []ToolCall
}

type Session interface {
	Run(ctx context.Context, thread, prompt string, emit func(Event) error) (Result, error)
	// Continue resumes an interrupted invocation without adding user input. It
	// is the adapter form of the framework's empty-input stream used after a
	// cancellation or crash; callers must not use it as a substitute for Run.
	Continue(ctx context.Context, thread string, emit func(Event) error) (Result, error)
	// InputReady reports whether the durable thread is at an input boundary. It
	// is separate from Continue because reaching completion and reaching the
	// persistent input await are distinct states in the framework.
	InputReady(ctx context.Context, thread string) (bool, error)
	Resume(ctx context.Context, thread, answers string, emit func(Event) error) (Result, error)
	Interactive(ctx context.Context, thread string) error
	Close() error
}

type session struct {
	a          *code.Agent
	cfg        Config
	model      string
	mode       code.ApprovalMode
	closeStore func() error
}

// CanonicalApprovalMode returns the durable spelling for a mode accepted by
// x/code's intentionally case-insensitive CLI parser. The parser treats plan,
// ask, auto and yolo case-insensitively, while coder's compare-and-swap record
// transitions are exact bytes; every boundary that accepts operator input must
// therefore store this canonical form instead of preserving a cosmetic capital
// letter as a permanently conflicting policy value.
func CanonicalApprovalMode(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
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

// ValidateBudget reports whether b can be enforced honestly. It is exported
// inside the module so CLI parsing can reject a bad cap before creating a
// task worktree rather than only after the session adapter opens.
func ValidateBudget(b Budget) error { return b.validate() }

// Open preserves the original convenience constructor for embedders that do
// not have a startup context. Production CLI commands use OpenContext so a
// user cancellation or command deadline also reaches network service-store
// schema initialization instead of only later agent execution.
func Open(cfg Config) (Session, error) {
	return OpenContext(context.Background(), cfg)
}

// OpenContext constructs a session while honoring ctx through backend-specific
// store initialization. The context is used only for construction; the returned
// session's runs still receive their own caller contexts.
func OpenContext(ctx context.Context, cfg Config) (Session, error) {
	mode, err := code.ParseApprovalMode(cfg.ApprovalMode)
	if err != nil {
		return nil, err
	}
	if err := ValidateBudget(cfg.Budget); err != nil {
		return nil, err
	}
	// Sessions rebuild agents when the interactive user changes the primary
	// model. Copy caller-owned slices once so later mutation of the original
	// CLI/eval configuration cannot retroactively change a running session.
	cfg.FallbackModels = append([]string(nil), cfg.FallbackModels...)
	cfg.SandboxReadRoots = append([]string(nil), cfg.SandboxReadRoots...)
	cfg.SandboxWritableRoots = append([]string(nil), cfg.SandboxWritableRoots...)
	cfg.SafetyShadowRoots = append([]string(nil), cfg.SafetyShadowRoots...)
	for _, root := range cfg.SafetyShadowRoots {
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("safety shadow root %q must be absolute", root)
		}
	}
	store, closeStore, err := configuredThreadStore(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if store != nil {
		cfg.SessionStore = store
	}
	s := &session{cfg: cfg, mode: mode, closeStore: closeStore}
	if _, err := s.rebuild(cfg.Model); err != nil {
		if closeStore != nil {
			_ = closeStore()
		}
		return nil, err
	}
	return s, nil
}

func (s *session) rebuild(spec string) (*code.Agent, error) {
	return s.rebuildWithMode(spec, s.mode)
}

func (s *session) rebuildWithMode(spec string, mode code.ApprovalMode) (*code.Agent, error) {
	a, err := buildCodingAgent(s.cfg, spec, mode)
	if err != nil {
		return nil, err
	}
	if mode != s.mode && s.cfg.OnApprovalModeChange != nil {
		if err := s.cfg.OnApprovalModeChange(string(mode)); err != nil {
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

// buildCodingAgent constructs the workspace-bound coding agent without
// installing it in an interactive session. The service worker path uses the
// same construction so shell policy, fallback models, read-only delegation and
// budget middleware cannot diverge between CLI and REST execution.
func buildCodingAgent(cfg Config, spec string, mode code.ApprovalMode, extra ...agent.Middleware) (*code.Agent, error) {
	// Operator model configuration (models.json below the protected sessions
	// subtree) fills credential gaps the real environment does not provide;
	// environment variables still win when both exist.
	m, err := openModel(cfg, spec)
	if err != nil {
		return nil, err
	}
	var middleware []agent.Middleware
	for _, mw := range extra {
		if mw != nil {
			middleware = append(middleware, mw)
		}
	}
	// The delegation contract is product workflow, but it must be more than
	// prompt text: benchmark evidence showed otherwise capable models delegating
	// with no diff and then retrying with a model-invented schema. Keep this as
	// ordinary middleware so CLI, service workers and recovered durable runs all
	// enforce the same boundary.
	middleware = append(middleware, semanticReviewDelegationMiddleware(), approvalContext(), tablePreview())
	if budget, enabled := cfg.Budget.framework(); enabled {
		middleware = append(middleware, deep.Budget(budget), budgetGuidance(cfg.Budget))
	}
	if len(cfg.FallbackModels) != 0 {
		chain := make([]model.Model, 0, len(cfg.FallbackModels)+1)
		chain = append(chain, m)
		for _, spec := range cfg.FallbackModels {
			fallbackModel, err := openModel(cfg, spec)
			if err != nil {
				return nil, fmt.Errorf("open fallback model %q: %w", spec, err)
			}
			chain = append(chain, fallbackModel)
		}
		// router.Failover is deliberately a model wrapper, not deep.ModelFallback
		// middleware. The wrapper sits inside the context pipeline, so every
		// candidate receives the already fitted request, and its stream republishes
		// backup deltas through the agent's ordinary model stream path. Middleware
		// failover can only return a collected message after the fact, which loses
		// terminal streaming and retries with the pre-fit conversation.
		m = router.Failover(chain...)
	}
	// deep keeps apply_patch opt-in for embedders. coder enables it as its
	// multi-file edit tool; the pinned threads3 version executes those patches
	// with snapshot-based rollback when a backend operation fails.
	fileTools := append(append([]string(nil), deep.FileTools...), deep.ToolApplyPatch)
	safetyPolicy, err := loadSafetyPolicy(cfg.Policy)
	if err != nil {
		return nil, err
	}
	toolRules, err := toolPolicyRules(safetyPolicy)
	if err != nil {
		return nil, err
	}
	// A denied task tool must not advertise specialists or ask the model to
	// generate a review payload that the policy will never let it use.
	// An ask rule still permits delegation after an operator decision.
	toolPolicy := policy.Config{Mode: policy.ModeSuggest, Rules: toolRules}
	task := tool.Spec{Name: "task", Effect: tool.EffectReadOnly}
	delegate := policy.Evaluate(toolPolicy, task, nil, policy.Env{}) != policy.DecisionDeny
	deepOptions := []deep.Option{deep.WithFileTools(fileTools...)}
	// A plan, a real observation, and a separate comparison require at
	// least three tool-bearing calls. Leave smaller runs to their task.
	acceptanceEnabled := mode != code.ModePlan && (cfg.Budget.MaxTurns == 0 || cfg.Budget.MaxTurns >= 3)
	for _, toolName := range []string{planAcceptance, checkAcceptance} {
		if policy.Evaluate(toolPolicy, tool.Spec{Name: toolName, Effect: tool.EffectReadOnly}, nil, policy.Env{}) == policy.DecisionDeny {
			acceptanceEnabled = false
		}
	}
	if acceptanceEnabled {
		// Keep existing todo calls replayable without injecting two competing
		// planning instructions into every request. Only the parent changes.
		todos := deep.TodoList()
		middleware = append(middleware, agent.MiddlewareFuncs(deep.NameTodoList, agent.MiddlewareOptions{
			Tools: todos.(agent.ToolProvider).Tools, WrapTool: func(next agent.ToolHandler) agent.ToolHandler {
				return planGuard(todos.(agent.ToolWrapper).WrapTool(next))
			},
		}))
	}
	if !delegate {
		deepOptions = append(deepOptions, deep.WithoutGeneralPurpose())
	} else {
		// The exploration specialist is part of coder's product workflow:
		// broad repository reading should be isolated from the editing agent's
		// shell/write capabilities. The framework enforces ReadOnly as a hard
		// boundary; the prompt below only shapes how the child reports evidence.
		deepOptions = append(deepOptions, deep.WithSubAgents(
			deep.SubAgent{
				Name:         "explore",
				Description:  "Read-only workspace exploration and evidence gathering",
				SystemPrompt: explorationPrompt,
				// An explicitly empty tool list is intentional: nil would inherit
				// the parent's shell/process/web tools before ReadOnly filtered them.
				// Workspace exploration should expose only the read-only filesystem
				// tools plus deep's internal planning/context tools, not merely rely
				// on policy denials after a broad parent tool set was inherited.
				Tools:    []tool.Tool{},
				ReadOnly: true,
			},
			deep.SubAgent{
				Name:         SemanticReviewSubagent,
				Description:  "Read-only final patch review for API contracts and semantic edge cases",
				SystemPrompt: semanticReviewPrompt,
				// The reviewer gets the same intentionally narrow read-only surface as
				// exploration. It must inspect repository evidence, not execute the
				// patch or become a second editing agent; execution remains serialized
				// in the parent where shell evidence can be attributed and audited.
				Tools:          []tool.Tool{},
				ReadOnly:       true,
				ResponseSchema: json.RawMessage(semanticReviewResponseSchema),
				// A review is a bounded second opinion, not a second full agent
				// run. The parent's run budget cannot interrupt an active child
				// because delegated usage is only rolled up when task() returns;
				// without a child-local cap a thorough reviewer can consume the
				// remainder of the parent's wall-clock budget before the parent
				// gets another model call. Fixed-50 evidence showed that a
				// twelve-turn cap was treated as a budget to spend: almost every
				// review consumed all twelve turns plus the wrap-up call. Eight
				// turns still allow the diff, direct contracts, callers and tests
				// to be inspected in parallel batches, but make an unfocused
				// repository audit terminate early; the wrap-up turn preserves a
				// structured report from evidence already gathered.
				Middleware: []agent.Middleware{
					semanticReviewNoPlanningMiddleware{},
					deep.Budget(deep.BudgetConfig{
						MaxTurns:    8,
						MaxDuration: 2 * time.Minute,
					}),
				},
			},
		))
	}
	access, err := configureWeb(os.Getenv, toolRules)
	if err != nil {
		return nil, err
	}
	deepOptions = append(deepOptions, deep.WithSubAgentMiddleware(access.middleware()))
	name := cfg.AgentName
	if name == "" {
		name = "coder"
	}
	coding := code.Config{
		Name: name, Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: mode,
		StableScratchKey: cfg.StableScratchKey,
		SessionStore:     cfg.SessionStore,
		Rules:            access.rules,
		Web:              access.config,
		SandboxNetwork:   cfg.SandboxNetwork,
		SandboxReadRoots: append([]string(nil), cfg.SandboxReadRoots...),
		WritableRoots:    append([]string(nil), cfg.SandboxWritableRoots...),
		SystemPrompt:     taskWorkflowPrompt(cfg.EmptyWorkspace, delegate),
		Middleware:       middleware,
		DeepOptions:      deepOptions,
	}
	if cfg.Budget.MaxTurns > 0 {
		coding.SystemPrompt += fmt.Sprintf("\nThere are at most %d model calls with tools per user turn. Each tool result needs another model call to act on it. Use existing evidence and spend the first available action on the next unfinished deliverable when safe. At one call, do not spend it on redundant reads or planning.", cfg.Budget.MaxTurns)
	}
	if cfg.Budget.MaxOutputTokens > 0 {
		coding.SystemPrompt += fmt.Sprintf("\nThe run output budget is %d tokens including reasoning. Save partial work early and keep generated code, verification and the final response concise.", cfg.Budget.MaxOutputTokens)
	}
	// A shared thread can move between a CLI process and a service worker.
	// Both must reconstruct exactly the same durable approval prompt.
	if cfg.SessionStore != nil {
		coding.ApprovalChecks = writeApprovalChecks(cfg.Policy)
	}
	env, err := code.Prepare(coding)
	if err != nil {
		return nil, err
	}
	// In auto mode ordinary commands can run without human review. Use
	// Threads3's restricted read profile even when networking is off. It
	// retains toolchains, the workspace, scratch and explicit read grants
	// without making unrelated host files available to subprocesses.
	if mode == code.ModeAuto || cfg.Team {
		env.Sandbox.RestrictReads = true
	}
	permissions, err := installSafetyPolicy(env, cfg.Policy, cfg.SafetyShadowRoots)
	if err != nil {
		return nil, err
	}
	files := workspaceFiles{workdir: env.Workdir, permissions: permissions, rules: toolRules}
	coding.Middleware = append(coding.Middleware, files.acceptanceLoop(cfg.Budget, acceptanceEnabled), access.middleware())
	if cfg.memory != nil {
		coding.SystemPrompt += `
Treat earlier preferences as defaults. A more specific instruction in the current request takes priority, including a later sentence narrowing what the user asked for. When the user asks for only a particular phrase, the entire answer is that phrase. Do not add the usual format, a heading, a sign-off, or an explanation.
You cannot directly save, alter or delete cross-conversation memories. If asked to remember something, honor it in this conversation and briefly explain that lasting changes require the user to review and save the note in the console's Memory panel where available. Use the user's language. Do not save notes in workspace files unless explicitly asked.`
		coding.Middleware = append(coding.Middleware, cfg.memory)
	}
	coding.ExtraTools = []tool.Tool{files.reportTool()}
	if acceptanceEnabled {
		coding.ExtraTools = append(coding.ExtraTools, files.planTool(), files.checkTool())
		coding.Middleware = append(coding.Middleware, files.watchEdits())
		coding.SystemPrompt += acceptanceGuidance
	}
	// Do not offer a browser that is known to be forbidden. Even asking for
	// fewer steps cannot make a policy-denied browser check permissible.
	page := tool.Spec{Name: "check_page", Effect: tool.EffectExternalWrite}
	if mode == code.ModePlan || policy.Evaluate(toolPolicy, page, nil, policy.Env{}) == policy.DecisionDeny {
		coding.SystemPrompt += "\nBrowser checks are blocked by policy. Do not call check_page or attempt an alternative launch. When requested, mark browser verification blocked, distinguish source inspection from actual execution, and state what remains unverified."
	} else if browser, enabled := pagecheck.FromEnvironment(env.Workdir); enabled {
		coding.ExtraTools = append(coding.ExtraTools, files.pageTool(browser))
		coding.SystemPrompt += pageCheckGuidance
	} else {
		coding.SystemPrompt += "\nThere is no configured check_page browser. For requested browser checks, use a project's existing trusted test setup when allowed. If unavailable, check the saved files and logic, and state what remains unverified. Do not invent a driver or request an unsandboxed browser command."
	}
	deepOptions = append(deepOptions, deep.WithPermissions(permissions...))
	// Config captured the earlier slice header by value; publish the appended
	// permissions explicitly so rebuilding the agent cannot silently drop the
	// safety filesystem rules when append allocates a new backing array.
	coding.DeepOptions = deepOptions
	// A linked worktree keeps only a .git pointer inside the workspace; its
	// object database and refs live in the source repository's common metadata
	// directory. Fixed-argv git inspection is already intended to expose this
	// repository's status/diff/log, and the decorator below adds the metadata
	// root only to those git invocations rather than to arbitrary shell
	// commands. The source repository's location therefore must not matter:
	// restricting the grant to benchmark-style repositories under /tmp makes
	// ordinary repositories under the user's home fail in exactly the same
	// read-restricted networked sandbox.
	gitAccess := gitInspectionSandbox{Sandbox: env.Sandbox.ImplOrDefault()}
	if cfg.GitCommonDir != "" && !isWithin(env.Workdir, cfg.GitCommonDir) {
		gitAccess.metadata = cfg.GitCommonDir
	}
	if env.Sandbox.RestrictReads && !env.Sandbox.Network {
		gitAccess.executable = gitExecutable()
	}
	if gitAccess.metadata != "" || gitAccess.executable != "" {
		env.Sandbox.Impl = gitAccess
	}
	a, err := code.NewWithEnvironment(m, env, coding)
	if err != nil {
		return nil, err
	}
	return a, nil
}

func isWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// stableScratchEnvironment prepares the same canonical project/config path
// view used to construct agents. Cleanup deliberately goes through x/code
// rather than joining scratch path segments itself: the framework owns the
// internal layout and its validation rejects malformed symlink-shaped cache
// state instead of deleting operator data.
func stableScratchEnvironment(cfg Config) (*code.Environment, error) {
	if cfg.StableScratchKey == "" {
		return nil, errors.New("stable scratch key is empty")
	}
	return code.Prepare(code.Config{Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: code.ModeAsk})
}

// StableScratchDir exposes the canonical host-keyed scratch path for tests
// and lifecycle code without duplicating x/code's digest namespace. It does
// not create the cache leaf itself, although Prepare maintains the ordinary
// project session/scratch scaffolding just as session construction does.
func StableScratchDir(cfg Config) (string, error) {
	env, err := stableScratchEnvironment(cfg)
	if err != nil {
		return "", err
	}
	return env.StableScratchDir(cfg.StableScratchKey)
}

// RemoveStableScratch implements coder's host cleanup obligation for a
// task-owned stable scratch key. Missing cache state is success so cleanup
// remains idempotent after a crash; malformed non-directory state is left in
// place and reported by x/code rather than being treated as a disposable cache.
func RemoveStableScratch(cfg Config) error {
	if cfg.StableScratchKey == "" {
		return nil
	}
	env, err := stableScratchEnvironment(cfg)
	if err != nil {
		return err
	}
	return env.RemoveStableScratch(cfg.StableScratchKey)
}

type gitInspectionSandbox struct {
	sandbox.Sandbox
	metadata, executable string
}

// Offline Git can be installed outside the platform's system roots. Resolve
// the operator's executable before entering the restricted namespace. Never
// mount the surrounding directory or treat a directory as an executable.
func gitExecutable() string {
	path, err := exec.LookPath("git")
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return ""
	}
	return path
}

func (s gitInspectionSandbox) Wrap(ctx context.Context, spec sandbox.Spec, argv []string) (*exec.Cmd, error) {
	// Only x/code's fixed-argument Git tools receive these read grants.
	// In particular, bash commands do not inherit linked Git metadata or
	// the host toolchain. Do not modify caller-owned slices.
	if len(argv) > 0 && argv[0] == "git" {
		spec.ReadRoots = spec.ReadRoots[:len(spec.ReadRoots):len(spec.ReadRoots)]
		if s.metadata != "" {
			spec.ReadRoots = append(spec.ReadRoots, s.metadata)
		}
		if s.executable != "" && spec.RestrictReads && !spec.Network {
			spec.ReadRoots = append(spec.ReadRoots, s.executable)
			argv = append([]string{s.executable}, argv[1:]...)
		}
	}
	return s.Sandbox.Wrap(ctx, spec, argv)
}

func (s *session) Close() error {
	var err error
	if s.a != nil {
		err = s.a.Close()
	}
	if s.closeStore != nil {
		err = errors.Join(err, s.closeStore())
	}
	return err
}

func (s *session) interactiveConfig(thread string) tui.Config {
	return tui.Config{
		Agent: s.a, Workdir: s.a.Env.Workdir, Thread: thread, Model: s.model, ApprovalMode: s.mode,
		ForkThreadID: func(thread, requested string) string {
			return serviceForkThreadID(s.cfg, thread, requested)
		},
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
	return s.consume(ctx, emit, func(ctx context.Context) iter.Seq2[agent.Event, error] {
		return s.a.Stream(ctx, thread, deep.UserMessages(deep.UserText(prompt)))
	})
}

func (s *session) Continue(ctx context.Context, thread string, emit func(Event) error) (Result, error) {
	return s.consume(ctx, emit, func(ctx context.Context) iter.Seq2[agent.Event, error] {
		return s.a.Stream(ctx, thread, agent.Input{})
	})
}

func (s *session) InputReady(ctx context.Context, thread string) (bool, error) {
	return s.a.InputReady(ctx, thread)
}

type transcript struct {
	calls []ToolCall
	byID  map[string][]int
}

func newTranscript() *transcript {
	return &transcript{byID: map[string][]int{}}
}

// observe folds one committed message into the ordered tool trajectory.
// Tool uses and their results normally live in different messages, so the
// lookup must survive across observe calls. Output text is flattened because
// evaluation only needs command evidence, not nested rich-media content.
func (t *transcript) observe(ev agent.Event) {
	if ev.Message == nil {
		return
	}
	// Provider tool-call ids are only guaranteed unique within one model
	// conversation. Delegated subtasks can therefore reuse the same id, so the
	// transcript key includes the durable task attribution as well as the id.
	key := func(id string) string { return ev.Task + "\x00" + id }
	for _, b := range ev.Message.Content {
		switch b.Type {
		case schema.BlockToolUse:
			t.byID[key(b.ToolCallID)] = append(t.byID[key(b.ToolCallID)], len(t.calls))
			t.calls = append(t.calls, ToolCall{ID: b.ToolCallID, Name: b.ToolName, Input: append(json.RawMessage(nil), b.Input...), SubtaskID: ev.Task, Agent: ev.Agent})
		case schema.BlockToolResult:
			// Providers only promise call-ID uniqueness within one model
			// conversation. A durable thread can contain several invocations that
			// reuse the same simple ID, so pair results with the most recent
			// unmatched use in log order rather than treating the ID as globally
			// unique across the whole thread.
			unmatched := t.byID[key(b.ToolCallID)]
			var i int
			if len(unmatched) == 0 {
				// A defensive placeholder keeps an unexpected result visible in order
				// instead of silently dropping evidence because the use block was
				// compacted away or arrived malformed.
				i = len(t.calls)
				t.calls = append(t.calls, ToolCall{ID: b.ToolCallID, SubtaskID: ev.Task, Agent: ev.Agent})
			} else {
				i = unmatched[len(unmatched)-1]
				t.byID[key(b.ToolCallID)] = unmatched[:len(unmatched)-1]
			}
			if b.ToolName != "" {
				// Result blocks written by threads3 carry the executing tool's name as
				// well as its call ID. Preserve it for result-only reconstruction: an
				// artifact cursor can legitimately start after the original tool_use
				// when approval recovery commits in a later invocation.
				t.calls[i].Name = b.ToolName
			}
			t.calls[i].IsError = b.IsError
			t.calls[i].OutputText = schema.Text(b.Content)
			t.calls[i].ResultSource = b.Source
			if len(b.Input) != 0 {
				t.calls[i].EffectiveInput = append(json.RawMessage(nil), b.Input...)
			}
		}
	}
}

func (s *session) consume(ctx context.Context, emit func(Event) error, stream func(context.Context) iter.Seq2[agent.Event, error]) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var sinkErr error
	transcript := newTranscript()
	for ev, err := range stream(ctx) {
		if sinkErr != nil {
			// Keep consuming after cancellation so the stream can collect the invocation outcome.
			continue
		}
		if err != nil {
			partial := Result{ToolCalls: append([]ToolCall(nil), transcript.calls...)}
			if ev.Kind == agent.EventResult && ev.Result != nil {
				// Agent streams pair terminal errors with a Result envelope precisely so
				// interruption accounting is not lost. Preserve that usage/final text in
				// the error result, but do not map it to a successful status: the error
				// remains authoritative for control flow.
				partial.Text = ev.Result.Text()
				if ev.Result.Usage != nil {
					usage := *ev.Result.Usage
					partial.Usage = &usage
				}
			}
			return partial, err
		}
		switch ev.Kind {
		case agent.EventMessage:
			if ev.Message != nil {
				transcript.observe(ev)
				sinkErr = emitMessage(ev, emit)
			}
		case agent.EventResult:
			if ev.Result == nil {
				return Result{}, fmt.Errorf("threads3 stream returned no result")
			}
			result, err := finish(ev.Result, emit)
			if err == nil {
				if ev.Result.Usage != nil {
					usage := *ev.Result.Usage
					result.Usage = &usage
				}
				result.ToolCalls = append([]ToolCall(nil), transcript.calls...)
				if result.Status == Completed && ev.Result.Message != nil {
					// A tool-free wrap-up is a normal provider reply, but a
					// headless caller must not treat a forced stop as success.
					entries, readErr := s.a.Entries(ctx, ev.Result.Thread)
					if readErr != nil {
						return result, fmt.Errorf("check run completion: %w", readErr)
					}
					checks, err := projectAcceptance(entries)
					if err != nil {
						return result, fmt.Errorf("check acceptance: %w", err)
					}
					result.WithheldTestClaim = checks.withheldTestClaim
					if reason := budgetStopReason(entries, ev.Result.Message.ID); reason != "" {
						result.Status, result.Reason = Blocked, reason
					} else if reason := checks.stopReason(); reason != "" {
						result.Status, result.Reason = Blocked, reason
					}
				}
			}
			return result, err
		}
		if sinkErr != nil {
			cancel()
		}
	}
	if sinkErr != nil {
		return Result{ToolCalls: append([]ToolCall(nil), transcript.calls...)}, sinkErr
	}
	return Result{ToolCalls: append([]ToolCall(nil), transcript.calls...)}, fmt.Errorf("threads3 stream ended without a result")
}

func budgetStopReason(entries []log.Entry, replyID string) string {
	for i := len(entries) - 1; i > 0; i-- {
		if !log.Message.Is(entries[i]) {
			continue
		}
		message, err := log.Message.Decode(entries[i])
		if err != nil || message.ID != replyID || message.Role != schema.RoleAssistant || !deep.BudgetExhausted.Is(entries[i-1]) {
			return ""
		}
		if hit, err := deep.BudgetExhausted.Decode(entries[i-1]); err == nil {
			return "budget_exhausted:" + hit.Reason
		}
		return ""
	}
	return ""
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
			if m.Role == schema.RoleAssistant && !internalTurn(b.Source) {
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
	for _, p := range r.Pending {
		if !strings.HasPrefix(p.Key, "agent/turn-limit/") {
			continue
		}
		var prompt agent.TurnLimitPrompt
		if err := json.Unmarshal(p.Prompt, &prompt); err == nil {
			result.Reason = "turn_limit"
			result.TurnLimitKey = p.Key
			result.MaxTurns = prompt.MaxTurns
		}
	}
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

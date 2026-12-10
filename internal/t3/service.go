package t3

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/durable"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/x/code"
	"github.com/threads3/threads3/x/serve"
)

// agentInputReceiptEntryType mirrors agent's internal durable input receipt.
// The type itself is intentionally not exported by the framework because it is
// an execution-control record, but its position in the public append-only log
// is stable and already drives exactly-once keyed input recovery. The service
// uses only the entry position, not undocumented payload fields.
const agentInputReceiptEntryType = "agent/input"

const (
	serviceTenant = "local"
	serviceUser   = "operator"
)

// ServiceWorkspace is one coding workspace exported through the service. The
// name is the public agent name; Config.Workdir is also the security binding
// written into every service-created thread.
type ServiceWorkspace struct {
	Name   string
	Config Config
	// Lock serializes execution in this checkout with other coder processes.
	// It is a function rather than a workspace-package dependency so this
	// adapter remains the product/framework boundary and tests can substitute a
	// lightweight lock. The lock is held only for one invocation or resume
	// operation: a run paused for approval releases it, allowing the operator's
	// approval resume to enter the same workspace.
	Lock func(context.Context) (func() error, error)
	// Reload rereads the workspace's durable launch settings before a service
	// operation uses the agent. cmd/coder installs this hook because interactive
	// operators can tighten the persisted approval mode while the service is
	// running; a long-lived worker must not execute new requests under the stale
	// broader mode. Tests may leave it nil when Config is immutable.
	Reload func(context.Context) (Config, error)
	// ObserveRun receives a product-level result after a service invocation or
	// approval resume reaches its terminal stream event. The hook runs while the
	// workspace lock is still held, but intentionally has no error return:
	// artifact-generation diagnostics must not rewrite an already durable model
	// outcome into a queue failure. cmd/coder uses it for issue patch/evidence
	// artifacts; tests may leave it nil.
	ObserveRun func(context.Context, string, Result)
}

// ServiceConfig configures the single-operator service wrapper. Store is
// required and ownership transfers to NewService: it is closed even when
// service construction fails, so callers must not close it separately.
type ServiceConfig struct {
	Store   *ServiceStore
	Workers int
	// Token is the local operator bearer token. coder intentionally has no
	// unauthenticated service mode: the API can execute shell commands in every
	// exported workspace, so even a loopback listener must require proof that
	// the caller can read the operator's state directory.
	Token string
}

// Service owns the x/serve kernel plus every lazily constructed workspace
// agent. It deliberately does not expose the framework server type outside
// internal/t3, preserving coder's rule that this package is the only x/*
// boundary.
type Service struct {
	server   *serve.Server
	registry *serve.Registry
	store    *ServiceStore

	bindingsMu  sync.RWMutex
	bindings    map[string]string
	factoriesMu sync.Mutex
	factories   []*workspaceAgentFactory
	lifecycleMu sync.Mutex
	closed      bool
}

// ErrServiceWorkspaceExists reports a duplicate public workspace agent name.
// Scan-based registration treats it as a benign already-registered result,
// while duplicate startup configuration remains an error.
var ErrServiceWorkspaceExists = errors.New("service workspace agent already registered")

type workspaceAgentFactory struct {
	cfg     Config
	name    string
	lock    func(context.Context) (func() error, error)
	reload  func(context.Context) (Config, error)
	observe func(context.Context, string, Result)
	store   log.Store

	mu      sync.Mutex
	key     string
	a       *code.Agent
	retired []*code.Agent
}

// workspaceConfig resolves the config revision for one service operation.
// Static tests can use the immutable launch config, while the real CLI host
// rereads workspace.json. The service store is always injected here rather
// than trusting a reloaded record: workspace.json is operator-owned durable
// metadata, but service architecture requires one authoritative thread store.
func (f *workspaceAgentFactory) workspaceConfig(ctx context.Context) (Config, error) {
	cfg := f.cfg
	if f.reload != nil {
		reloaded, err := f.reload(ctx)
		if err != nil {
			return Config{}, err
		}
		cfg = reloaded
	}
	if cfg.Workdir == "" {
		return Config{}, fmt.Errorf("service workspace %q has no workdir", f.name)
	}
	if cfg.SessionStorePath != "" {
		return Config{}, fmt.Errorf("service workspace %q must use the service store object, not a private store path", f.name)
	}
	cfg.SessionStore = f.store
	return cfg, nil
}

// configRevision identifies the operator-controlled agent construction inputs
// that may change while the service is running. Today the persisted mutable
// input is ApprovalMode; Model is included because both are durable session
// settings and rebuilding on either change keeps the comparison honest if a
// future /model persistence path is added. Launch-time policy, budget and
// workspace bindings are immutable by product design.
func configRevision(cfg Config) string {
	return cfg.Model + "\x00" + cfg.ApprovalMode
}

func (f *workspaceAgentFactory) build(ctx context.Context) (serve.Agent, error) {
	cfg, err := f.workspaceConfig(ctx)
	if err != nil {
		return nil, err
	}
	key := configRevision(cfg)
	f.mu.Lock()
	if f.a != nil && f.key == key {
		a := f.a
		f.mu.Unlock()
		return lockedWorkspaceAgent{Agent: a, lock: f.lock, observe: f.observe, store: f.store}, nil
	}
	f.mu.Unlock()

	mode, err := code.ParseApprovalMode(cfg.ApprovalMode)
	if err != nil {
		return nil, err
	}
	built, err := buildCodingAgent(cfg, cfg.Model, mode)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	if f.a != nil && f.key == key {
		// A concurrent operation won the construction race. Keep the older live
		// agent rather than closing it underneath its in-flight invocation.
		a := f.a
		f.mu.Unlock()
		_ = built.Close()
		return lockedWorkspaceAgent{Agent: a, lock: f.lock, observe: f.observe, store: f.store}, nil
	}
	if f.a != nil {
		// Do not close a superseded agent immediately: an operation that already
		// received it may still be unwinding. Retire it until service shutdown;
		// new operations nevertheless use the tightened/current construction.
		f.retired = append(f.retired, f.a)
	}
	f.a, f.key = built, key
	f.mu.Unlock()
	return lockedWorkspaceAgent{Agent: built, lock: f.lock, observe: f.observe, store: f.store}, nil
}

func (f *workspaceAgentFactory) close() error {
	f.mu.Lock()
	agents := append([]*code.Agent(nil), f.retired...)
	if f.a != nil {
		agents = append(agents, f.a)
	}
	f.retired, f.a, f.key = nil, nil, ""
	f.mu.Unlock()
	var err error
	for _, a := range agents {
		err = errors.Join(err, a.Close())
	}
	return err
}

// lockedWorkspaceAgent applies the product's per-checkout execution lock at
// the exact service invocation boundary. x/serve intentionally knows nothing
// about coder workspaces; putting this in the agent wrapper keeps REST,
// queued worker and streaming execution on the same mutual-exclusion path
// without pushing product policy into the framework kernel.
type lockedWorkspaceAgent struct {
	serve.Agent
	lock    func(context.Context) (func() error, error)
	observe func(context.Context, string, Result)
	store   log.Store
}

func (a lockedWorkspaceAgent) acquireLock(ctx context.Context) (func() error, error) {
	for {
		unlock, err := a.lock(ctx)
		if !errors.Is(err, log.ErrAlreadyOwned) {
			return unlock, err
		}
		// x/serve has already accepted this run into its durable queue. Returning
		// lock contention immediately would terminal-fail work that was never
		// executed; waiting preserves the queue's at-least-once contract. The
		// worker context still responds to run cancellation and service shutdown.
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (a lockedWorkspaceAgent) withLock(ctx context.Context, run func() error) error {
	unlock, err := a.acquireLock(ctx)
	if err != nil {
		return err
	}
	runErr := run()
	// Releasing the JSONL writer lease is itself a filesystem operation. Join it
	// with the invocation result rather than hiding a lock that may not have
	// been released for the next CLI or service worker.
	return errors.Join(runErr, unlock())
}

func (a lockedWorkspaceAgent) Invoke(ctx context.Context, thread string, in agent.Input) (*agent.Result, error) {
	// Consume the streaming form even though x/serve's queue API asks for the
	// synchronous result. The events are the only complete in-flight source of
	// committed tool-use/tool-result pairs; Result.Messages is a compacted
	// model-visible projection and can legitimately omit the evidence that
	// coder's issue artifacts must preserve. The stream wrapper still owns the
	// workspace lock and terminal observation hook.
	return consumeServiceStream(ctx, a.Stream(ctx, thread, in))
}

func (a lockedWorkspaceAgent) Resume(ctx context.Context, thread string, answers map[string]any) (*agent.Result, error) {
	return consumeServiceStream(ctx, a.ResumeStream(ctx, thread, answers))
}

func (a lockedWorkspaceAgent) Reconcile(ctx context.Context, thread, key string, verdict durable.Verdict) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Reconcile(ctx, thread, key, verdict)
		if result != nil && a.observe != nil {
			if observed, ok := a.observedServiceResult(ctx, thread, result, nil); ok {
				a.observe(ctx, thread, observed)
			}
		}
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Steer(ctx context.Context, thread string, msgs ...schema.Message) error {
	// Steering writes inbox/input entries to the conversation log; it does not
	// itself mutate the checkout. The active invocation that consumes those
	// entries already holds the workspace lock, and an idle input answer only
	// starts mutating when a later Invoke/Continue acquires that lock. Locking
	// here would make service steering unusable precisely while a turn is active.
	return a.Agent.Steer(ctx, thread, msgs...)
}

func (a lockedWorkspaceAgent) Stream(ctx context.Context, thread string, in agent.Input) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.Stream(ctx, thread, in)
	})
}

func (a lockedWorkspaceAgent) StreamFrom(ctx context.Context, thread string, in agent.Input, from int64) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.StreamFrom(ctx, thread, in, from)
	})
}

func (a lockedWorkspaceAgent) ResumeStream(ctx context.Context, thread string, answers map[string]any) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.ResumeStream(ctx, thread, answers)
	})
}

func (a lockedWorkspaceAgent) ResumeStreamFrom(ctx context.Context, thread string, answers map[string]any, from int64) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.ResumeStreamFrom(ctx, thread, answers, from)
	})
}

// lockedStream keeps the checkout lock for the entire lifetime of the event
// iterator, not merely until the iterator object is constructed. Releasing at
// construction would leave almost all shell/file execution unprotected because
// agent streams are lazy.
func (a lockedWorkspaceAgent) lockedStream(ctx context.Context, thread string, start func() iter.Seq2[agent.Event, error]) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		unlock, err := a.acquireLock(ctx)
		if err != nil {
			yield(agent.Event{}, err)
			return
		}
		transcript := newTranscript()
		var observed Result
		terminal := false
		stopped := false
		for event, err := range start() {
			if event.Kind == agent.EventMessage && event.Message != nil {
				transcript.observe(event)
			}
			if event.Kind == agent.EventResult && event.Result != nil {
				observed, terminal = a.observedServiceResult(ctx, thread, event.Result, transcript)
			}
			if !yield(event, err) {
				stopped = true
				break
			}
		}
		// Product artifacts are part of the workspace-critical section: extracting
		// a patch while another CLI operation mutates the same checkout would make
		// the review artifact race the very execution it describes. The hook is
		// deliberately best-effort. Patch extraction applies its own short
		// cancellation-independent deadline inside the product hook, while the hook
		// as a whole still observes worker cancellation instead of hanging the queue
		// lease on unrelated Git metadata operations.
		if !stopped && terminal && a.observe != nil {
			a.observe(ctx, thread, observed)
		}
		unlockErr := unlock()
		if !stopped && unlockErr != nil {
			// A stream that otherwise reached its end still failed operationally if
			// the workspace lease could not be released cleanly. Surface that as a
			// terminal stream error; when the consumer stopped early there is no
			// meaningful receiver left for another event.
			yield(agent.Event{}, unlockErr)
		}
	}
}

// observedServiceResult converts the framework result into coder's product
// result and attaches the durable committed tool trajectory for the canonical
// service thread. Reading the thread log is essential for service recovery:
// after a process restart, replay correctly does not re-emit messages that were
// already committed, and reconciled continuations never passed through the
// original stream. The live stream transcript remains a fallback for stores
// that cannot be reread, while durable child threads under /task/ and /async/
// preserve delegated evidence without relying on process-local event forwarding.
func (a lockedWorkspaceAgent) observedServiceResult(ctx context.Context, thread string, r *agent.Result, streamTranscript *transcript) (Result, bool) {
	result, err := finish(r, func(Event) error { return nil })
	if err != nil {
		return Result{}, false
	}
	if r.Usage != nil {
		usage := *r.Usage
		result.Usage = &usage
	}
	transcript := streamTranscript
	if a.store != nil {
		// Cancellation is the normal terminal state of an operator-cancelled
		// run, not a reason to discard evidence that is already durable. Bound
		// the independent read so artifact extraction cannot indefinitely hold
		// the workspace execution lock on a stuck store either.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		persisted, readErr := readServiceTranscript(readCtx, a.store, thread)
		cancel()
		if readErr == nil {
			transcript = persisted
		}
	}
	if transcript != nil {
		result.ToolCalls = append([]ToolCall(nil), transcript.calls...)
	}
	return result, true
}

// readServiceTranscript reconstructs every committed tool-use/result pair in
// one service thread and its delegated child threads. Messages are read in
// store order within each thread; transcript.observe pairs repeated provider
// call IDs by ordered use/result matching, so evidence remains correct across
// multiple invocations in one durable thread.
func readServiceTranscript(ctx context.Context, store log.Store, rootThread string) (*transcript, error) {
	infos, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	ids := []string{rootThread}
	var children []string
	for _, info := range infos {
		id := info.Header.ID
		if id == rootThread {
			continue
		}
		if delegatedServiceThread(rootThread, id) {
			children = append(children, id)
		}
	}
	sort.Strings(children)
	ids = append(ids, children...)

	transcript := newTranscript()
	for _, id := range ids {
		h, err := store.Open(ctx, id, log.ReadOnly)
		if errors.Is(err, log.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		entries, readErr := log.All(ctx, h)
		closeErr := h.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		task := delegatedServiceTaskID(rootThread, id)
		for _, entry := range entries[serviceTranscriptStart(entries):] {
			if entry.Type != log.Message.Name() {
				continue
			}
			message, err := log.Message.Decode(entry)
			if err != nil {
				return nil, err
			}
			cp := message
			transcript.observe(agent.Event{Kind: agent.EventMessage, Task: task, Message: &cp})
		}
	}
	return transcript, nil
}

// serviceTranscriptStart selects the messages belonging to the latest logical
// input. Queue workers assign every run an idempotency key, and agent records
// the matching receipt as internal "agent/input" metadata. Approval resumes,
// retries after a service restart and outcome-unknown reconciliation all belong
// to that same logical input even though they do not append another user
// message. Older inputs stay out of the current invocation trajectory: the
// evidence artifact already merges across invocation boundaries, and replaying
// all historical claims as if they were new would erase the distinction between
// truthful resume evidence and historical unsupported claims. Child threads do
// not necessarily use keyed service inputs, so they fall back to their complete
// per-task history.
func serviceTranscriptStart(entries []log.Entry) int {
	start := 0
	for i, entry := range entries {
		if entry.Type == agentInputReceiptEntryType {
			start = i + 1
		}
	}
	return start
}

func delegatedServiceThread(rootThread, id string) bool {
	return strings.HasPrefix(id, rootThread+"/task/") || strings.HasPrefix(id, rootThread+"/async/")
}

func delegatedServiceTaskID(rootThread, id string) string {
	if rest, ok := strings.CutPrefix(id, rootThread+"/task/"); ok {
		return rest
	}
	if rest, ok := strings.CutPrefix(id, rootThread+"/async/"); ok {
		return rest
	}
	return ""
}

// consumeServiceStream drains a locked stream back into the synchronous agent
// result required by x/serve's queue worker. It deliberately consumes events
// after the terminal result as well: lockedStream can still report a lease
// release failure, and abandoning the iterator early would skip that cleanup
// path.
func consumeServiceStream(ctx context.Context, stream iter.Seq2[agent.Event, error]) (*agent.Result, error) {
	var result *agent.Result
	var streamErr error
	for event, err := range stream {
		if event.Kind == agent.EventResult && event.Result != nil {
			result = event.Result
		}
		if err != nil {
			streamErr = errors.Join(streamErr, err)
		}
	}
	if result == nil && streamErr == nil {
		streamErr = errors.New("threads3 stream ended without a result")
	}
	return result, streamErr
}

// NewService registers every workspace agent on one shared x/serve kernel.
// Agent construction is lazy because opening a provider model can perform
// provider-specific validation or external setup; listing the service catalog
// must not mutate or initialize every workspace. Once constructed, an agent is
// reused across runs so process-scoped background-task bookkeeping and scratch
// cleanup remain coherent.
func NewService(cfg ServiceConfig, workspaces []ServiceWorkspace) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("service store is required")
	}
	service := &Service{
		registry: serve.NewRegistry(),
		store:    cfg.Store,
		bindings: map[string]string{},
	}
	fail := func(err error) (*Service, error) {
		_ = service.Close()
		return nil, err
	}
	if cfg.Token == "" {
		return fail(errors.New("service bearer token is required"))
	}
	for _, workspace := range workspaces {
		if err := service.RegisterWorkspace(workspace); err != nil {
			return fail(err)
		}
	}
	server, err := serve.New(serve.Config{
		Agents:  service.registry,
		Store:   cfg.Store.Threads,
		Queue:   cfg.Store.Queue,
		Workers: cfg.Workers,
		// v0 exposes only the native REST/SSE kernel. Compatibility adapters
		// (Responses, AG-UI, A2A, JSON-RPC) are additional protocol risk and do
		// not add worker-pool semantics needed by coder's first service slice.
		Surfaces: []serve.Surface{serve.SurfaceREST},
		Auth: serve.BearerAuth(map[string]serve.Principal{cfg.Token: {
			Tenant: serviceTenant,
			User:   serviceUser,
			Scopes: []string{serve.ScopeAdmin},
		}}),
		ThreadMetadata: func(_ context.Context, agentName, threadID string) (map[string]string, error) {
			service.bindingsMu.RLock()
			workdir, ok := service.bindings[agentName]
			service.bindingsMu.RUnlock()
			if !ok {
				return nil, fmt.Errorf("service workspace agent %q is not registered", agentName)
			}
			if threadID == "" {
				// The service requires stable externally addressable threads before
				// creation. Authenticated REST creation normally expands an empty
				// ID before this hook; rejecting empty here keeps future adapters
				// from creating an unaddressable workspace binding by accident.
				return nil, errors.New("service thread id is required")
			}
			return map[string]string{"workdir": workdir}, nil
		},
	})
	if err != nil {
		return fail(err)
	}
	service.server = server
	return service, nil
}

// RegisterWorkspace atomically adds one workspace agent to the service catalog
// and thread-binding table. Dynamic intake uses the same validation as startup
// registration; replacing an existing agent in place would make in-flight and
// queued threads ambiguous, so duplicates fail closed instead.
func (s *Service) RegisterWorkspace(workspace ServiceWorkspace) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed {
		return errors.New("service is closed")
	}
	if workspace.Name == "" {
		return errors.New("service workspace agent name is required")
	}
	agentCfg := workspace.Config
	if agentCfg.Workdir == "" {
		return fmt.Errorf("service workspace %q has no workdir", workspace.Name)
	}
	if agentCfg.SessionStorePath != "" {
		return fmt.Errorf("service workspace %q must use the service store object, not a private store path", workspace.Name)
	}
	if workspace.Lock == nil {
		return fmt.Errorf("service workspace %q has no execution lock", workspace.Name)
	}
	// Every workspace agent writes to the same SQL log as the service kernel.
	// x/code still receives the shared store explicitly; this is what turns on
	// its fail-closed validation for untagged threads rather than treating
	// missing workspace metadata as legacy terminal state.
	agentCfg.SessionStore = s.store.Threads
	factory := &workspaceAgentFactory{cfg: agentCfg, name: workspace.Name, lock: workspace.Lock, reload: workspace.Reload, observe: workspace.ObserveRun, store: s.store.Threads}

	s.bindingsMu.Lock()
	if _, exists := s.bindings[workspace.Name]; exists {
		s.bindingsMu.Unlock()
		return fmt.Errorf("%s: %w", workspace.Name, ErrServiceWorkspaceExists)
	}
	s.registry.RegisterInfo(serve.AgentInfo{
		Name:         workspace.Name,
		Description:  "coder workspace " + agentCfg.Workdir,
		Capabilities: []string{"coding", "workspace"},
	}, factory.build)
	s.bindings[workspace.Name] = agentCfg.Workdir
	s.bindingsMu.Unlock()

	s.factoriesMu.Lock()
	s.factories = append(s.factories, factory)
	s.factoriesMu.Unlock()
	return nil
}

// EnqueuePrompt queues new user input for a registered workspace agent under
// coder's fixed single-operator identity. Keeping this behind internal/t3
// prevents cmd/coder from importing x/serve or reconstructing framework input
// identity semantics while still letting the product intake API use the same
// durable queue as REST-created runs.
func (s *Service) EnqueuePrompt(ctx context.Context, agentName, thread, prompt string) (string, error) {
	return s.server.EnqueueRunAs(ctx, serviceTenant, serviceUser, agentName, thread, deep.UserMessages(deep.UserText(prompt)))
}

// Handler returns the authenticated REST/SSE handler. cmd/coder owns the
// network listener and shutdown lifecycle.
func (s *Service) Handler() http.Handler {
	return s.server.Handler()
}

// Close stops accepting queued work, cancels active runs through x/serve, then
// closes constructed workspace agents and the shared database. The order is
// deliberate: agents must outlive worker cancellation so no invocation loses
// its store or process manager while unwinding.
func (s *Service) Close() error {
	s.lifecycleMu.Lock()
	s.closed = true
	s.lifecycleMu.Unlock()
	var err error
	if s.server != nil {
		err = s.server.Close()
	}
	s.factoriesMu.Lock()
	factories := append([]*workspaceAgentFactory(nil), s.factories...)
	s.factoriesMu.Unlock()
	for _, factory := range factories {
		err = errors.Join(err, factory.close())
	}
	if s.store != nil {
		err = errors.Join(err, s.store.Close())
	}
	return err
}

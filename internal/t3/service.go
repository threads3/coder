package t3

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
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
	Store *ServiceStore
	// Workers is forwarded to the embedded x/serve kernel. In normal service
	// and `coder worker` processes it is positive and controls local queue
	// execution. A zero value without DisableWorkers still means the framework
	// default because ServiceConfig is a plain Go struct and cannot distinguish
	// omission from an explicit zero.
	Workers int
	// DisableWorkers explicitly makes the service control-plane-only. This is
	// the product boundary used by `coder serve --workers 0`: the process may
	// authenticate console/API requests, register workspaces, create threads,
	// validate admission, and write shared SQL queue rows, but execution is
	// reserved for independent worker processes opening the same ServiceStore.
	// The flag is separate from Workers so accidentally omitting Workers cannot
	// silently stop execution in an existing single-process deployment.
	DisableWorkers bool
	// Token is the local operator bearer token. coder intentionally has no
	// unauthenticated service mode: the API can execute shell commands in every
	// exported workspace, so even a loopback listener must require proof that
	// the caller can read the operator's state directory.
	Token string
	// CurrentStoreFingerprint rereads the operator-owned service-store
	// configuration and returns its process-local consistency token. Production
	// installs this hook because service-store.json can be rotated while a
	// long-lived process still owns the old pool. The hook is deliberately
	// optional only for tests/custom embeddings; when present, errors and any
	// mismatch fail closed without printing either fingerprint.
	CurrentStoreFingerprint func() (string, error)
}

// Service owns the x/serve kernel plus every lazily constructed workspace
// agent. It deliberately does not expose the framework server type outside
// internal/t3, preserving coder's rule that this package is the only x/*
// boundary.
type Service struct {
	server   *serve.Server
	registry *serve.Registry
	store    *ServiceStore
	// controlPlaneOnly records the explicit zero-worker product mode. x/serve
	// uses the same flag to stop queue consumers; coder additionally needs it
	// at the HTTP edge because framework stream=true requests intentionally
	// execute in request context rather than entering the distributable queue.
	controlPlaneOnly bool
	// token is retained only to authenticate the small control-plane streaming
	// rejection before x/serve routing. Normal requests still authenticate and
	// authorize inside the framework server; duplicating the bearer check here
	// prevents the rejection itself from becoming an unauthenticated oracle.
	token string
	// currentStoreFingerprint is the service-store rotation detector described
	// on ServiceConfig. It is not consulted during worker execution: rows
	// already admitted to this process's durable backend are allowed to drain
	// through that same backend. The detector belongs at admission boundaries,
	// where rejecting new work prevents a split history before it is written.
	currentStoreFingerprint func() (string, error)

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

// ErrServiceStoreConfigChanged means the operator edited the shared store
// configuration after this process opened its pool. Existing rows may drain on
// the old backend, but new admissions must wait for a deliberate service and
// worker restart so they do not create split thread/queue history.
var ErrServiceStoreConfigChanged = errors.New("service store configuration changed; restart service and workers before admitting new work")

// ErrServiceThreadNotFound reports that workspace metadata points at a thread
// absent from the shared service store. Product control endpoints use the
// sentinel to distinguish stale task metadata from an internal projection
// failure without coupling their error mapping to one storage implementation.
var ErrServiceThreadNotFound = errors.New("service thread not found")

type workspaceAgentFactory struct {
	cfg              Config
	name             string
	lock             func(context.Context) (func() error, error)
	reload           func(context.Context) (Config, error)
	observe          func(context.Context, string, Result)
	store            log.Store
	storeFingerprint string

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
	if cfg.SessionStorePath != "" || cfg.SessionStoreConfig != nil {
		return Config{}, fmt.Errorf("service workspace %q must use the service store object, not a private store path or config", f.name)
	}
	// A mismatch between the reloaded launch fingerprint and this process's
	// pool is intentionally not fatal here. build is reached only after work
	// has already been admitted to this process's durable backend (or after the
	// HTTP admission guard accepted it while the backend was current). Using
	// the process-old store is exactly how those rows drain consistently after
	// credential rotation. New registrations and new mutating HTTP admissions
	// are the fail-closed boundaries; turning this worker error into x/serve's
	// terminal failure would acknowledge and delete durable work without ever
	// executing it.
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
		return lockedWorkspaceAgent{Agent: a, lock: f.lock, observe: f.observe}, nil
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
		return lockedWorkspaceAgent{Agent: a, lock: f.lock, observe: f.observe}, nil
	}
	if f.a != nil {
		// Do not close a superseded agent immediately: an operation that already
		// received it may still be unwinding. Retire it until service shutdown;
		// new operations nevertheless use the tightened/current construction.
		f.retired = append(f.retired, f.a)
	}
	f.a, f.key = built, key
	f.mu.Unlock()
	return lockedWorkspaceAgent{Agent: built, lock: f.lock, observe: f.observe}, nil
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

func (a lockedWorkspaceAgent) Invoke(ctx context.Context, thread string, in agent.Input) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Invoke(ctx, thread, in)
		a.observeResult(ctx, thread, result)
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Resume(ctx context.Context, thread string, answers map[string]any) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Resume(ctx, thread, answers)
		a.observeResult(ctx, thread, result)
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Reconcile(ctx context.Context, thread, key string, verdict durable.Verdict) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Reconcile(ctx, thread, key, verdict)
		a.observeResult(ctx, thread, result)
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
		var observed Result
		terminal := false
		stopped := false
		for event, err := range start() {
			if event.Kind == agent.EventResult && event.Result != nil {
				observed, terminal = observedServiceResult(event.Result)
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
// result. Tool evidence is intentionally not gathered from the live stream or
// guessed from logical input boundaries here: the product artifact hook rereads
// only log entries after the cursor stored in its last successfully written
// artifact, which is the only boundary that remains correct across approvals,
// queue replay, reconcile, and unkeyed streaming follow-ups.
func observedServiceResult(r *agent.Result) (Result, bool) {
	result, err := finish(r, func(Event) error { return nil })
	if err != nil {
		return Result{}, false
	}
	if r.Usage != nil {
		usage := *r.Usage
		result.Usage = &usage
	}
	return result, true
}

func (a lockedWorkspaceAgent) observeResult(ctx context.Context, thread string, r *agent.Result) {
	if r == nil || a.observe == nil {
		return
	}
	if observed, ok := observedServiceResult(r); ok {
		a.observe(ctx, thread, observed)
	}
}

// ServiceTranscript is one cursor-respecting reconstruction of committed tool
// evidence. Cursors map thread IDs to the next unread log sequence; they are
// artifact metadata rather than framework execution state, so a crash before
// the artifact write naturally causes the same entries to be reconstructed
// again while a successful write is never double-counted as a fresh rerun.
type ServiceTranscript struct {
	Calls   []ToolCall
	Cursors map[string]int64
}

// ReadServiceTranscript reconstructs newly committed tool-use/result pairs in
// one service thread and its delegated child threads. Messages are read in log
// order within each thread; transcript.observe pairs repeated provider call IDs
// by ordered use/result matching. Child threads are limited to the durable
// /task/ and /async/ namespaces under the canonical root rather than any
// operator-created sibling thread.
func ReadServiceTranscript(ctx context.Context, store log.Store, rootThread string, cursors map[string]int64) (ServiceTranscript, error) {
	infos, err := store.List(ctx)
	if err != nil {
		return ServiceTranscript{}, err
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
	next := make(map[string]int64, len(ids))
	for _, id := range ids {
		h, err := store.Open(ctx, id, log.ReadOnly)
		if errors.Is(err, log.ErrNotFound) {
			continue
		}
		if err != nil {
			return ServiceTranscript{}, err
		}
		entries, readErr := log.All(ctx, h)
		closeErr := h.Close()
		if readErr != nil {
			return ServiceTranscript{}, readErr
		}
		if closeErr != nil {
			return ServiceTranscript{}, closeErr
		}
		start := cursors[id]
		if start < 0 || start > int64(len(entries)) {
			return ServiceTranscript{}, fmt.Errorf("service transcript cursor for %s is outside the durable log", id)
		}
		task := delegatedServiceTaskID(rootThread, id)
		for _, entry := range entries[start:] {
			if entry.Type != log.Message.Name() {
				continue
			}
			message, err := log.Message.Decode(entry)
			if err != nil {
				return ServiceTranscript{}, err
			}
			cp := message
			transcript.observe(agent.Event{Kind: agent.EventMessage, Task: task, Message: &cp})
		}
		next[id] = int64(len(entries))
	}
	return ServiceTranscript{Calls: append([]ToolCall(nil), transcript.calls...), Cursors: next}, nil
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
		registry:                serve.NewRegistry(),
		store:                   cfg.Store,
		controlPlaneOnly:        cfg.DisableWorkers,
		token:                   cfg.Token,
		currentStoreFingerprint: cfg.CurrentStoreFingerprint,
		bindings:                map[string]string{},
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
		Agents:         service.registry,
		Store:          cfg.Store.Threads,
		Queue:          cfg.Store.Queue,
		Workers:        cfg.Workers,
		DisableWorkers: cfg.DisableWorkers,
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
	if agentCfg.SessionStorePath != "" || agentCfg.SessionStoreConfig != nil {
		return fmt.Errorf("service workspace %q must use the service store object, not a private store path or config", workspace.Name)
	}
	if agentCfg.ExpectedServiceStoreFingerprint != "" && agentCfg.ExpectedServiceStoreFingerprint != s.store.fingerprint {
		return fmt.Errorf("service workspace %q service store configuration changed; restart service and workers before registering it", workspace.Name)
	}
	if workspace.Lock == nil {
		return fmt.Errorf("service workspace %q has no execution lock", workspace.Name)
	}
	// Every workspace agent writes to the same SQL log as the service kernel.
	// x/code still receives the shared store explicitly; this is what turns on
	// its fail-closed validation for untagged threads rather than treating
	// missing workspace metadata as legacy terminal state.
	agentCfg.SessionStore = s.store.Threads
	factory := &workspaceAgentFactory{cfg: agentCfg, name: workspace.Name, lock: workspace.Lock, reload: workspace.Reload, observe: workspace.ObserveRun, store: s.store.Threads, storeFingerprint: s.store.fingerprint}

	s.bindingsMu.Lock()
	if _, exists := s.bindings[workspace.Name]; exists {
		s.bindingsMu.Unlock()
		return fmt.Errorf("%s: %w", workspace.Name, ErrServiceWorkspaceExists)
	}
	placement := s.store.placementKey
	s.registry.RegisterInfo(serve.AgentInfo{
		Name:         workspace.Name,
		Description:  "coder workspace " + agentCfg.Workdir,
		Capabilities: []string{"coding", "workspace"},
		Placement:    placement,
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
	// Product endpoints normally reject rotation before request decoding, but
	// admission is the last durable-write boundary and must not depend on every
	// future caller remembering that check. Already queued rows are unaffected:
	// they are consumed by workers rather than admitted through this method.
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return "", err
	}
	return s.server.EnqueueRunAs(ctx, serviceTenant, serviceUser, agentName, thread, deep.UserMessages(deep.UserText(prompt)))
}

// InputReady reports whether a service thread is currently waiting for its
// next user input. It is a non-reserving admission check for product APIs:
// queue execution can still race with an approval answer or another worker,
// but answering that race with a failed run is safe while knowingly queueing a
// revision into a paused approval would hide operator error in asynchronous
// state. Interrupted invocations and outcome-unknown effects are deliberately
// not input boundaries merely because they have no pending input await.
func (s *Service) InputReady(ctx context.Context, thread string) (bool, error) {
	if thread == "" {
		return false, errors.New("service thread id is required")
	}
	state, err := readThread(ctx, s.store.Threads, thread)
	if errors.Is(err, log.ErrNotFound) {
		return false, fmt.Errorf("%w: %s", ErrServiceThreadNotFound, thread)
	}
	if err != nil {
		return false, err
	}
	if len(state.effects) != 0 {
		return false, nil
	}
	if state.empty {
		return true, nil
	}
	for key := range state.awaits {
		if strings.HasPrefix(key, "agent/input/") {
			return true, nil
		}
	}
	return false, nil
}

// ServiceRunSummary is the product-owned copy of one operational run row.
// internal/t3 is coder's only x/serve boundary, so control endpoints receive
// this small summary instead of exposing framework types through the product
// API surface. Error is operational context only; the durable thread log and
// effect audit remain authoritative execution history.
type ServiceRunSummary struct {
	ID     string
	Agent  string
	Thread string
	Status string
	Error  string
}

// RunsForAgent exposes the framework's cross-thread operational run discovery
// without leaking x/serve types into cmd/coder. Destructive workspace controls
// use this as a fail-closed preflight because queue-first work can exist before
// its thread log does. The result is still not an execution reservation: the
// caller must hold the workspace lock while it rechecks and mutates files.
func (s *Service) RunsForAgent(ctx context.Context, agentName string) ([]ServiceRunSummary, error) {
	if agentName == "" {
		return nil, errors.New("service agent name is required")
	}
	runs, err := s.server.RunsForAgent(ctx, agentName)
	if err != nil {
		return nil, err
	}
	out := make([]ServiceRunSummary, 0, len(runs))
	for _, run := range runs {
		out = append(out, ServiceRunSummary{
			ID:     run.ID,
			Agent:  run.Agent,
			Thread: run.Thread,
			Status: run.Status,
			Error:  run.Error,
		})
	}
	return out, nil
}

// WorkspaceRegistered reports whether a task agent is currently visible to the
// framework registry. The console uses this operational fact to distinguish a
// task record that merely exists on disk from one the running service can
// actually execute; it does not probe or construct the underlying agent.
func (s *Service) WorkspaceRegistered(name string) bool {
	_, ok := s.registry.Factory(name)
	return ok
}

// CheckStoreConfigCurrent compares the live operator configuration with the
// backend this process actually opened. It is exported inside coder for the
// product control endpoints that are routed outside the framework handler.
// Reload errors are fail-closed because an unreadable rotation file cannot
// prove that admission would still write the backend workers are draining.
func (s *Service) CheckStoreConfigCurrent() error {
	if s.currentStoreFingerprint == nil {
		return nil
	}
	current, err := s.currentStoreFingerprint()
	if err != nil {
		return fmt.Errorf("reload service store configuration: %w", err)
	}
	if current != s.store.fingerprint {
		return ErrServiceStoreConfigChanged
	}
	return nil
}

// Handler returns the authenticated REST/SSE handler. cmd/coder owns the
// network listener and shutdown lifecycle.
func (s *Service) Handler() http.Handler {
	handler := s.server.Handler()
	if s.controlPlaneOnly {
		framework := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Several x/serve operations are synchronous request-context work by
			// design: streaming runs/resumes, non-background approval resumes, and
			// non-background outcome reconciliation. That is appropriate for an
			// embedded service but would punch a hole through coder's explicit
			// split-plane mode: the control plane would still construct a coding
			// agent and run shell tools merely because the caller chose one of those
			// compatibility shapes. Durable queue admission remains available for
			// runs, background resumes and background reconciles, so reject only
			// non-distributable execution and keep thread, approval projection,
			// polling and cancellation operations intact.
			if controlPlaneExecutionEndpoint(r) != "" {
				// Authenticate before resume classification can inspect up to the
				// bounded JSON body. Otherwise even a rejected request would give an
				// unauthenticated caller a small memory/CPU amplification primitive.
				if !validOperatorBearer(r, s.token) {
					w.Header().Set("WWW-Authenticate", `Bearer realm="coder"`)
					http.Error(w, "missing or invalid operator bearer token", http.StatusUnauthorized)
					return
				}
				if controlPlaneDirectExecution(r) {
					message := "control-plane service does not execute coding workflows in request context; submit background work to independent coder worker processes"
					if controlPlaneExecutionEndpoint(r) == "reconcile" {
						message = "control-plane service does not reconcile outcome-unknown effects in request context; submit a background reconcile to independent coder worker processes"
					}
					http.Error(w, message, http.StatusConflict)
					return
				}
			}
			framework.ServeHTTP(w, r)
		})
	}
	guarded := handler
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Framework POSTs are the durable write/admission surface in coder's
		// REST-only deployment (thread creation, runs, resume, reconcile, steer
		// and fork). After store rotation those writes must stop even though
		// already queued rows in this process's old backend are allowed to
		// drain. Authenticate before consulting the filesystem so the guard is
		// not an unauthenticated rotation oracle. Cancellation intentionally
		// remains available because it is part of draining old work safely.
		if frameworkStoreMutation(r) {
			if !validOperatorBearer(r, s.token) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="coder"`)
				http.Error(w, "missing or invalid operator bearer token", http.StatusUnauthorized)
				return
			}
			if err := s.CheckStoreConfigCurrent(); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
		}
		guarded.ServeHTTP(w, r)
	})
}

// frameworkStoreMutation conservatively treats every POST under the decoded
// /v1 namespace as a durable write. coder enables only the REST surface today;
// its POST routes are exactly creation/admission/mutation endpoints. Matching
// the first segment after unescaping prevents spellings such as /%761/threads
// from bypassing the guard through ServeMux's decoded fixed-segment matching.
func frameworkStoreMutation(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, "/") {
		return false
	}
	first, _, _ := strings.Cut(strings.TrimPrefix(escaped, "/"), "/")
	first, err := url.PathUnescape(first)
	return err == nil && first == "v1"
}

func validOperatorBearer(r *http.Request, token string) bool {
	expected := "Bearer " + token
	got := r.Header.Get("Authorization")
	return len(got) == len(expected) && subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func controlPlaneExecutionEndpoint(r *http.Request) string {
	if r.Method != http.MethodPost {
		return ""
	}
	// Match the same one-segment thread id shape as the framework ServeMux.
	// Split the escaped path before decoding because coder thread ids contain
	// slashes encoded as %2F: those slashes belong inside the wildcard segment,
	// while literal extra slashes mean the request is not one of these routes.
	// Each raw segment is then decoded individually because ServeMux compares
	// fixed segments after unescaping; an operator-visible spelling such as
	// r%75ns is therefore still the runs endpoint and must not bypass the
	// split-plane guard.
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, "/") {
		return ""
	}
	rawParts := strings.Split(strings.TrimPrefix(escaped, "/"), "/")
	if len(rawParts) != 4 {
		return ""
	}
	parts := make([]string, len(rawParts))
	for i, raw := range rawParts {
		part, err := url.PathUnescape(raw)
		if err != nil {
			return ""
		}
		parts[i] = part
	}
	if parts[0] != "v1" || parts[1] != "threads" || parts[2] == "" {
		return ""
	}
	switch parts[3] {
	case "runs", "resume", "reconcile":
		return parts[3]
	default:
		return ""
	}
}

func controlPlaneDirectExecution(r *http.Request) bool {
	endpoint := controlPlaneExecutionEndpoint(r)
	if endpoint == "" {
		return false
	}
	switch endpoint {
	case "runs":
		// Non-streaming runs are queued even when the caller waits for the
		// result, so only the streaming request-context shape executes locally.
		return r.URL.Query().Get("stream") == "true"
	case "resume":
		// x/serve has two resume shapes: background admission writes durable
		// queue input, while the default compatibility shape synchronously calls
		// Resume in the HTTP request. The latter is indistinguishable from worker
		// execution at the security boundary because the coding workflow may run
		// shell tools immediately after the answer is written. When background
		// is set, stream=true is not an execution bypass either: x/serve rejects
		// that mutually exclusive combination before invoking the agent.
		return !backgroundFlagInRequest(r)
	case "reconcile":
		// Reconcile has the same two lifecycle shapes as resume after the
		// framework's queued-reconcile slice: a compatibility request without
		// background=true writes the verdict and continues the workflow in the
		// HTTP request, while background admission leaves the composite
		// verdict-write-plus-continuation in the shared durable queue. Only the
		// latter may cross coder's split control plane.
		return !backgroundFlagInRequest(r)
	default:
		return false
	}
}

const controlPlaneBackgroundBodyLimit = 4 << 20

// backgroundFlagInRequest recognizes the framework's two interchangeable
// background spellings for durable resume/reconcile admission. It reads only a
// bounded copy and restores the exact bytes because this middleware is a
// routing guard, not the request decoder: x/serve must still enforce the real
// schema and size limits on the operator's original body.
func backgroundFlagInRequest(r *http.Request) bool {
	if r.URL.Query().Get("background") == "true" {
		return true
	}
	if r.Body == nil {
		return false
	}
	// A query-only product check would reject valid durable admissions because
	// the console sends background in JSON. Bodies larger than x/serve's 4 MiB
	// request limit cannot lead to execution even when passed through; treating
	// them as non-background is fail-closed and avoids unbounded middleware
	// memory use.
	body, err := io.ReadAll(io.LimitReader(r.Body, controlPlaneBackgroundBodyLimit+1))
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil || len(body) > controlPlaneBackgroundBodyLimit {
		return false
	}
	var request struct {
		Background bool `json:"background"`
	}
	// Decode only the first JSON object, matching x/serve's decoder instead of
	// inventing a stricter whole-body contract in this security guard. Trailing
	// bytes remain the framework decoder's responsibility after the exact body
	// is restored; they cannot turn synchronous execution into background work
	// here because only the object x/serve actually interprets is inspected.
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&request); err != nil {
		return false
	}
	return request.Background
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

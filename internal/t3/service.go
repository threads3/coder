package t3

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"sync"
	"time"

	"github.com/threads3/threads3/agent"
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
	server    *serve.Server
	store     *ServiceStore
	factories []*workspaceAgentFactory
}

type workspaceAgentFactory struct {
	cfg    Config
	name   string
	lock   func(context.Context) (func() error, error)
	reload func(context.Context) (Config, error)
	store  log.Store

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
		return lockedWorkspaceAgent{Agent: a, lock: f.lock}, nil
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
		return lockedWorkspaceAgent{Agent: a, lock: f.lock}, nil
	}
	if f.a != nil {
		// Do not close a superseded agent immediately: an operation that already
		// received it may still be unwinding. Retire it until service shutdown;
		// new operations nevertheless use the tightened/current construction.
		f.retired = append(f.retired, f.a)
	}
	f.a, f.key = built, key
	f.mu.Unlock()
	return lockedWorkspaceAgent{Agent: built, lock: f.lock}, nil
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
	lock func(context.Context) (func() error, error)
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
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Resume(ctx context.Context, thread string, answers map[string]any) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Resume(ctx, thread, answers)
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Reconcile(ctx context.Context, thread, key string, verdict durable.Verdict) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Reconcile(ctx, thread, key, verdict)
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
	return a.lockedStream(ctx, func() iter.Seq2[agent.Event, error] {
		return a.Agent.Stream(ctx, thread, in)
	})
}

func (a lockedWorkspaceAgent) StreamFrom(ctx context.Context, thread string, in agent.Input, from int64) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, func() iter.Seq2[agent.Event, error] {
		return a.Agent.StreamFrom(ctx, thread, in, from)
	})
}

func (a lockedWorkspaceAgent) ResumeStream(ctx context.Context, thread string, answers map[string]any) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, func() iter.Seq2[agent.Event, error] {
		return a.Agent.ResumeStream(ctx, thread, answers)
	})
}

func (a lockedWorkspaceAgent) ResumeStreamFrom(ctx context.Context, thread string, answers map[string]any, from int64) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, func() iter.Seq2[agent.Event, error] {
		return a.Agent.ResumeStreamFrom(ctx, thread, answers, from)
	})
}

// lockedStream keeps the checkout lock for the entire lifetime of the event
// iterator, not merely until the iterator object is constructed. Releasing at
// construction would leave almost all shell/file execution unprotected because
// agent streams are lazy.
func (a lockedWorkspaceAgent) lockedStream(ctx context.Context, start func() iter.Seq2[agent.Event, error]) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		unlock, err := a.acquireLock(ctx)
		if err != nil {
			yield(agent.Event{}, err)
			return
		}
		stopped := false
		for event, err := range start() {
			if !yield(event, err) {
				stopped = true
				break
			}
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
	fail := func(err error) (*Service, error) {
		_ = cfg.Store.Close()
		return nil, err
	}
	if cfg.Token == "" {
		return fail(errors.New("service bearer token is required"))
	}
	registry := serve.NewRegistry()
	bindings := map[string]string{}
	factories := make([]*workspaceAgentFactory, 0, len(workspaces))
	for _, workspace := range workspaces {
		if workspace.Name == "" {
			return fail(errors.New("service workspace agent name is required"))
		}
		if _, exists := bindings[workspace.Name]; exists {
			return fail(fmt.Errorf("duplicate service workspace agent %q", workspace.Name))
		}
		agentCfg := workspace.Config
		if agentCfg.Workdir == "" {
			return fail(fmt.Errorf("service workspace %q has no workdir", workspace.Name))
		}
		if agentCfg.SessionStorePath != "" {
			return fail(fmt.Errorf("service workspace %q must use the service store object, not a private store path", workspace.Name))
		}
		// Every workspace agent writes to the same SQL log as the service
		// kernel. x/code still receives the shared store explicitly; this is
		// what turns on its fail-closed validation for untagged threads rather
		// than treating missing workspace metadata as legacy terminal state.
		agentCfg.SessionStore = cfg.Store.Threads
		if workspace.Lock == nil {
			return fail(fmt.Errorf("service workspace %q has no execution lock", workspace.Name))
		}
		factory := &workspaceAgentFactory{cfg: agentCfg, name: workspace.Name, lock: workspace.Lock, reload: workspace.Reload, store: cfg.Store.Threads}
		factories = append(factories, factory)
		bindings[workspace.Name] = agentCfg.Workdir
		registry.RegisterInfo(serve.AgentInfo{
			Name:         workspace.Name,
			Description:  "coder workspace " + agentCfg.Workdir,
			Capabilities: []string{"coding", "workspace"},
		}, factory.build)
	}
	server, err := serve.New(serve.Config{
		Agents:  registry,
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
			workdir, ok := bindings[agentName]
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
	return &Service{server: server, store: cfg.Store, factories: factories}, nil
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
	var err error
	if s.server != nil {
		err = s.server.Close()
	}
	for _, factory := range s.factories {
		err = errors.Join(err, factory.close())
	}
	if s.store != nil {
		err = errors.Join(err, s.store.Close())
	}
	return err
}

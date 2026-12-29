package t3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	// serviceWorkerHeartbeatInterval is frequent enough for a console to notice
	// scan-based registration within ordinary operator latency, while still only
	// writing two small SQL statements per worker every couple of seconds.
	serviceWorkerHeartbeatInterval = 2 * time.Second
	// serviceWorkerHeartbeatTimeout bounds one network SQL directory write. A
	// hanging database must not make Service.Close wait forever behind the
	// heartbeat goroutine before it can cancel execution workers.
	serviceWorkerHeartbeatTimeout = 5 * time.Second

	// Service workspace metadata keys are deliberately simple because the
	// metadata object is already scoped to one coder capability. `thread` is
	// the immutable canonical root used to prove that the capability really is
	// the named service task; `active_thread` is the current fork-aware input
	// target and may change when the operator explicitly forks the task. The
	// distinction prevents a fork from either looking like borrowed-thread
	// evidence or leaving later revisions pinned to the pre-fork conversation.
	ServiceWorkspaceMetadataThread         = "thread"
	ServiceWorkspaceMetadataActiveThread   = "active_thread"
	ServiceWorkspaceMetadataRepository     = "repository"
	ServiceWorkspaceMetadataWorkspace      = "workspace"
	ServiceWorkspaceMetadataInPlace        = "in_place"
	ServiceWorkspaceMetadataSessionBackend = "session_backend"
	ServiceWorkspaceMetadataIssueURL       = "issue_url"
	ServiceWorkspaceMetadataIssueRepo      = "issue_repository"
	ServiceWorkspaceMetadataIssueNumber    = "issue_number"
	ServiceWorkspaceMetadataIssueTitle     = "issue_title"
	ServiceWorkspaceMetadataOpeningTitle   = "opening_title"
	ServiceWorkspaceMetadataBranchSource   = "branch_source_task"
	ServiceWorkspaceMetadataBranchBoundary = "branch_boundary_entry"
	// ServiceWorkspaceMetadataMigrationRetained marks a heartbeat row for a
	// checkout whose admission registration has already migrated away. The row
	// is scan evidence for an explicit reverse migration, not ordinary routing
	// constructibility.
	ServiceWorkspaceMetadataMigrationRetained = "migration_retained"
	// ServiceWorkspaceMetadataAdmissionPlacement records where new input is
	// routed while the retained checkout remains available only for drain and
	// reverse-migration evidence.
	ServiceWorkspaceMetadataAdmissionPlacement = "admission_placement"

	maxServiceWorkspaceMetadataEntries = 32
	maxServiceWorkspaceMetadataKey     = 64
	// ServiceWorkspaceMetadataValueLimit is exported inside coder so the scan
	// metadata builder can omit unusually long display fields instead of making
	// an otherwise valid workspace unregistrable. The canonical thread itself
	// is already bounded much lower by workspace record validation.
	ServiceWorkspaceMetadataValueLimit = 1024

	// These mirror the exact pinned threads3 SQL heartbeat bounds, which are
	// intentionally unexported framework implementation details. Coder uses
	// them only to degrade oversized inventories deterministically before the
	// database write; the SQL queue remains the authoritative validator.
	serviceWorkerHeartbeatMaxAgents = 1024
	serviceWorkerHeartbeatMaxBytes  = 512 * 1024
)

// ServiceWorkspace is one coding workspace exported through the service. The
// name is the public agent name; Config.Workdir is also the security binding
// written into every service-created thread.
type ServiceWorkspace struct {
	Name   string
	Config Config
	// Metadata is a small product-owned string map published with the worker
	// capability heartbeat. It is intended for non-secret display and routing
	// facts such as the canonical service thread and current fork-aware input
	// thread. Policy and secrets still do not belong here: local reload remains
	// authoritative, and heartbeat data is operational evidence rather than an
	// enforcement boundary. Do not store
	// credentials, local tokens, or large content here: the object is plaintext
	// operational SQL data shared by every control plane and worker in the
	// service store scope.
	Metadata map[string]string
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
	// WorkerHeartbeatInterval controls how often an execution-capable service
	// process republishes its worker capability snapshot. The zero value uses a
	// small production default; tests shorten it instead of relying on wall-clock
	// sleeps. Directory publication is operational evidence only and never gates
	// queue execution.
	WorkerHeartbeatInterval time.Duration
	// WorkerHeartbeatTimeout bounds one directory snapshot write after the
	// publication lock is acquired. The zero value uses the production default;
	// tests shorten it so contention ordering does not require multi-second
	// sleeps. Keeping the timeout immutable on Service avoids a global mutable
	// test hook and keeps concurrent services independent.
	WorkerHeartbeatTimeout time.Duration
}

// Service owns the x/serve kernel plus every lazily constructed workspace
// agent. It deliberately does not expose the framework server type outside
// internal/t3, preserving coder's rule that this package is the only x/*
// boundary.
type Service struct {
	server       *serve.Server
	registry     *serve.Registry
	store        *ServiceStore
	forkReceipts forkReceiptCache
	// controlPlaneOnly records the explicit zero-worker product mode. x/serve
	// uses the same flag to stop queue consumers; coder additionally needs it
	// at the HTTP edge to choose the split-plane rejection wording and worker
	// heartbeat behavior; request-context execution is rejected in every mode
	// because migration drain cannot observe it.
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

	// workerID is a random process-instance label used only for operational
	// discovery. It is deliberately not the stable placement key: several worker
	// processes may serve one execution domain, while placement identity itself
	// must survive process restarts so queued rows remain routable.
	workerID string
	// workerHeartbeatInterval is copied from config before the heartbeat
	// goroutine starts. Cancellation and completion are tracked explicitly so
	// Service.Close cannot close the SQL store while a directory write is still
	// using it.
	workerHeartbeatInterval time.Duration
	workerHeartbeatTimeout  time.Duration
	heartbeatCancel         context.CancelFunc
	heartbeatDone           chan struct{}
	// heartbeatPublishMu serializes snapshot construction and the SQL upsert.
	// Both halves must be inside the same critical section: a background writer
	// may otherwise build pre-cutover metadata, wait behind a synchronous
	// migration publication, and then overwrite the newer row with stale bytes.
	heartbeatPublishMu sync.Mutex
	heartbeatMu        sync.RWMutex
	heartbeatErr       string
	heartbeatErrAt     time.Time

	bindingsMu        sync.RWMutex
	bindings          map[string]string
	workspaceMetadata map[string]map[string]string
	// scanInitialized/scanConstructible are the worker's most recent complete
	// inventory observation. Registration intentionally remains immutable so
	// already queued rows can drain, but a deleted workspace must not keep
	// advertising future constructibility merely because its process-local
	// factory is still retained for that drain. The zero value means no scan has
	// completed (as in statically constructed tests/services) and does not
	// filter the catalog.
	scanInitialized   bool
	scanConstructible map[string]bool
	// admissionRetargets records tasks whose durable assignment completed migration
	// away from this execution domain while their local factory must remain registered
	// for already admitted drain rows. The retargeted registration is admission
	// routing metadata only; it is deliberately hidden from heartbeat constructibility.
	admissionRetargets map[string]string

	// Remote synchronization is separate from heartbeat publication: a pure
	// control plane publishes no execution capability, but it must still import
	// placement-bound advertisements before it can validate and enqueue work
	// for those remote workspaces. The loop is best-effort because discovery
	// itself remains available even when one malformed or conflicting row cannot
	// be converted into an admission entry.
	remoteCancel context.CancelFunc
	remoteDone   chan struct{}
	remoteSyncMu sync.Mutex
	// Migration reconciliation is a tiny control loop over durable compare-and-
	// swap rows. It runs independently of console polling so restart/cancellation
	// and the final routing-authority transition cannot strand an otherwise
	// completed checkout transport.
	migrationCancel context.CancelFunc
	migrationDone   chan struct{}
	// Operator-message admission is the chat-first counterpart of migration
	// reconciliation: browser input is durable before acknowledgement, then a
	// small controller moves it into the framework queue only at a real input
	// boundary. The loop is safe to run in every service process because row
	// claims are SQL compare-and-swaps rather than process-local ownership.
	operatorMessageCancel context.CancelFunc
	operatorMessageDone   chan struct{}
	// operatorMessageAdmissionMu serializes scans inside one process. SQL
	// claims remain the cross-process authority; the mutex exists so the
	// synchronous admission attempt made immediately after a browser insert
	// cannot lose a race to the background ticker merely because both scans
	// started in the same process.
	operatorMessageAdmissionMu sync.Mutex
	// migrationLifecycleMu serializes operator lifecycle decisions inside one
	// service process. SQL compare-and-swap remains the cross-process authority,
	// but migration start/cancel/retry and placement decommission otherwise form
	// a reciprocal-check race even when their individual row transitions are
	// correct. Keeping the ordering primitive here avoids mixing product policy
	// into the framework's assignment table.
	migrationLifecycleMu sync.Mutex
	// Durable assignment rows—not a process-local denial map—are the migration
	// tombstone authority. Keeping that state in memory would make control-plane
	// restart a silent amnesia boundary, so synchronization below consults the
	// SQL lifecycle row before every import.
	remoteMu sync.RWMutex
	// remoteSnapshots is the newest successfully parsed worker-directory view
	// of each remote capability. It is deliberately process-local display and
	// routing evidence, not admission authority: only the registry decides
	// whether input may be admitted. Keeping the snapshot lets read-only
	// console inspection survive a graceful heartbeat-row removal in the same
	// way admission registration already survives a worker restart.
	remoteSnapshots map[string]ServiceRemoteWorkspace
	remoteErr       string
	remoteErrAt     time.Time

	factoriesMu      sync.Mutex
	factories        []*workspaceAgentFactory
	lifecycleMu      sync.Mutex
	closed           bool
	reflections      chan func(context.Context)
	reflectionCancel context.CancelFunc
	reflectionDone   chan struct{}
}

// ThreadStore exposes the service-owned shared conversation log for internal
// product preflights that must inspect exactly the backend already injected
// into this process. It is not a mutation facade: callers receive the same
// read/scan capabilities as the service, while ownership and execution remain
// governed by the agent/durable layer.
func (s *Service) ThreadStore() log.Store {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.Threads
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

// ErrServiceSteeringRemoteWorkspace means the durable assignment for a task is
// owned by another execution domain. Direct steering writes cannot be proxied
// through this process's local factory without violating worker routing, so v0
// fails closed instead of writing the wrong checkout's thread.
var ErrServiceSteeringRemoteWorkspace = errors.New("steering requires the owning local worker; remote workspace steering is not durable yet")

type workspaceAgentFactory struct {
	memoryTurn func(MemoryTask, string, Config)
	cfg        Config
	name       string
	lock       func(context.Context) (func() error, error)
	reload     func(context.Context) (Config, error)
	observe    func(context.Context, string, Result)
	store      log.Store
	snapshots  *ServiceTurnSnapshotStore
	logs       *serviceModelLogs
	steering   agent.Middleware
	replies    agent.Middleware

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
	cfg.memory = f.cfg.memory
	return cfg, nil
}

// configRevision identifies the operator-controlled agent construction inputs
// that may change while the service is running. Today the persisted mutable
// input is ApprovalMode; Model is included because both are durable session
// settings and rebuilding on either change keeps the comparison honest if a
// future /model persistence path is added. Launch-time policy, budget and
// workspace bindings are immutable by product design. The model configuration
// fingerprint rides along because rotating a key or editing an endpoint in
// models.json must rebuild agents even when the provider:model spec itself is
// unchanged; a missing or unreadable file fingerprints empty, matching the
// resolution fallback exactly.
func configRevision(cfg Config) string {
	return cfg.Model + "\x00" + cfg.ApprovalMode + "\x00" + modelConfigFingerprint(cfg.ConfigDir)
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
		return f.locked(a, cfg), nil
	}
	f.mu.Unlock()

	mode, err := code.ParseApprovalMode(cfg.ApprovalMode)
	if err != nil {
		return nil, err
	}
	built, err := buildCodingAgent(cfg, cfg.Model, mode, f.steering, f.replies)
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
		return f.locked(a, cfg), nil
	}
	if f.a != nil {
		// Do not close a superseded agent immediately: an operation that already
		// received it may still be unwinding. Retire it until service shutdown;
		// new operations nevertheless use the tightened/current construction.
		f.retired = append(f.retired, f.a)
	}
	f.a, f.key = built, key
	f.mu.Unlock()
	return f.locked(built, cfg), nil
}

func (f *workspaceAgentFactory) locked(a *code.Agent, cfg Config) lockedWorkspaceAgent {
	return lockedWorkspaceAgent{Agent: a, lock: f.lock, observe: f.observe, snapshots: f.snapshots,
		afterTurn: func(thread, boundary string) {
			if f.memoryTurn != nil {
				f.memoryTurn(MemoryTask{ID: f.name, Thread: thread}, boundary, cfg)
			}
		},
		logs: f.logs, task: f.name, workdir: cfg.Workdir, threads: f.store}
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
	afterTurn func(string, string)
	lock      func(context.Context) (func() error, error)
	observe   func(context.Context, string, Result)
	snapshots *ServiceTurnSnapshotStore
	logs      *serviceModelLogs
	task      string
	workdir   string
	threads   log.Store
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
		result, runErr = a.Agent.Invoke(a.withModelLogs(ctx, thread), thread, in)
		a.observeResult(ctx, thread, result)
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Resume(ctx context.Context, thread string, answers map[string]any) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Resume(a.withModelLogs(ctx, thread), thread, answers)
		a.observeResult(ctx, thread, result)
		return runErr
	})
	return result, err
}

func (a lockedWorkspaceAgent) Reconcile(ctx context.Context, thread, key string, verdict durable.Verdict) (result *agent.Result, err error) {
	err = a.withLock(ctx, func() error {
		var runErr error
		result, runErr = a.Agent.Reconcile(a.withModelLogs(ctx, thread), thread, key, verdict)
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
		return a.Agent.Stream(a.withModelLogs(ctx, thread), thread, in)
	})
}

func (a lockedWorkspaceAgent) StreamFrom(ctx context.Context, thread string, in agent.Input, from int64) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.StreamFrom(a.withModelLogs(ctx, thread), thread, in, from)
	})
}

func (a lockedWorkspaceAgent) ResumeStream(ctx context.Context, thread string, answers map[string]any) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.ResumeStream(a.withModelLogs(ctx, thread), thread, answers)
	})
}

func (a lockedWorkspaceAgent) ResumeStreamFrom(ctx context.Context, thread string, answers map[string]any, from int64) iter.Seq2[agent.Event, error] {
	return a.lockedStream(ctx, thread, func() iter.Seq2[agent.Event, error] {
		return a.Agent.ResumeStreamFrom(a.withModelLogs(ctx, thread), thread, answers, from)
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
		if !stopped && terminal {
			a.observeTerminalResult(ctx, thread, observed)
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
	if r == nil {
		return
	}
	if observed, ok := observedServiceResult(r); ok {
		a.observeTerminalResult(ctx, thread, observed)
	}
}

// observeTerminalResult records branchable file state before invoking the
// host's artifact hook. Both operations remain inside the workspace lock, and
// both are best-effort observers: the durable agent result is already
// authoritative, so snapshot/artifact failure must never rewrite a successful
// model turn into an execution failure.
func (a lockedWorkspaceAgent) observeTerminalResult(ctx context.Context, thread string, observed Result) {
	if observed.Status == Completed {
		a.captureTurnSnapshot(ctx, thread)
	}
	if a.observe != nil {
		a.observe(ctx, thread, observed)
	}
}

// captureTurnSnapshot creates the post-turn whole-worktree checkpoint used by
// branch-from-reply. The lookup/record table is product metadata; the immutable
// Git object remains local execution evidence. Errors are recorded when a
// boundary is known, but otherwise deliberately only make branching
// unavailable: this observer runs after durable execution and cannot honestly
// turn its own storage problem into a model/workflow failure.
func (a lockedWorkspaceAgent) captureTurnSnapshot(ctx context.Context, thread string) {
	if a.snapshots == nil || a.threads == nil || a.task == "" || a.workdir == "" {
		return
	}
	// agent.Result deliberately hides internal input waits from Pending. The
	// durable thread projection is therefore the authority here: after a
	// completed invocation exactly one unresolved agent/input await should be
	// present on the active branch. The caller still holds the workspace lock,
	// so cancellation of the invoking run must not turn this terminal observation
	// into a missing snapshot merely because the operator or service is shutting
	// down at the same moment.
	snapshotCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	state, err := readThread(snapshotCtx, a.threads, thread)
	if err != nil {
		return
	}
	inputKey := ""
	for key := range state.awaits {
		if !strings.HasPrefix(key, "agent/input/") {
			continue
		}
		if inputKey != "" {
			return
		}
		inputKey = key
	}
	if inputKey == "" {
		return
	}
	boundary := state.awaitEntries[inputKey]
	if boundary == "" {
		return
	}
	if a.afterTurn != nil {
		defer a.afterTurn(thread, boundary)
	}
	if existing, err := a.snapshots.Lookup(snapshotCtx, a.task, boundary); err == nil && existing.Checkpoint != "" {
		return
	}
	record := ServiceTurnSnapshot{Task: a.task, Thread: thread, BoundaryEntry: boundary}
	checkpoint, err := code.CreateCheckpoint(snapshotCtx, a.workdir, "after completed input "+boundary)
	if err != nil {
		record.Error = truncateServiceTurnSnapshotError(err.Error())
	} else {
		record.Checkpoint = checkpoint.ID
	}
	_ = a.snapshots.Record(snapshotCtx, record)
}

// ServiceTranscript is one cursor-respecting reconstruction of committed tool
// evidence. Cursors map thread IDs to the next unread log sequence; they are
// artifact metadata rather than framework execution state, so a crash before
// the artifact write naturally causes the same entries to be reconstructed
// again while a successful write is never double-counted as a fresh rerun.
type ServiceTranscript struct {
	WithheldTestClaim bool
	Calls             []ToolCall
	Cursors           map[string]int64
	// FinalText is the newest assistant answer text visible in the scanned
	// root-thread portion. Evidence auditing needs it because the run-result
	// text alone cannot represent operator-chat service runs: the answer that
	// makes completion claims is a durable transcript fact, not a property of
	// whichever invocation happened to terminate last (C07). Only root-thread
	// messages qualify — delegated subtask narration is implementation
	// detail, never the operator-facing completion claim.
	FinalText string
}

// ServiceTranscriptOptions controls evidence projection over durable service
// history. It does not change the conversation itself; it only decides which
// committed messages may count as fresh validation evidence for the workspace
// currently being reviewed.
type ServiceTranscriptOptions struct {
	// InheritedForkBoundary is the immutable source-input boundary copied into a
	// coder branch thread. log.Fork copies the parent turn's already committed
	// entries into the branch conversation so the model has continuity, but
	// those tool calls did not execute in the branch workspace after the fork.
	// Treating them as current evidence would let an inherited pass mask a
	// failing rerun in the branch. The boundary is explicit rather than merely
	// "this is a fork" because a later same-workspace /fork continuation copies
	// valid branch-local execution too: entries before this boundary are
	// inherited source evidence, while entries after it remain branch evidence
	// even when copied again. Ordinary non-branch tasks leave it empty.
	InheritedForkBoundary string
}

// ReadServiceTranscript reconstructs newly committed tool-use/result pairs in
// one service thread and its delegated child threads. Messages are read in log
// order within each thread; transcript.observe pairs repeated provider call IDs
// by ordered use/result matching. Child threads are limited to the durable
// /task/ and /async/ namespaces under the canonical root rather than any
// operator-created sibling thread.
func ReadServiceTranscript(ctx context.Context, store log.Store, rootThread string, cursors map[string]int64) (ServiceTranscript, error) {
	return ReadServiceTranscriptWithOptions(ctx, store, rootThread, cursors, ServiceTranscriptOptions{})
}

// ReadServiceTranscriptWithOptions is the explicit evidence-projection form of
// ReadServiceTranscript. Keeping the option at this boundary prevents branch
// provenance in workspace.json from being confused with generic fork semantics:
// only the caller that knows the workspace was materialized as a branch may ask
// for inherited copied history to be excluded.
func ReadServiceTranscriptWithOptions(ctx context.Context, store log.Store, rootThread string, cursors map[string]int64, options ServiceTranscriptOptions) (ServiceTranscript, error) {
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
	withheldTestClaim := false
	finalText := ""
	// Forks copy already committed entries with their immutable entry IDs. The
	// artifact cursor for the source thread is sequence-based and therefore does
	// not automatically apply to the fork's fresh sequence numbers. Reconstruct
	// the consumed-ID set once and skip those copies here; otherwise the first
	// post-fork artifact merge would treat an old copied test pass as a fresh
	// execution in the fork and could hide a failing rerun of the same command.
	consumedEntries := map[string]bool{}
	for cursorThread, cursor := range cursors {
		if cursor <= 0 {
			continue
		}
		h, err := store.Open(ctx, cursorThread, log.ReadOnly)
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
		if cursor > int64(len(entries)) {
			cursor = int64(len(entries))
		}
		for _, entry := range entries[:cursor] {
			consumedEntries[entry.ID] = true
		}
	}
	next := make(map[string]int64, len(ids))
	for _, id := range ids {
		h, err := store.Open(ctx, id, log.ReadOnly)
		if errors.Is(err, log.ErrNotFound) {
			continue
		}
		if err != nil {
			return ServiceTranscript{}, err
		}
		header := h.Header()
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
		if options.InheritedForkBoundary != "" && id == rootThread {
			if header.Parent == "" {
				return ServiceTranscript{}, fmt.Errorf("branch evidence thread %s is missing fork provenance", id)
			}
			forkEnd := int64(-1)
			for index, entry := range entries {
				if entry.ID == options.InheritedForkBoundary {
					forkEnd = int64(index + 1)
					break
				}
			}
			if forkEnd < 0 {
				return ServiceTranscript{}, fmt.Errorf("branch evidence thread %s does not contain inherited fork boundary %s", id, options.InheritedForkBoundary)
			}
			// The inherited source path is contiguous before the immutable input
			// boundary in every fork descendant. Starting after that boundary
			// excludes only source-turn context; post-boundary branch execution
			// remains visible even when no prior evidence artifact exists to
			// supply a cursor or when the branch conversation itself was forked
			// again as a same-workspace continuation.
			if start < forkEnd {
				start = forkEnd
			}
		}
		task := delegatedServiceTaskID(rootThread, id)
		for _, entry := range entries[start:] {
			if consumedEntries[entry.ID] {
				continue
			}
			if id == rootThread && acceptanceLog.Is(entry) {
				event, err := acceptanceLog.Decode(entry)
				if err != nil {
					return ServiceTranscript{}, err
				}
				withheldTestClaim = withheldTestClaim || event.WithheldTestClaim
			}
			if entry.Type != log.Message.Name() {
				continue
			}
			message, err := log.Message.Decode(entry)
			if err != nil {
				return ServiceTranscript{}, err
			}
			if id == rootThread && message.Role == schema.RoleAssistant {
				if text := serviceAssistantText(message); text != "" {
					finalText = text
				}
			}
			cp := message
			transcript.observe(agent.Event{Kind: agent.EventMessage, Task: task, Message: &cp})
		}
		next[id] = int64(len(entries))
	}
	return ServiceTranscript{Calls: append([]ToolCall(nil), transcript.calls...), Cursors: next, FinalText: finalText, WithheldTestClaim: withheldTestClaim}, nil
}

// serviceAssistantText concatenates the text blocks of one assistant message.
// Thinking and tool blocks are not answer text: claims are audited against
// what the operator was actually told.
func serviceAssistantText(message schema.Message) string {
	var out strings.Builder
	for _, block := range message.Content {
		if block.Type != schema.BlockText {
			continue
		}
		if out.Len() != 0 {
			out.WriteByte('\n')
		}
		out.WriteString(block.Text)
	}
	return strings.TrimSpace(out.String())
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

// ServiceWorkerAgent is the product-facing copy of one capability in a worker
// heartbeat. cmd/coder must not import x/serve, so the control API converts the
// framework record into these small JSON-ready types at the internal boundary.
type ServiceWorkerAgent struct {
	Name      string          `json:"name"`
	Placement string          `json:"placement,omitempty"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
}

// ServiceWorkerDirectoryEntry is one worker process advertisement visible
// through the shared service store. HeartbeatAt is evidence rather than proof
// of liveness; consumers decide freshness with their own tolerance because a
// crashed process can leave one retained row behind.
type ServiceWorkerDirectoryEntry struct {
	ID          string               `json:"id"`
	Placements  []string             `json:"placements"`
	Agents      []ServiceWorkerAgent `json:"agents"`
	HeartbeatAt time.Time            `json:"heartbeat_at"`
}

// ErrServiceWorkerDirectoryUnavailable means the injected queue does not
// implement the optional SQL worker-directory capability. Production service
// stores use SQLQueue and therefore support it; the sentinel keeps tests or
// custom embeddings honest instead of silently returning an empty fleet.
var ErrServiceWorkerDirectoryUnavailable = errors.New("service worker directory is unavailable for this queue")

type serviceWorkerHeartbeatQueue interface {
	HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	RemoveWorker(context.Context, string) error
}

type serviceWorkerDirectoryQueue interface {
	ListWorkers(context.Context) ([]serve.SQLWorkerDirectoryEntry, error)
}

// serviceWorkerAssignmentQueue is the optional durable lifecycle surface
// implemented by the framework SQL queue. It is separate from the directory
// interface deliberately: heartbeats are operational discovery evidence, while
// these rows are the compare-and-swap authority that decides whether a task
// identity may move between execution domains.
type serviceWorkerAssignmentQueue interface {
	WorkerAssignment(context.Context, string) (serve.SQLWorkerAssignment, error)
	ListWorkerAssignments(context.Context) ([]serve.SQLWorkerAssignment, error)
	EnsureWorkerAssignment(context.Context, string, string) (serve.SQLWorkerAssignment, error)
	MigrateWorkerAssignment(context.Context, string, string, string) (serve.SQLWorkerAssignment, error)
	BeginWorkerAssignmentMigration(context.Context, string, string) (serve.SQLWorkerAssignment, error)
	CompleteWorkerAssignmentMigration(context.Context, string, string, string) (serve.SQLWorkerAssignment, error)
	AbortWorkerAssignmentMigration(context.Context, string, string) (serve.SQLWorkerAssignment, error)
	ReinstateWorkerAssignment(context.Context, string, string) (serve.SQLWorkerAssignment, error)
	RevokeWorkerAssignment(context.Context, string) (serve.SQLWorkerAssignment, error)
}

// ServiceWorkerAssignment is the product-facing copy of one durable routing
// lifecycle row. It is scheduling authority only: it neither proves that a
// worker is alive nor copies the checkout/artifacts that make the task
// constructible in its placement domain.
type ServiceWorkerAssignment struct {
	Agent     string    `json:"agent"`
	Placement string    `json:"placement,omitempty"`
	State     string    `json:"state"`
	Revision  int64     `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const (
	// ServiceWorkerAssignmentActive and ServiceWorkerAssignmentRevoked mirror
	// the framework's durable states without letting cmd/coder import x/serve.
	ServiceWorkerAssignmentActive    = serve.SQLWorkerAssignmentActive
	ServiceWorkerAssignmentRevoked   = serve.SQLWorkerAssignmentRevoked
	ServiceWorkerAssignmentMigrating = serve.SQLWorkerAssignmentMigrating
)

var (
	// ErrServiceWorkerAssignmentUnavailable means the injected queue is not a
	// lifecycle-capable SQL queue. Remote admission fails closed in that case
	// because process-local registration alone is no longer accepted as routing
	// authority across control-plane restarts.
	ErrServiceWorkerAssignmentUnavailable = errors.New("service worker assignment lifecycle is unavailable for this queue")
	// These aliases preserve exact errors.Is identity with the framework
	// sentinels while keeping coder's x/serve import inside internal/t3.
	ErrServiceWorkerAssignmentNotFound  = serve.ErrWorkerAssignmentNotFound
	ErrServiceWorkerAssignmentConflict  = serve.ErrWorkerAssignmentConflict
	ErrServiceWorkerAssignmentRevoked   = serve.ErrWorkerAssignmentRevoked
	ErrServiceWorkerAssignmentMigrating = serve.ErrWorkerAssignmentMigrating
	// ErrServiceWorkerAssignmentTargetNotAdvertised rejects migration or
	// reinstatement to a placement that has not advertised this exact task in a
	// worker heartbeat. Durable metadata migration must never be mistaken for
	// checkout materialization: the target domain must already prove that it
	// scanned the same task identity before routing authority may move.
	ErrServiceWorkerAssignmentTargetNotAdvertised = errors.New("target execution domain has not advertised this workspace")
	// ErrServiceWorkerAssignmentInvalidPlacement mirrors the framework's
	// portable placement-key contract at the product boundary so HTTP callers
	// receive a client error instead of an opaque storage failure.
	ErrServiceWorkerAssignmentInvalidPlacement = errors.New("invalid worker assignment placement")
)

func convertServiceWorkerAssignment(in serve.SQLWorkerAssignment) ServiceWorkerAssignment {
	return ServiceWorkerAssignment{
		Agent:     in.Agent,
		Placement: in.Placement,
		State:     in.State,
		Revision:  in.Revision,
		CreatedAt: in.CreatedAt,
		UpdatedAt: in.UpdatedAt,
	}
}

func (s *Service) workerAssignments() (serviceWorkerAssignmentQueue, error) {
	queue, ok := s.store.Queue.(serviceWorkerAssignmentQueue)
	if !ok {
		return nil, ErrServiceWorkerAssignmentUnavailable
	}
	return queue, nil
}

// WorkerAssignment reads the durable lifecycle row for one task. A missing row
// means the task identity has never been assigned or retired; it is different
// from a revoked tombstone, whose empty placement still forbids rediscovery.
func (s *Service) WorkerAssignment(ctx context.Context, agent string) (ServiceWorkerAssignment, error) {
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.WorkerAssignment(ctx, agent)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	return convertServiceWorkerAssignment(assignment), nil
}

// ListWorkerAssignments exposes every lifecycle row in this service scope.
// Console projections need revoked rows as well as active rows because cleanup
// can intentionally delete local task metadata while its remote-routing
// tombstone must remain visible and explain why rediscovery is suppressed.
func (s *Service) ListWorkerAssignments(ctx context.Context) ([]ServiceWorkerAssignment, error) {
	queue, err := s.workerAssignments()
	if err != nil {
		return nil, err
	}
	rows, err := queue.ListWorkerAssignments(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ServiceWorkerAssignment, 0, len(rows))
	for _, row := range rows {
		out = append(out, convertServiceWorkerAssignment(row))
	}
	return out, nil
}

// validateServiceWorkerAssignmentPlacement mirrors the framework placement-key
// contract. The byte budget is intentional (not characters): placement is an
// exact SQL equality token, unlike the separately character-bounded queue
// scope used for the shared service namespace.
func validateServiceWorkerAssignmentPlacement(placement string) error {
	if placement == "" || len(placement) > 191 || !utf8.ValidString(placement) || strings.ContainsRune(placement, '\x00') {
		return fmt.Errorf("%w: placement must be non-empty valid UTF-8 without NUL and at most 191 bytes", ErrServiceWorkerAssignmentInvalidPlacement)
	}
	return nil
}

// requireAdvertisedAssignmentTarget proves that the requested execution domain
// currently advertises this exact task capability. It intentionally reads the
// raw worker directory rather than DiscoverRemoteWorkspaces' merged candidate
// list: overlap between old and new domains is a normal migration transition,
// and the merged view marks that overlap as a conflict even though the explicit
// operator operation is precisely how the conflict is resolved. Target-side
// evidence itself is still strict—every advertisement used here must carry the
// same task name/placement and a consistent metadata canonical form—while a
// simultaneous source-domain advertisement neither authorizes nor blocks the
// compare-and-swap. Discovery synchronization remains fail-closed until the
// overlap disappears.
func (s *Service) requireAdvertisedAssignmentTarget(ctx context.Context, agent, placement string, allowRetained bool) error {
	if retired, err := s.store.ServicePlacementDecommissioned(ctx, placement); err != nil {
		return fmt.Errorf("inspect target placement decommission: %w", err)
	} else if retired {
		return fmt.Errorf("%w: target placement is permanently decommissioned", ErrServiceWorkerAssignmentTargetNotAdvertised)
	}
	entries, err := s.WorkerDirectory(ctx)
	if err != nil {
		return err
	}
	// Existing shared-SQL threads bind the exact checkout path in their durable
	// header. x/code enforces that binding again before every invoke/resume, so
	// moving routing authority to a same-task scan at a different path would only
	// produce a migration whose revisions and approvals are guaranteed to fail.
	// A missing root thread means there is no durable path binding yet (for
	// example queue-first setup); otherwise the target scan must use the same
	// cleaned absolute spelling as the thread it claims it can execute.
	requiredWorkdir := ""
	threadInfo, statErr := s.store.Threads.Stat(ctx, ServiceThreadID(agent))
	switch {
	case statErr == nil:
		requiredWorkdir = threadInfo.Header.Meta["workdir"]
	case errors.Is(statErr, log.ErrNotFound):
		// First-use remote routing has no existing execution binding to preserve.
		// Admission will create and bind the thread in the target domain.
	default:
		return fmt.Errorf("inspect canonical thread workspace binding: %w", statErr)
	}
	metadataKeys := map[string]bool{}
	matched := 0
	unusable := false
	pathMismatch := false
	for _, worker := range entries {
		for _, capability := range worker.Agents {
			if capability.Name != agent || capability.Placement != placement {
				continue
			}
			metadata, metadataErr := serviceWorkerMetadataStrings(capability)
			if metadataErr != nil {
				unusable = true
				continue
			}
			if metadata[ServiceWorkspaceMetadataMigrationRetained] == "true" && !allowRetained {
				// A retained row proves only that a pre-migration checkout still
				// exists. Lifecycle operations that do not transport the current
				// checkout must not treat it as evidence of the current target state.
				unusable = true
				continue
			}
			if metadata[ServiceWorkspaceMetadataThread] != ServiceThreadID(agent) {
				// Migration authority must move the same durable task identity, not
				// merely the same mutable task-name string. coder workers always publish
				// the canonical thread binding; accepting a missing binding here would
				// let an older or malformed scan satisfy evidence it never proved.
				unusable = true
				continue
			}
			if requiredWorkdir != "" && filepath.Clean(metadata[ServiceWorkspaceMetadataWorkspace]) != filepath.Clean(requiredWorkdir) {
				unusable = true
				pathMismatch = true
				continue
			}
			metadataKeys[canonicalServiceMetadataKey(metadata)] = true
			matched++
		}
	}
	// No usable target row means migration would authorize a domain that has not
	// even scanned the task. Multiple inconsistent target-side metadata objects
	// are also rejected: the operator may still choose to migrate after fixing
	// the scan, but coder must not pick one byte shape implicitly as part of a
	// routing-authority mutation.
	if matched == 0 || unusable || len(metadataKeys) != 1 {
		if pathMismatch {
			return fmt.Errorf("%w: %s target checkout path does not match immutable thread workspace %q", ErrServiceWorkerAssignmentTargetNotAdvertised, agent, requiredWorkdir)
		}
		return fmt.Errorf("%w: %s", ErrServiceWorkerAssignmentTargetNotAdvertised, agent)
	}
	return nil
}

func finishServiceAssignmentMutation[T any](s *Service, agent string, assignment T, err error) (T, error) {
	if err == nil {
		// Registry entries are process-local admission caches keyed by the placement
		// that was valid when they were imported. Any lifecycle mutation invalidates
		// that cache even when the new durable row would accept the same placement:
		// dropping it lets the next synchronization re-import from one authoritative
		// row instead of accidentally preserving stale routing metadata.
		s.registry.UnregisterRemote(agent)
	}
	return assignment, err
}

// RevokeServiceWorkerAssignment tombstones the durable routing lifecycle for
// one task without touching any checkout. Existing queued rows keep the exact
// placement they were admitted with and may still drain in that domain; this
// operation closes new-input admission and future heartbeat rediscovery. It is
// deliberately available without a live heartbeat because cleanup must be able
// to retire a task after its workers have stopped.
func (s *Service) RevokeServiceWorkerAssignment(ctx context.Context, agent string) (ServiceWorkerAssignment, error) {
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.RevokeWorkerAssignment(ctx, agent)
	return finishServiceAssignmentMutation(s, agent, convertServiceWorkerAssignment(assignment), err)
}

// MigrateServiceWorkerAssignment explicitly moves new-input routing authority
// to a target execution domain that already advertises the same task. It does
// not rewrite already queued rows and does not copy checkout files, generated
// artifacts, patches or evidence. Those rows and bytes remain lifecycle-
// independent durable/local state; migration is exactly the operator-visible
// compare-and-swap that replaces the older fail-closed implicit-migration
// denial.
func (s *Service) MigrateServiceWorkerAssignment(ctx context.Context, agent, target string) (ServiceWorkerAssignment, error) {
	if err := validateServiceWorkerAssignmentPlacement(target); err != nil {
		return ServiceWorkerAssignment{}, err
	}
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	current, err := queue.WorkerAssignment(ctx, agent)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	if current.State == serve.SQLWorkerAssignmentActive && current.Placement == target {
		// Retrying an already committed migration is intentionally idempotent.
		// Requiring fresh target evidence here would make a completed migration
		// impossible to confirm after the target worker temporarily stops.
		return convertServiceWorkerAssignment(current), nil
	}
	if err := s.requireAdvertisedAssignmentTarget(ctx, agent, target, false); err != nil {
		return ServiceWorkerAssignment{}, err
	}
	if current.State == serve.SQLWorkerAssignmentRevoked {
		return convertServiceWorkerAssignment(current), fmt.Errorf("%w: explicit reinstatement is required before migration", ErrServiceWorkerAssignmentRevoked)
	}
	assignment, err := queue.MigrateWorkerAssignment(ctx, agent, current.Placement, target)
	return finishServiceAssignmentMutation(s, agent, convertServiceWorkerAssignment(assignment), err)
}

// ReinstateServiceWorkerAssignment reverses an operator tombstone into a
// placement that currently advertises the same task. Rediscovery never performs
// this resurrection implicitly: cleanup may have lost its checkout deletion
// race or been issued by mistake, but only this explicit lifecycle operation
// may make the task routable again.
func (s *Service) ReinstateServiceWorkerAssignment(ctx context.Context, agent, target string) (ServiceWorkerAssignment, error) {
	if err := validateServiceWorkerAssignmentPlacement(target); err != nil {
		return ServiceWorkerAssignment{}, err
	}
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	current, err := queue.WorkerAssignment(ctx, agent)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	if current.State == serve.SQLWorkerAssignmentActive {
		if current.Placement == target {
			return convertServiceWorkerAssignment(current), nil
		}
		return convertServiceWorkerAssignment(current), fmt.Errorf("%w: active assignments require migration rather than reinstatement", ErrServiceWorkerAssignmentConflict)
	}
	if err := s.requireAdvertisedAssignmentTarget(ctx, agent, target, false); err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.ReinstateWorkerAssignment(ctx, agent, target)
	return finishServiceAssignmentMutation(s, agent, convertServiceWorkerAssignment(assignment), err)
}

func storeWorkerAssignmentQueue(store *ServiceStore) (serviceWorkerAssignmentQueue, error) {
	if store == nil {
		return nil, errors.New("service store is required")
	}
	queue, ok := store.Queue.(serviceWorkerAssignmentQueue)
	if !ok {
		return nil, ErrServiceWorkerAssignmentUnavailable
	}
	return queue, nil
}

// EnsureStoreWorkerAssignment is the non-service lifecycle primitive used by
// tests and setup paths that intentionally do not start heartbeats or
// synchronization loops. It preserves the framework's first-use compare-and-
// create semantics: an existing conflicting row is returned as an error rather
// than overwritten by this helper.
func EnsureStoreWorkerAssignment(ctx context.Context, store *ServiceStore, agent, placement string) (ServiceWorkerAssignment, error) {
	queue, err := storeWorkerAssignmentQueue(store)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.EnsureWorkerAssignment(ctx, agent, placement)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	return convertServiceWorkerAssignment(assignment), nil
}

// ReadStoreWorkerAssignment is the non-service lifecycle read used by CLI and
// tests that intentionally do not start heartbeats or synchronization loops.
func ReadStoreWorkerAssignment(ctx context.Context, store *ServiceStore, agent string) (ServiceWorkerAssignment, error) {
	queue, err := storeWorkerAssignmentQueue(store)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.WorkerAssignment(ctx, agent)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	return convertServiceWorkerAssignment(assignment), nil
}

// RevokeStoreWorkerAssignment is the non-service lifecycle primitive used by
// destructive CLI cleanup. Opening a full Service here would publish a worker
// heartbeat and start background synchronization as side effects; cleanup only
// needs the one authoritative tombstone write in the already configured store.
func RevokeStoreWorkerAssignment(ctx context.Context, store *ServiceStore, agent string) (ServiceWorkerAssignment, error) {
	queue, err := storeWorkerAssignmentQueue(store)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.RevokeWorkerAssignment(ctx, agent)
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	return convertServiceWorkerAssignment(assignment), nil
}

// newServiceWorkerID creates the random process-instance identity used in the
// operational worker directory. Randomness is important because concurrent
// worker processes on one host scan the same execution domain; making the
// stable placement key the row ID would cause those correct workers to
// overwrite each other's heartbeats.
func newServiceWorkerID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "worker-" + hex.EncodeToString(raw[:]), nil
}

// startWorkerHeartbeat starts best-effort operational directory publication
// for execution-capable processes. It is intentionally asynchronous: worker
// discovery must never become a second admission lock or prevent durable queue
// execution when a transient network-store write fails. The most recent error
// is exposed through WorkerHeartbeatError so operators can still diagnose a
// persistently missing advertisement.
func (s *Service) startWorkerHeartbeat() {
	if s.controlPlaneOnly {
		return
	}
	queue, ok := s.store.Queue.(serviceWorkerHeartbeatQueue)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.heartbeatCancel = cancel
	s.heartbeatDone = make(chan struct{})
	go s.workerHeartbeatLoop(ctx, queue)
}

func (s *Service) workerHeartbeatLoop(ctx context.Context, queue serviceWorkerHeartbeatQueue) {
	defer close(s.heartbeatDone)
	ticker := time.NewTicker(s.workerHeartbeatInterval)
	defer ticker.Stop()
	for {
		s.publishWorkerHeartbeat(ctx, queue)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// workerHeartbeatSnapshot derives capabilities from the same registry used by
// x/serve workers. That single source matters operationally: a scan-registered
// workspace appears in the directory only when this process can actually
// construct it, while the execution-domain placement remains visible even when
// the local inventory is currently empty.
func (s *Service) workerHeartbeatSnapshot(ctx context.Context, requiredAgents ...string) (serve.SQLWorkerHeartbeat, int) {
	placements := []string{}
	if s.store.placementKey != "" {
		placements = append(placements, s.store.placementKey)
	}
	catalog := s.registry.Catalog()
	// Scan results are necessarily periodic, but deletion must not remain valid
	// constructibility evidence for another whole scan interval. The registered
	// factory carries the immutable execution workdir, so re-check its existence
	// at publication time. This does not prove that the checkout is clean or
	// current—the migration importer still performs those checks—but it closes
	// the unsafe window in which a cleaned-up worktree can authorize reverse
	// migration and freeze input before import discovers that no bytes remain.
	s.factoriesMu.Lock()
	factoryWorkdirs := make(map[string]string, len(s.factories))
	for _, factory := range s.factories {
		factoryWorkdirs[factory.name] = factory.cfg.Workdir
	}
	s.factoriesMu.Unlock()
	agents := make([]serve.SQLWorkerAgent, 0, len(catalog))
	for _, info := range catalog {
		if info.Remote {
			// Remote entries exist in this process only so admission can validate
			// and placement-bind shared work. Advertising them as locally
			// constructible would invert exactly the evidence the worker directory
			// exists to provide and could cause another control plane to route work
			// back to a process that can never execute it.
			continue
		}
		s.bindingsMu.RLock()
		admissionPlacement, admissionRetargeted := s.admissionRetargets[info.Name]
		scanFiltered := s.scanInitialized && !s.scanConstructible[info.Name]
		metadata := s.workspaceMetadata[info.Name]
		s.bindingsMu.RUnlock()
		if scanFiltered {
			continue
		}
		if workdir := factoryWorkdirs[info.Name]; workdir != "" {
			workdirInfo, workdirErr := os.Stat(workdir)
			if workdirErr != nil || !workdirInfo.IsDir() {
				continue
			}
		}
		advertised := serve.SQLWorkerAgent{Name: info.Name, Placement: info.Placement}
		if admissionRetargeted {
			// Constructibility and admission are deliberately different after a
			// checkout migration. The file scan still proves the old checkout exists
			// (which an explicit reverse migration needs), while registry placement
			// has already moved new input to the target. Publish the physical domain
			// plus explicit markers instead of either hiding the evidence or
			// pretending the stale checkout is the current admission owner.
			advertised.Placement = s.store.placementKey
			metadataCopy := make(map[string]string, len(metadata)+2)
			for key, value := range metadata {
				metadataCopy[key] = value
			}
			metadataCopy[ServiceWorkspaceMetadataMigrationRetained] = "true"
			metadataCopy[ServiceWorkspaceMetadataAdmissionPlacement] = admissionPlacement
			metadata = metadataCopy
		}
		if len(metadata) != 0 {
			// encoding/json orders map keys deterministically, so the heartbeat's
			// canonical payload remains byte-stable across identical scans.
			raw, err := json.Marshal(metadata)
			if err == nil {
				advertised.Metadata = raw
			}
		}
		agents = append(agents, advertised)
	}
	priority := make(map[string]int, len(requiredAgents))
	for index, name := range requiredAgents {
		if _, exists := priority[name]; !exists {
			priority[name] = index
		}
	}
	// Durable assignment rows are stronger evidence than a one-shot migration
	// publication: once routing authority names this execution domain, every
	// later ordinary heartbeat must keep that task inside the bounded directory
	// row. Otherwise the synchronous cutover row would be overwritten by the
	// next lexicographic inventory snapshot and remote consoles would lose the
	// very task whose migration had just completed.
	assignedPriority := map[string]bool{}
	if assignmentQueue, assignmentQueueErr := s.workerAssignments(); assignmentQueueErr == nil {
		if assignmentRows, listErr := assignmentQueue.ListWorkerAssignments(ctx); listErr == nil {
			for _, assignment := range assignmentRows {
				if assignment.Placement == s.store.placementKey && (assignment.State == serve.SQLWorkerAssignmentActive || assignment.State == serve.SQLWorkerAssignmentMigrating) {
					assignedPriority[assignment.Agent] = true
				}
			}
		}
	}
	// Checkout migration has a short interval in which the target must remain
	// advertised but assignment routing has not completed yet. Include those
	// durable target rows as well; otherwise a background heartbeat that happens
	// between the synchronous pre-cutover publication and routing completion
	// could still overwrite the migration capability at the directory bound.
	if migrationRows, listErr := s.store.ListServiceMigrations(ctx); listErr == nil {
		for _, migration := range migrationRows {
			if migration.TargetPlacement != s.store.placementKey {
				continue
			}
			switch migration.State {
			case ServiceMigrationHold, ServiceMigrationExport, ServiceMigrationExporting, ServiceMigrationExported,
				ServiceMigrationImporting, ServiceMigrationImported, ServiceMigrationCancelling:
				assignedPriority[migration.Task] = true
			}
		}
	}
	if len(priority) != 0 || len(assignedPriority) != 0 {
		sort.SliceStable(agents, func(i, j int) bool {
			_, iRequired := priority[agents[i].Name]
			_, jRequired := priority[agents[j].Name]
			if iRequired != jRequired {
				return iRequired
			}
			if iRequired && priority[agents[i].Name] != priority[agents[j].Name] {
				return priority[agents[i].Name] < priority[agents[j].Name]
			}
			iAssigned := assignedPriority[agents[i].Name]
			jAssigned := assignedPriority[agents[j].Name]
			if iAssigned != jAssigned {
				return iAssigned
			}
			return false
		})
	}
	return boundWorkerHeartbeat(serve.SQLWorkerHeartbeat{Placements: placements, Agents: agents})
}

// boundWorkerHeartbeat degrades an oversized inventory to a deterministic
// lexicographic prefix. The alternative—sending every workspace and letting
// SQL reject the whole row—makes even previously advertised workspaces go
// stale after one scan crosses the directory limit. A stable prefix keeps the
// directory useful while the explicit omission diagnostic tells the operator
// why the remainder is not remotely assignable. Binary search is used because
// metadata sizes vary; appending agents is monotonic, and a linear retry loop
// would repeatedly copy hundreds of KiB on every heartbeat.
func boundWorkerHeartbeat(snapshot serve.SQLWorkerHeartbeat) (serve.SQLWorkerHeartbeat, int) {
	total := len(snapshot.Agents)
	agents := snapshot.Agents
	if len(agents) > serviceWorkerHeartbeatMaxAgents {
		agents = agents[:serviceWorkerHeartbeatMaxAgents]
	}
	size := func(count int) int {
		candidate := serve.SQLWorkerHeartbeat{Placements: snapshot.Placements, Agents: agents[:count]}
		raw, err := json.Marshal(candidate)
		if err != nil {
			return serviceWorkerHeartbeatMaxBytes + 1
		}
		return len(raw)
	}
	keep := len(agents)
	if size(keep) > serviceWorkerHeartbeatMaxBytes {
		lo, hi := 0, keep
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if size(mid) <= serviceWorkerHeartbeatMaxBytes {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		keep = lo
	}
	return serve.SQLWorkerHeartbeat{Placements: append([]string(nil), snapshot.Placements...), Agents: append([]serve.SQLWorkerAgent(nil), agents[:keep]...)}, total - keep
}

// PublishWorkerHeartbeatNow synchronously refreshes this execution domain's
// directory row after migration changes routing-visible metadata. The background
// heartbeat loop is sufficient for ordinary scans, but migration completion is a
// routing cutover: waiting one interval could admit a revision to the stale
// pre-import active thread. requiredAgents are prioritized inside the bounded
// row; unrelated inventory omitted by the fixed SQL directory bound remains a
// background diagnostic and must not roll back or strand an already imported
// checkout whose own capability was published.
func (s *Service) PublishWorkerHeartbeatNow(ctx context.Context, requiredAgents ...string) error {
	if s.controlPlaneOnly {
		return errors.New("control-plane-only service has no worker heartbeat to publish")
	}
	queue, ok := s.store.Queue.(serviceWorkerHeartbeatQueue)
	if !ok {
		return ErrServiceWorkerDirectoryUnavailable
	}
	s.heartbeatPublishMu.Lock()
	// The timeout belongs to snapshot/write work performed inside the critical
	// section, not to ordering itself. Starting it only after the lock is
	// acquired prevents a slow but legitimate older heartbeat from consuming the
	// entire budget of a migration cutover publication that has not yet used SQL.
	publishCtx, cancel := context.WithTimeout(ctx, s.workerHeartbeatTimeout)
	heartbeat, omitted := s.workerHeartbeatSnapshot(publishCtx, requiredAgents...)
	err := queue.HeartbeatWorker(publishCtx, s.workerID, heartbeat)
	cancel()
	s.heartbeatPublishMu.Unlock()
	if err != nil {
		return err
	}
	published := make(map[string]bool, len(heartbeat.Agents))
	for _, agent := range heartbeat.Agents {
		published[agent.Name] = true
	}
	for _, required := range requiredAgents {
		if !published[required] {
			return fmt.Errorf("worker heartbeat omits required migration capability %s beyond SQL directory bounds", required)
		}
	}
	if omitted != 0 && len(requiredAgents) == 0 {
		return fmt.Errorf("worker heartbeat omits %d workspace capabilities beyond SQL directory bounds", omitted)
	}
	return nil
}

func (s *Service) publishWorkerHeartbeat(ctx context.Context, queue serviceWorkerHeartbeatQueue) {
	s.heartbeatPublishMu.Lock()
	publishCtx, cancel := context.WithTimeout(ctx, s.workerHeartbeatTimeout)
	heartbeat, omitted := s.workerHeartbeatSnapshot(publishCtx)
	err := queue.HeartbeatWorker(publishCtx, s.workerID, heartbeat)
	cancel()
	s.heartbeatPublishMu.Unlock()
	s.heartbeatMu.Lock()
	if err == nil {
		if omitted != 0 {
			s.heartbeatErr = fmt.Sprintf("worker heartbeat omits %d workspace capabilities beyond SQL directory bounds; increase capacity or split execution domains before assigning them remotely", omitted)
			s.heartbeatErrAt = time.Now().UTC()
		} else {
			s.heartbeatErr = ""
			s.heartbeatErrAt = time.Time{}
		}
	} else if ctx.Err() == nil {
		s.heartbeatErr = err.Error()
		s.heartbeatErrAt = time.Now().UTC()
	}
	s.heartbeatMu.Unlock()
}

// WorkerHeartbeatError returns the most recent directory publication failure
// in this process. It is diagnostics for the local embedded worker only; a
// control-plane-only process has no publisher and therefore correctly reports
// no local error even when remote workers are present in the shared directory.
func (s *Service) WorkerHeartbeatError() (string, time.Time) {
	s.heartbeatMu.RLock()
	defer s.heartbeatMu.RUnlock()
	return s.heartbeatErr, s.heartbeatErrAt
}

// WorkerDirectory reads worker advertisements from the shared SQL queue. The
// result includes stale rows intentionally: removing crashed workers at first
// read would hide the distinction between graceful shutdown and loss of an
// executor that may still hold queue leases or workspace processes.
func (s *Service) WorkerDirectory(ctx context.Context) ([]ServiceWorkerDirectoryEntry, error) {
	queue, ok := s.store.Queue.(serviceWorkerDirectoryQueue)
	if !ok {
		return nil, ErrServiceWorkerDirectoryUnavailable
	}
	entries, err := queue.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ServiceWorkerDirectoryEntry, 0, len(entries))
	for _, entry := range entries {
		converted := ServiceWorkerDirectoryEntry{
			ID:          entry.ID,
			Placements:  append([]string(nil), entry.Placements...),
			Agents:      make([]ServiceWorkerAgent, 0, len(entry.Agents)),
			HeartbeatAt: entry.HeartbeatAt,
		}
		for _, agent := range entry.Agents {
			converted.Agents = append(converted.Agents, ServiceWorkerAgent{Name: agent.Name, Placement: agent.Placement, Metadata: append(json.RawMessage(nil), agent.Metadata...)})
		}
		out = append(out, converted)
	}
	return out, nil
}

// validateServiceWorkspaceMetadata bounds the small string map that may be
// copied into every heartbeat. Validation happens at registration rather than
// at each publish so an operator-caused oversized record cannot turn the whole
// worker directory row into a repeating heartbeat failure.
func validateServiceWorkspaceMetadata(name string, in map[string]string) (map[string]string, error) {
	if len(in) > maxServiceWorkspaceMetadataEntries {
		return nil, fmt.Errorf("service workspace %q metadata has %d entries, maximum %d", name, len(in), maxServiceWorkspaceMetadataEntries)
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		if key == "" || len(key) > maxServiceWorkspaceMetadataKey || !utf8.ValidString(key) || strings.ContainsRune(key, '\x00') {
			return nil, fmt.Errorf("service workspace %q metadata has an invalid key", name)
		}
		if len(value) > ServiceWorkspaceMetadataValueLimit || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("service workspace %q metadata key %q has an invalid value", name, key)
		}
		out[key] = value
	}
	return out, nil
}

// ServiceRemoteWorkspace is one remote capability after same-placement worker
// rows have been merged. Metadata is coder's small immutable product map; it
// is display/lookup evidence rather than proof that the remote checkout still
// exists. HeartbeatAt is the newest advertisement seen for the capability and
// may still be stale according to the console's display tolerance.
type ServiceRemoteWorkspace struct {
	Name        string            `json:"name"`
	Placement   string            `json:"placement"`
	Workers     []string          `json:"workers"`
	HeartbeatAt time.Time         `json:"heartbeat_at"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// ServiceRemoteWorkspaceDiscovery separates usable assignments from warnings.
// A conflict is deliberately fail-closed: ambiguous placement or metadata must
// not cause the control plane to route operator input into the wrong execution
// domain merely because one stale heartbeat survived retention.
type ServiceRemoteWorkspaceDiscovery struct {
	Workspaces []ServiceRemoteWorkspace `json:"workspaces"`
	// Conflicts names capabilities suppressed because workers advertised
	// incompatible execution-domain placements. It is structured separately
	// from human warnings so synchronization can revoke an earlier optimistic
	// admission entry instead of parsing prose.
	Conflicts []string `json:"conflicts,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}

func serviceWorkerMetadataStrings(agent ServiceWorkerAgent) (map[string]string, error) {
	if len(agent.Metadata) == 0 {
		return map[string]string{}, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(agent.Metadata, &raw); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(raw))
	for key, encoded := range raw {
		var value string
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, fmt.Errorf("metadata key %q is not a string", key)
		}
		out[key] = value
	}
	return out, nil
}

func canonicalServiceMetadataKey(metadata map[string]string) string {
	raw, err := json.Marshal(metadata)
	if err != nil {
		return "<unserializable>"
	}
	return string(raw)
}

// DiscoverRemoteWorkspaces converts worker heartbeats into placement-bound
// remote workspace candidates. It intentionally does not use heartbeat
// freshness as an admission gate: a temporarily stopped worker is exactly the
// kind of executor durable queues are meant to wait for. The console displays
// staleness separately, while conflicting cross-domain advertisements are
// suppressed because assignment equality would no longer be meaningful.
func (s *Service) DiscoverRemoteWorkspaces(ctx context.Context) (ServiceRemoteWorkspaceDiscovery, error) {
	entries, err := s.WorkerDirectory(ctx)
	if err != nil {
		return ServiceRemoteWorkspaceDiscovery{}, err
	}
	assignmentPlacements := map[string]string{}
	if assignments, assignmentErr := s.workerAssignments(); assignmentErr == nil {
		rows, listErr := assignments.ListWorkerAssignments(ctx)
		if listErr != nil {
			return ServiceRemoteWorkspaceDiscovery{}, fmt.Errorf("list worker assignments before remote discovery: %w", listErr)
		}
		for _, row := range rows {
			if row.State == serve.SQLWorkerAssignmentActive {
				assignmentPlacements[row.Agent] = row.Placement
			}
		}
	} else if !errors.Is(assignmentErr, ErrServiceWorkerAssignmentUnavailable) {
		return ServiceRemoteWorkspaceDiscovery{}, fmt.Errorf("inspect worker assignment lifecycle before remote discovery: %w", assignmentErr)
	}
	s.bindingsMu.RLock()
	local := make(map[string]bool, len(s.bindings))
	for name := range s.bindings {
		local[name] = true
	}
	s.bindingsMu.RUnlock()

	type candidate struct {
		workspace         ServiceRemoteWorkspace
		metadataKey       string
		workers           map[string]bool
		placementConflict bool
		metadataConflict  bool
	}
	candidates := map[string]*candidate{}
	warnings := map[string]bool{}
	decommissioned := map[string]bool{}
	if rows, err := s.store.ListServicePlacementDecommissions(ctx); err == nil {
		for _, row := range rows {
			decommissioned[row.Placement] = true
		}
	} else {
		return ServiceRemoteWorkspaceDiscovery{}, fmt.Errorf("inspect placement decommissions: %w", err)
	}
	for _, worker := range entries {
		for _, capability := range worker.Agents {
			if capability.Placement != "" && decommissioned[capability.Placement] {
				warnings["remote workspace "+capability.Name+" is advertised by a decommissioned placement and cannot be assigned"] = true
				continue
			}
			if local[capability.Name] {
				// A retained source checkout normally hides duplicate remote
				// advertisements because local construction is less ambiguous.
				// Completed checkout migration is the explicit exception: the durable
				// assignment row has already chosen the target, while the source
				// registration remains only so admitted rows can drain. In that case
				// the authoritative target advertisement must remain visible instead
				// of being swallowed by the stale local scan copy.
				authoritativePlacement, hasAuthoritativeAssignment := assignmentPlacements[capability.Name]
				migratedTarget := hasAuthoritativeAssignment && authoritativePlacement != "" &&
					authoritativePlacement != s.store.placementKey && capability.Placement == authoritativePlacement
				if !migratedTarget {
					if capability.Placement != "" && capability.Placement != s.store.placementKey {
						warnings["remote workspace "+capability.Name+" is also locally registered; remote advertisement from another placement is ignored"] = true
					}
					continue
				}
			}
			if capability.Placement == "" {
				warnings["remote workspace "+capability.Name+" has no placement and cannot be safely assigned"] = true
				continue
			}
			// An execution-capable process must not downgrade a workspace in its
			// own domain merely because its scan has not registered it yet. A pure
			// control plane is the exception: it can never construct even a
			// same-domain checkout, so every directory capability is remote from
			// its perspective.
			if !s.controlPlaneOnly && capability.Placement == s.store.placementKey {
				continue
			}
			metadata, metadataErr := serviceWorkerMetadataStrings(capability)
			if metadataErr != nil {
				warnings["remote workspace "+capability.Name+" metadata is not a coder string map: "+metadataErr.Error()] = true
				metadata = map[string]string{}
			}
			if metadata[ServiceWorkspaceMetadataMigrationRetained] == "true" {
				// Retained source evidence is intentionally raw-directory input for
				// explicit reverse migration validation. It is not a mergeable remote
				// candidate: durable assignment authority already routes new work to
				// the admission placement recorded beside the marker.
				continue
			}
			if thread := metadata[ServiceWorkspaceMetadataThread]; thread != "" && thread != ServiceThreadID(capability.Name) {
				// The canonical thread is the control-plane routing key for product
				// revisions and transcript selection. Never let one heartbeat borrow
				// another task's thread merely because both share the trusted SQL
				// directory; mismatched evidence is suppressed rather than merged.
				warnings["remote workspace "+capability.Name+" metadata thread does not match its task identity; refusing assignment"] = true
				continue
			}
			metadataKey := canonicalServiceMetadataKey(metadata)
			current := candidates[capability.Name]
			if current == nil {
				current = &candidate{
					workspace: ServiceRemoteWorkspace{
						Name:        capability.Name,
						Placement:   capability.Placement,
						HeartbeatAt: worker.HeartbeatAt,
						Metadata:    metadata,
					},
					metadataKey: metadataKey,
					workers:     map[string]bool{},
				}
				candidates[capability.Name] = current
			} else {
				if current.workspace.Placement != capability.Placement {
					current.placementConflict = true
				}
				if current.metadataKey != metadataKey {
					current.metadataConflict = true
					if worker.HeartbeatAt.After(current.workspace.HeartbeatAt) {
						current.workspace.Metadata = metadata
						current.metadataKey = metadataKey
					}
				}
				if worker.HeartbeatAt.After(current.workspace.HeartbeatAt) {
					current.workspace.HeartbeatAt = worker.HeartbeatAt
				}
			}
			current.workers[worker.ID] = true
		}
	}

	out := ServiceRemoteWorkspaceDiscovery{Workspaces: []ServiceRemoteWorkspace{}}
	for name, current := range candidates {
		if current.placementConflict {
			out.Conflicts = append(out.Conflicts, name)
			warnings["remote workspace "+name+" is advertised with conflicting placements; refusing assignment"] = true
			continue
		}
		if current.metadataConflict {
			warnings["remote workspace "+name+" has inconsistent metadata across workers; using the newest heartbeat"] = true
		}
		workers := make([]string, 0, len(current.workers))
		for id := range current.workers {
			workers = append(workers, id)
		}
		sort.Strings(workers)
		current.workspace.Workers = workers
		out.Workspaces = append(out.Workspaces, current.workspace)
	}
	sort.Slice(out.Workspaces, func(i, j int) bool { return out.Workspaces[i].Name < out.Workspaces[j].Name })
	sort.Strings(out.Conflicts)
	for warning := range warnings {
		out.Warnings = append(out.Warnings, warning)
	}
	sort.Strings(out.Warnings)
	return out, nil
}

func cloneServiceRemoteWorkspace(in ServiceRemoteWorkspace) ServiceRemoteWorkspace {
	in.Workers = append([]string(nil), in.Workers...)
	if in.Metadata != nil {
		metadata := make(map[string]string, len(in.Metadata))
		for key, value := range in.Metadata {
			metadata[key] = value
		}
		in.Metadata = metadata
	}
	return in
}

// LastRemoteWorkspaces returns the newest cached worker-directory snapshots
// sorted by task name. Callers must combine these with RemoteWorkspaceRegistered:
// cache retention is read-model continuity only, while revoked migration or
// conflicting-placement evidence must remain unable to route new input.
func (s *Service) LastRemoteWorkspaces() []ServiceRemoteWorkspace {
	s.remoteMu.RLock()
	out := make([]ServiceRemoteWorkspace, 0, len(s.remoteSnapshots))
	for _, workspace := range s.remoteSnapshots {
		out = append(out, cloneServiceRemoteWorkspace(workspace))
	}
	s.remoteMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SyncRemoteWorkspaces imports currently discoverable assignments into the
// process-local x/serve registry. Registration remains stable across missing
// heartbeats because worker restart is normal durable-queue operation, but the
// durable assignment row is now the lifecycle authority: first import creates
// that row atomically, matching rediscovery refreshes it, a revoked row is a
// tombstone rediscovery must never resurrect, and a different active placement
// closes admission until the operator uses explicit migration. Local
// construction always wins a same-name conflict because executing code must
// not be downgraded by directory data.
func (s *Service) SyncRemoteWorkspaces(ctx context.Context) error {
	s.remoteSyncMu.Lock()
	defer s.remoteSyncMu.Unlock()
	discovery, err := s.DiscoverRemoteWorkspaces(ctx)
	var syncErr error
	if err != nil {
		syncErr = err
	} else {
		// A heartbeat snapshot can be observed incrementally: one sync may see
		// only the first worker in what later proves to be a conflicting pair.
		// Once the contradiction is visible, revoke future admission rather than
		// letting the first observed placement become permanent by accident.
		// Already queued rows keep their original placement and can still drain
		// on the worker domain that owns it; this revocation only closes the
		// ambiguous new-input boundary.
		for _, name := range discovery.Conflicts {
			s.registry.UnregisterRemote(name)
		}
		assignments, assignmentsErr := s.workerAssignments()
		if assignmentsErr != nil {
			// A directory without lifecycle rows cannot safely support remote
			// admission across process restarts. Remove process-local remote entries
			// rather than letting older in-memory observations act as authority.
			for _, info := range s.registry.Catalog() {
				if info.Remote {
					s.registry.UnregisterRemote(info.Name)
				}
			}
			syncErr = errors.Join(syncErr, assignmentsErr)
		} else {
			for _, workspace := range discovery.Workspaces {
				assignment, ensureErr := assignments.EnsureWorkerAssignment(ctx, workspace.Name, workspace.Placement)
				if ensureErr != nil {
					s.registry.UnregisterRemote(workspace.Name)
					if errors.Is(ensureErr, serve.ErrWorkerAssignmentRevoked) {
						// Retirement is a valid operator lifecycle state, not a
						// synchronization malfunction. Suppressing the registry entry is
						// sufficient; the console exposes the tombstone explicitly, and a
						// permanent sync error would falsely look like infrastructure
						// degradation for as long as the worker continues to scan files.
						continue
					}
					if errors.Is(ensureErr, serve.ErrWorkerAssignmentConflict) {
						syncErr = errors.Join(syncErr, fmt.Errorf("remote workspace %q is assigned to a different execution domain; explicit migration is required", workspace.Name))
					} else {
						syncErr = errors.Join(syncErr, fmt.Errorf("synchronize durable assignment for remote workspace %q: %w", workspace.Name, ensureErr))
					}
					continue
				}
				if assignment.State != serve.SQLWorkerAssignmentActive || assignment.Placement != workspace.Placement {
					// EnsureWorkerAssignment already enforces this invariant. Keep a
					// defensive fail-closed check because the registry entry below is
					// the exact placement copied into future queue rows.
					s.registry.UnregisterRemote(workspace.Name)
					syncErr = errors.Join(syncErr, fmt.Errorf("remote workspace %q returned inconsistent durable assignment state", workspace.Name))
					continue
				}
				if err := s.registry.RegisterRemote(serve.AgentInfo{
					Name:         workspace.Name,
					Description:  "remote coder workspace",
					Capabilities: []string{"coding", "workspace", "remote"},
					Placement:    workspace.Placement,
				}); err != nil {
					syncErr = errors.Join(syncErr, err)
				}
			}
		}
	}
	s.remoteMu.Lock()
	if err == nil {
		if s.remoteSnapshots == nil {
			s.remoteSnapshots = map[string]ServiceRemoteWorkspace{}
		}
		for _, workspace := range discovery.Workspaces {
			s.remoteSnapshots[workspace.Name] = cloneServiceRemoteWorkspace(workspace)
		}
	}
	if syncErr == nil {
		s.remoteErr = ""
		s.remoteErrAt = time.Time{}
	} else if ctx.Err() == nil {
		s.remoteErr = syncErr.Error()
		s.remoteErrAt = time.Now().UTC()
	}
	s.remoteMu.Unlock()
	return syncErr
}

// RemoteWorkspaceSyncError returns the latest remote admission synchronization
// failure. Like worker heartbeat errors this is operational diagnostics rather
// than a durable execution state machine.
func (s *Service) RemoteWorkspaceSyncError() (string, time.Time) {
	s.remoteMu.RLock()
	defer s.remoteMu.RUnlock()
	return s.remoteErr, s.remoteErrAt
}

func (s *Service) startRemoteWorkspaceSync() {
	if _, ok := s.store.Queue.(serviceWorkerDirectoryQueue); !ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.remoteCancel = cancel
	s.remoteDone = make(chan struct{})
	go func() {
		defer close(s.remoteDone)
		ticker := time.NewTicker(s.workerHeartbeatInterval)
		defer ticker.Stop()
		for {
			_ = s.SyncRemoteWorkspaces(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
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
	workerID, err := newServiceWorkerID()
	if err != nil {
		_ = cfg.Store.Close()
		return nil, fmt.Errorf("create worker directory identity: %w", err)
	}
	heartbeatInterval := cfg.WorkerHeartbeatInterval
	if heartbeatInterval <= 0 {
		heartbeatInterval = serviceWorkerHeartbeatInterval
	}
	heartbeatTimeout := cfg.WorkerHeartbeatTimeout
	if heartbeatTimeout <= 0 {
		heartbeatTimeout = serviceWorkerHeartbeatTimeout
	}
	service := &Service{
		registry:                serve.NewRegistry(),
		store:                   cfg.Store,
		controlPlaneOnly:        cfg.DisableWorkers,
		token:                   cfg.Token,
		currentStoreFingerprint: cfg.CurrentStoreFingerprint,
		workerID:                workerID,
		workerHeartbeatInterval: heartbeatInterval,
		workerHeartbeatTimeout:  heartbeatTimeout,
		bindings:                map[string]string{},
		workspaceMetadata:       map[string]map[string]string{},
		admissionRetargets:      map[string]string{},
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
		// coder's execution domains are durable distributed workers rather than
		// optional local catalog hints. Placement-bearing local admissions must
		// therefore use the same atomic assignment authority as remote ones:
		// migration holds and cleanup tombstones cannot be bypassed merely
		// because the admitting process can construct the workspace factory.
		WorkerAssignmentAdmission: true,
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
	service.startWorkerHeartbeat()
	service.startRemoteWorkspaceSync()
	service.startMigrationReconciliation()
	service.startOperatorMessageAdmission()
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
	metadata, err := validateServiceWorkspaceMetadata(workspace.Name, workspace.Metadata)
	if err != nil {
		return err
	}
	// Every workspace agent writes to the same SQL log as the service kernel.
	// x/code still receives the shared store explicitly; this is what turns on
	// its fail-closed validation for untagged threads rather than treating
	// missing workspace metadata as legacy terminal state.
	agentCfg.SessionStore = s.store.Threads
	agentCfg.memory = s.memoryMiddleware(workspace.Name)
	factory := &workspaceAgentFactory{
		cfg: agentCfg, name: workspace.Name, lock: workspace.Lock, reload: workspace.Reload,
		observe: workspace.ObserveRun, store: s.store.Threads, snapshots: s.store.turnSnapshots, logs: s.store.modelLogs,
		steering:   s.activeSteering(workspace.Name),
		memoryTurn: s.afterMemoryTurn,
	}
	if s.LiveRepliesEnabled() {
		factory.replies = agent.WithCallbacks(replyObserver{task: workspace.Name, store: s.store})
	}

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
	s.workspaceMetadata[workspace.Name] = metadata
	if s.scanInitialized {
		// Explicit intake/registration is newer constructibility evidence than the
		// last inventory scan. Without this union, one scan would permanently hide
		// every later intake on embedded workers, which intentionally do not run a
		// background filesystem watcher.
		if s.scanConstructible == nil {
			s.scanConstructible = map[string]bool{}
		}
		s.scanConstructible[workspace.Name] = true
	}
	s.bindingsMu.Unlock()

	s.factoriesMu.Lock()
	s.factories = append(s.factories, factory)
	s.factoriesMu.Unlock()
	return nil
}

// NoteWorkspaceScan records the scan-observed set of workspaces that remain
// constructible in this execution domain. It deliberately does not unregister
// factories: rows already admitted may still need their in-process constructor
// to drain and report their own failure. The set only narrows future heartbeat
// capability evidence, which is what remote migration/reinstatement consumes.
// Callers must invoke it only for a complete inventory scan; an unreadable
// inventory root must leave the prior generation intact rather than wiping all
// capabilities because the scan itself failed.
func (s *Service) NoteWorkspaceScan(constructible []string) {
	present := make(map[string]bool, len(constructible))
	for _, name := range constructible {
		present[name] = true
	}
	s.bindingsMu.Lock()
	s.scanInitialized = true
	s.scanConstructible = present
	s.bindingsMu.Unlock()
}

// UpdateWorkspaceMetadata refreshes the mutable display/routing facts for an
// already registered scan workspace. Registration of execution code remains
// intentionally immutable, but the active thread is operator-controlled state:
// `/fork` must be visible in the next heartbeat without tearing down queued
// rows or replacing the agent factory. Validation is repeated because scan
// input comes from durable task files rather than trusted process memory.
func (s *Service) UpdateWorkspaceMetadata(name string, in map[string]string) error {
	metadata, err := validateServiceWorkspaceMetadata(name, in)
	if err != nil {
		return err
	}
	s.bindingsMu.Lock()
	defer s.bindingsMu.Unlock()
	if _, ok := s.bindings[name]; !ok {
		return fmt.Errorf("service workspace agent %q is not registered", name)
	}
	s.workspaceMetadata[name] = metadata
	return nil
}

// ServiceWorkspaceRoutingThread selects the thread that new operator input
// should target. The canonical root remains required identity evidence, while
// an active fork—when present—is the correct continuation because the operator
// deliberately moved the task there. Older workers that do not publish the
// active key continue to route to the canonical thread.
func ServiceWorkspaceRoutingThread(metadata map[string]string) string {
	if active := metadata[ServiceWorkspaceMetadataActiveThread]; active != "" {
		return active
	}
	return metadata[ServiceWorkspaceMetadataThread]
}

// AssignedRemoteWorkspaceRoutingThread resolves the current input thread from
// the worker that durable assignment authority actually names. A migrated-away
// source process often still has workspace.json and a retained drain factory;
// that local file is useful artifact/checkpoint evidence but its mutable Thread
// field is no longer authoritative. The boolean reports whether remote routing
// authority applies even when an error prevents safe thread resolution, so
// callers can suppress stale local thread state instead of falling back to it.
func (s *Service) AssignedRemoteWorkspaceRoutingThread(ctx context.Context, agent string) (string, bool, error) {
	assignment, err := s.WorkerAssignment(ctx, agent)
	if errors.Is(err, ErrServiceWorkerAssignmentUnavailable) || errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read worker assignment before routing-thread selection: %w", err)
	}
	if assignment.State != ServiceWorkerAssignmentActive || assignment.Placement == "" || assignment.Placement == s.store.placementKey {
		return "", false, nil
	}
	entries, err := s.WorkerDirectory(ctx)
	if err != nil {
		return "", true, fmt.Errorf("list worker directory for authoritative routing thread: %w", err)
	}
	routingThreads := map[string]bool{}
	for _, worker := range entries {
		for _, capability := range worker.Agents {
			if capability.Name != agent || capability.Placement != assignment.Placement {
				continue
			}
			candidate, metadataErr := serviceWorkerMetadataStrings(capability)
			if metadataErr != nil {
				continue
			}
			if candidate[ServiceWorkspaceMetadataMigrationRetained] == "true" {
				// Retained source rows prove physical presence only. Their workspace
				// file is precisely the stale pre-migration state this method must
				// not select.
				continue
			}
			if candidate[ServiceWorkspaceMetadataThread] != ServiceThreadID(agent) {
				continue
			}
			thread := ServiceWorkspaceRoutingThread(candidate)
			if thread != "" {
				routingThreads[thread] = true
			}
		}
	}
	if len(routingThreads) == 0 {
		return "", true, fmt.Errorf("%w: authoritative target has no usable heartbeat for %s", ErrServiceWorkerAssignmentTargetNotAdvertised, agent)
	}
	if len(routingThreads) != 1 {
		// Heartbeat timestamps describe when a worker process wrote its cache, not
		// when that worker scanned workspace.json. During fork/import cutover one
		// worker can therefore publish newer but older-content metadata. Choosing
		// the newest row would be an unsafe guess; operators can rescan or stop the
		// stale worker, after which the target evidence becomes unambiguous again.
		return "", true, fmt.Errorf("%w: authoritative target workers disagree about the active thread for %s", ErrServiceWorkerAssignmentTargetNotAdvertised, agent)
	}
	thread := ""
	for candidate := range routingThreads {
		thread = candidate
	}
	return thread, true, nil
}

func validateServicePromptKey(key string) error {
	if key == "" || len(key) > 191 || !utf8.ValidString(key) || strings.ContainsRune(key, '\x00') {
		return errors.New("prompt idempotency key must be non-empty UTF-8 within 191 bytes and contain no NUL")
	}
	return nil
}

// validateSteeringRoute proves that this process is the durable owner of the
// workspace before making a direct thread-log write. Queue admissions create
// first-use assignment authority inside x/serve's SQL transaction; steering has
// no equivalent cross-store transaction and therefore requires an already
// active assignment for this exact placement. Legacy unassigned threads and
// remote/migrating/revoked assignments fail closed rather than borrowing a
// retained drain factory.
func (s *Service) validateSteeringRoute(ctx context.Context, agentName string) error {
	if err := s.ValidatePromptAdmission(ctx, agentName); err != nil {
		return err
	}
	assignments, err := s.workerAssignments()
	if err != nil {
		return err
	}
	assignment, err := assignments.WorkerAssignment(ctx, agentName)
	if errors.Is(err, serve.ErrWorkerAssignmentNotFound) {
		return fmt.Errorf("%w: steering requires existing worker assignment", ErrServiceWorkerAssignmentNotFound)
	}
	if err != nil {
		return fmt.Errorf("read worker assignment before steering: %w", err)
	}
	switch assignment.State {
	case serve.SQLWorkerAssignmentActive:
	case serve.SQLWorkerAssignmentMigrating:
		return fmt.Errorf("%w: steering cannot write while checkout migration is unresolved", ErrServiceWorkerAssignmentMigrating)
	case serve.SQLWorkerAssignmentRevoked:
		return fmt.Errorf("%w: %s remains retired", ErrServiceWorkerAssignmentRevoked, agentName)
	default:
		return fmt.Errorf("%w: unknown worker assignment state %q", ErrServiceWorkerAssignmentConflict, assignment.State)
	}
	if assignment.Placement == "" || assignment.Placement != s.store.placementKey {
		return fmt.Errorf("%w: assigned placement %q", ErrServiceSteeringRemoteWorkspace, assignment.Placement)
	}
	// The assignment freeze is necessary but not sufficient: a migration hold
	// exists before BeginWorkerAssignmentMigration commits, and the drain scan
	// only waits for operational runs. Direct steering creates no run, so the
	// product-level migration row is the only evidence that covers the whole
	// freeze window. Writes remain conversation-log-only and the log is shared
	// SQL, but rejecting while any non-terminal migration row exists keeps the
	// operator-visible boundary simple: no new steering once migration starts.
	if migration, migErr := s.store.ServiceMigration(ctx, agentName); migErr == nil {
		switch migration.State {
		case ServiceMigrationCompleted, ServiceMigrationCancelled:
		default:
			return fmt.Errorf("%w: steering cannot write while checkout migration is in state %q", ErrServiceWorkerAssignmentMigrating, migration.State)
		}
	} else if !errors.Is(migErr, ErrServiceMigrationNotFound) {
		return fmt.Errorf("read migration state before steering: %w", migErr)
	}
	return nil
}

func (s *Service) workspaceFactoryFor(agentName string) *workspaceAgentFactory {
	s.factoriesMu.Lock()
	defer s.factoriesMu.Unlock()
	for _, factory := range s.factories {
		if factory.name == agentName {
			return factory
		}
	}
	return nil
}

// ValidateSteeringAdmission is the non-reserving product precheck for direct
// steering. Admission repeats it inside the worker immediately before the
// thread write; exposing it here lets HTTP reject remote, retired or migrating
// workspaces before storing a row that could never use the steering lane.
func (s *Service) ValidateSteeringAdmission(ctx context.Context, agentName string) error {
	return s.validateSteeringRoute(ctx, agentName)
}

// SteerPrompt writes operator guidance to an in-progress or paused turn using
// the framework's durable inbox semantics. key becomes schema.Message.ID, so a
// retry after an outcome-unknown filesystem/SQL/network result cannot duplicate
// the instruction in the model conversation. The workspace execution lock is
// deliberately not acquired here: the active invocation owns it while consuming
// steering, and steering itself only appends conversation input.
func (s *Service) SteerPrompt(ctx context.Context, agentName, thread, prompt, key string) error {
	if err := validateServicePromptKey(key); err != nil {
		return err
	}
	if prompt == "" {
		return errors.New("steering prompt is required")
	}
	if err := s.validateSteeringRoute(ctx, agentName); err != nil {
		return err
	}
	factory := s.workspaceFactoryFor(agentName)
	if factory == nil {
		return fmt.Errorf("%w: workspace factory is not local", ErrServiceSteeringRemoteWorkspace)
	}
	a, err := factory.build(ctx)
	if err != nil {
		return fmt.Errorf("construct steering workspace agent: %w", err)
	}
	message := schema.Message{
		ID:   key,
		Role: schema.RoleUser,
		Content: []schema.Block{{
			Type: schema.BlockText,
			Text: prompt,
		}},
	}
	return a.Steer(ctx, thread, message)
}

// steeringAnsweredInput reports whether the steering message with key crossed
// the exact race boundary where Steer answered an input wait instead of writing
// inbox guidance. Framework input answers preserve the message ID in the
// durable Resume payload, so scanning that immutable evidence is more precise
// than guessing from operational run state: a worker can still be unwinding
// after its invocation reached the input boundary.
func (s *Service) steeringAnsweredInput(ctx context.Context, thread, key string) (bool, error) {
	h, err := s.store.Threads.Open(ctx, thread, log.ReadOnly)
	if err != nil {
		return false, err
	}
	closed := false
	closeH := func() error {
		if closed {
			return nil
		}
		closed = true
		return h.Close()
	}
	defer closeH()
	all, err := log.All(ctx, h)
	if err != nil {
		return false, errors.Join(err, closeH())
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		return false, errors.Join(err, closeH())
	}
	answered := false
	for _, e := range path {
		if e.Type != log.Resume.Name() {
			continue
		}
		data, err := log.Resume.Decode(e)
		if err != nil {
			return false, errors.Join(err, closeH())
		}
		if !strings.HasPrefix(data.Key, "agent/input/") {
			continue
		}
		var payload struct {
			Messages []schema.Message `json:"messages"`
		}
		if err := json.Unmarshal(data.Value, &payload); err != nil {
			continue
		}
		for _, message := range payload.Messages {
			if message.ID == key {
				answered = true
				break
			}
		}
		if answered {
			break
		}
	}
	return answered, closeH()
}

// steeringWrittenInThread reports whether the steering payload for key is
// already durable through any delivery path: an inbox entry awaiting its
// model-step copy, an input-wait answer that preserved the message ID, or a
// keyed input receipt from the fallback queue path. Admission retries after
// outcome-unknown errors must check this union before choosing a path again:
// the framework deduplicates within each path but not across them, so a retry
// that switches from direct steering to fallback input (or back) would execute
// the operator's instruction twice.
func (s *Service) steeringWrittenInThread(ctx context.Context, thread, key string) (bool, error) {
	h, err := s.store.Threads.Open(ctx, thread, log.ReadOnly)
	if err != nil {
		return false, err
	}
	closed := false
	closeH := func() error {
		if closed {
			return nil
		}
		closed = true
		return h.Close()
	}
	defer closeH()
	all, err := log.All(ctx, h)
	if err != nil {
		return false, errors.Join(err, closeH())
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		return false, errors.Join(err, closeH())
	}
	written := false
	for _, e := range path {
		if written {
			break
		}
		switch e.Type {
		case "agent.inbox":
			var message schema.Message
			data, merr := json.Marshal(e.Data)
			if merr == nil && json.Unmarshal(data, &message) == nil && message.ID == key {
				written = true
			}
		case "agent/input":
			// Keyed input receipts are their own registered entry type with a
			// flat key field, distinct from durable Resume answers below.
			var receipt struct {
				Key string `json:"key"`
			}
			raw, merr := json.Marshal(e.Data)
			if merr == nil && json.Unmarshal(raw, &receipt) == nil && receipt.Key == key {
				written = true
			}
		case log.Resume.Name():
			data, derr := log.Resume.Decode(e)
			if derr != nil || !strings.HasPrefix(data.Key, "agent/input/") {
				continue
			}
			var payload struct {
				Messages []schema.Message `json:"messages"`
			}
			if json.Unmarshal(data.Value, &payload) != nil {
				continue
			}
			for _, message := range payload.Messages {
				if message.ID == key {
					written = true
					break
				}
			}
		}
	}
	return written, closeH()
}

// EnqueueContinuation publishes continuation-only recovery after a steering
// write answered an input wait outside any active invocation. It carries no
// user message; duplicate operational continuations may cost one bounded run,
// but they cannot duplicate operator text.
func (s *Service) EnqueueContinuation(ctx context.Context, agentName, thread string) (string, error) {
	if err := s.ValidatePromptAdmission(ctx, agentName); err != nil {
		return "", err
	}
	return s.server.EnqueueRunAs(ctx, serviceTenant, serviceUser, agentName, thread, agent.Input{})
}

// EnqueuePrompt queues new user input for a registered workspace agent under
// coder's fixed single-operator identity. Keeping this behind internal/t3
// prevents cmd/coder from importing x/serve or reconstructing framework input
// identity semantics while still letting the product intake API use the same
// durable queue as REST-created runs.
func (s *Service) EnqueuePrompt(ctx context.Context, agentName, thread, prompt string) (string, error) {
	return s.enqueuePrompt(ctx, agentName, thread, prompt, "")
}

// EnqueuePromptWithKey is the distributed-provisioning variant of prompt
// admission. Ordinary operator revisions use the generated run ID as their
// natural retry key, but provisioning can crash after queue publication and
// before its product lifecycle row reaches completed. A stable caller key lets
// durable replay recognize that logical first prompt instead of executing it as
// a second user turn when at-least-once queue delivery republishes the row.
func (s *Service) EnqueuePromptWithKey(ctx context.Context, agentName, thread, prompt, key string) (string, error) {
	return s.enqueuePromptWithKey(ctx, agentName, thread, prompt, key)
}

// ValidatePromptAdmission evaluates the durable routing/rotation fences that
// must reject chat input synchronously before coder stores an operator-visible
// message. It is a non-reserving precheck: x/serve's assignment-aware queue
// transaction remains the authoritative fence against races after validation.
func (s *Service) ValidatePromptAdmission(ctx context.Context, agentName string) error {
	// Product endpoints normally reject rotation before request decoding, but
	// admission is the last durable-write boundary and must not depend on every
	// future caller remembering that check. Already queued rows are unaffected:
	// they are consumed by workers rather than admitted through this method.
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return err
	}
	if assignments, err := s.workerAssignments(); err == nil {
		assignment, assignmentErr := assignments.WorkerAssignment(ctx, agentName)
		switch {
		case assignmentErr == nil && assignment.State == serve.SQLWorkerAssignmentRevoked:
			// The framework's assignment-aware admission transaction is the
			// authoritative fence. This product precheck exists so ordinary
			// revision/intake callers receive the stable revoked error even when
			// validation fails before queue publication; the local factory remains
			// registered only so already admitted work can drain.
			return fmt.Errorf("%w: %s remains retired", ErrServiceWorkerAssignmentRevoked, agentName)
		case assignmentErr != nil && !errors.Is(assignmentErr, serve.ErrWorkerAssignmentNotFound):
			return fmt.Errorf("read worker assignment before prompt admission: %w", assignmentErr)
		}
		// Decommission tombstones live outside the framework assignment table
		// because they retire an entire execution-domain token rather than one
		// task. Close the first-use/local-admission edge here as well: otherwise
		// a control-plane-only process that still scans a checkout could create
		// new routing authority for a placement whose workers correctly refuse
		// to start. Existing assignments for another placement remain unaffected.
		retired, retiredErr := s.store.ServicePlacementDecommissioned(ctx, s.store.placementKey)
		if retiredErr != nil {
			return fmt.Errorf("inspect local placement decommission before prompt admission: %w", retiredErr)
		}
		if retired {
			s.bindingsMu.RLock()
			_, locallyConstructible := s.bindings[agentName]
			s.bindingsMu.RUnlock()
			assignedToRetiredLocal := assignmentErr == nil && assignment.Placement == s.store.placementKey
			firstUseLocal := errors.Is(assignmentErr, serve.ErrWorkerAssignmentNotFound) && locallyConstructible
			if assignedToRetiredLocal || firstUseLocal {
				return fmt.Errorf("%w: placement %s is decommissioned", ErrServiceWorkerAssignmentConflict, s.store.placementKey)
			}
		}
	}
	return nil
}

func (s *Service) enqueuePromptWithKey(ctx context.Context, agentName, thread, prompt, key string, entries ...log.Entry) (string, error) {
	if err := validateServicePromptKey(key); err != nil {
		return "", err
	}
	return s.enqueuePrompt(ctx, agentName, thread, prompt, key, entries...)
}

func (s *Service) enqueuePrompt(ctx context.Context, agentName, thread, prompt, key string, entries ...log.Entry) (string, error) {
	if err := s.ValidatePromptAdmission(ctx, agentName); err != nil {
		return "", err
	}
	input := deep.UserMessages(deep.UserText(prompt))
	input.Key = key
	input.Entries = entries
	return s.server.EnqueueRunAs(ctx, serviceTenant, serviceUser, agentName, thread, input)
}

// InputReady reports whether a service thread is currently waiting for its
// next user input. It is a non-reserving admission check for product APIs:
// queue execution can still race with an approval answer or another worker.
// Product chat admission therefore treats it as a boundary probe only, never
// as proof that direct queue insertion is safe. Interrupted invocations and
// outcome-unknown effects are deliberately not input boundaries merely because
// they have no pending input await.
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

// WorkspaceRegistered reports whether this process can locally construct the
// task agent. Remote admission entries deliberately do not count here: the
// console uses this operational fact to distinguish local execution capability
// from placement-bound work owned by another worker domain.
func (s *Service) WorkspaceRegistered(name string) bool {
	_, ok := s.registry.Factory(name)
	return ok
}

// RemoteWorkspaceRegistered reports whether the control plane has imported an
// explicit remote admission entry for the agent. It is still not liveness
// evidence; it means only that queue admission can validate the agent and pin
// the remote placement copied from worker discovery.
func (s *Service) RemoteWorkspaceRegistered(name string) bool {
	for _, info := range s.registry.Catalog() {
		if info.Name == name {
			return info.Remote
		}
	}
	return false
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
	framework := handler
	handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Several x/serve operations are synchronous request-context work by
		// design: streaming runs/resumes, non-background approval resumes, and
		// non-background outcome reconciliation. coder deliberately does not
		// expose those compatibility shapes on any service mode. They are not
		// represented in the durable queue, so checkout migration drain could
		// not observe or fence them; on an explicit zero-worker control plane
		// they would also reconstruct and execute a coding agent in the wrong
		// process. Durable queue admission remains available for runs,
		// background resumes and background reconciles, while thread,
		// approval projection, polling and cancellation operations stay
		// available unchanged.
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
				message := "coder service does not execute coding workflows in request context; submit durable background work to worker processes"
				if s.controlPlaneOnly {
					message = "control-plane service does not execute coding workflows in request context; submit background work to independent coder worker processes"
				}
				if controlPlaneExecutionEndpoint(r) == "reconcile" {
					message = "coder service does not reconcile outcome-unknown effects in request context; submit a background reconcile to worker processes"
					if s.controlPlaneOnly {
						message = "control-plane service does not reconcile outcome-unknown effects in request context; submit a background reconcile to independent coder worker processes"
					}
				}
				http.Error(w, message, http.StatusConflict)
				return
			}
		}
		framework.ServeHTTP(w, r)
	})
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
	if s.reflectionCancel != nil {
		s.reflectionCancel()
		<-s.reflectionDone
	}
	// Stop directory renewal before waiting for execution shutdown. The row is
	// not removed yet: while x/serve drains or interrupts in-flight work the
	// worker genuinely still exists, and deleting it early would make a slow
	// close indistinguishable from a process with no executor.
	s.stopOperatorMessageAdmission()
	if s.migrationCancel != nil {
		s.migrationCancel()
	}
	if s.migrationDone != nil {
		<-s.migrationDone
	}
	if s.remoteCancel != nil {
		s.remoteCancel()
	}
	if s.remoteDone != nil {
		<-s.remoteDone
	}
	if s.heartbeatCancel != nil {
		s.heartbeatCancel()
	}
	if s.heartbeatDone != nil {
		<-s.heartbeatDone
	}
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
	// Graceful unregister is best-effort and deliberately late: crash safety
	// comes from heartbeat staleness, but removing the row here prevents a clean
	// restartless shutdown from looking like a lost worker for the retention
	// window. A bounded context is used because directory cleanup must not trap
	// process shutdown behind the same network failure it is reporting.
	if s.heartbeatDone != nil && s.store != nil {
		if queue, ok := s.store.Queue.(serviceWorkerHeartbeatQueue); ok {
			removeCtx, cancel := context.WithTimeout(context.Background(), serviceWorkerHeartbeatTimeout)
			err = errors.Join(err, queue.RemoveWorker(removeCtx, s.workerID))
			cancel()
		}
	}
	if s.store != nil {
		err = errors.Join(err, s.store.Close())
	}
	return err
}

// ExecutionPlacement returns the opaque placement equality token for this
// service's local execution domain. It is scheduling/provenance metadata, not
// a credential or isolation boundary; cmd uses it only to decide whether scan
// recovery may replace artifacts previously published by the same domain.
func (s *Service) ExecutionPlacement() string {
	if s == nil || s.store == nil {
		return ""
	}
	return s.store.placementKey
}

// ServiceArtifactReplicationAllowed reports whether this execution domain may
// replicate scan-observed artifact files for task. Unlike the per-run
// publication hook—which belongs to a worker that was already admitted through
// a placement-pinned queue row—scan replication is only a recovery mechanism.
// It therefore waits for the durable assignment row and refuses foreign or
// empty placements. This prevents a copied migration-target inventory from
// deleting or overwriting the source domain's review history before explicit
// reassignment. A revoked row with the same non-empty placement still permits
// replication: retirement closes new input but does not retroactively make
// already admitted drain or its locally produced review artifacts foreign.
func (s *Service) ServiceArtifactReplicationAllowed(ctx context.Context, task string) (bool, error) {
	assignment, err := s.WorkerAssignment(ctx, task)
	if errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return assignment.Placement != "" && assignment.Placement == s.store.placementKey, nil
}

// ReadServiceArtifact exposes a verified replicated review artifact through
// the service boundary. The framework kernel remains unaware of coder's
// product artifact schema; console endpoints consume this method only after
// their ordinary operator authentication and remote-task validation.
func (s *Service) ReadServiceArtifact(ctx context.Context, task, name string) (ServiceArtifact, error) {
	return s.store.ReadServiceArtifact(ctx, task, name)
}

// ServiceArtifactMetadata exposes only size/integrity metadata for console
// summaries. Keeping this separate prevents every detail refresh from copying
// a potentially large patch.diff merely to know whether it exists and how large it is.
func (s *Service) ServiceArtifactMetadata(ctx context.Context, task, name string) (ServiceArtifactMeta, error) {
	return s.store.ServiceArtifactMetadata(ctx, task, name)
}

// ReplaceServiceArtifacts publishes one atomic artifact snapshot through the
// exact backend generation owned by this service process. Scan-based workers
// use this rather than reopening service-store.json so a configuration
// rotation cannot split review artifacts into the replacement database while
// older admitted work is still draining through the original store.
func (s *Service) ReplaceServiceArtifacts(ctx context.Context, task string, snapshots []ServiceArtifactSnapshot) error {
	return s.store.ReplaceServiceArtifacts(ctx, task, snapshots)
}

// ListServiceArtifactMetadata exposes the bounded per-task metadata projection
// needed by migration crash cleanup without turning artifact transport into a
// general object-store listing API for cmd.
func (s *Service) ListServiceArtifactMetadata(ctx context.Context, task string) ([]ServiceArtifactMeta, error) {
	return s.store.ListServiceArtifactMetadata(ctx, task)
}

// ExecutionPlacement exposes the store-level execution-domain token before a
// Service is constructed. Worker startup uses it to reject a permanently
// decommissioned domain before opening queue consumers or publishing heartbeat.
func (s *ServiceStore) ExecutionPlacement() string {
	if s == nil {
		return ""
	}
	return s.placementKey
}

// LatestRunID uses the shared SQL projection ordered by update time. The
// framework HTTP listing merges local and shared rows in operational order.
// The client still checks the status of this id and all active runs.
func (s *Service) LatestRunID(ctx context.Context, thread string) string {
	queue, ok := s.store.Queue.(*serve.SQLQueue)
	if !ok || thread == "" {
		return ""
	}
	runs, err := queue.Runs(ctx, thread)
	if err != nil || len(runs) == 0 {
		return ""
	}
	return runs[0].ID
}

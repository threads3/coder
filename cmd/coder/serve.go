package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// serveHTTP is a narrow test seam around the blocking HTTP listener loop. Tests
// use it to inject the abnormal listener failure path; production behavior is
// exactly http.Server.Serve and no service state passes through the hook.
var serveHTTP = func(server *http.Server, listener net.Listener) error {
	return server.Serve(listener)
}

// newServiceHTTPServer centralizes the listener hardening shape. Header and
// full-request-body deadlines are especially important for the webhook route:
// it is intentionally not operator-token authenticated, so a slow unauthenticated
// upload must not be able to occupy one service goroutine indefinitely. The
// read deadline applies only while the request is being read, not to SSE or
// other long-lived response streams.
func newServiceHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
	}
}

// serveCommand runs coder's single-operator worker service. It exposes
// existing workspaces, explicit dynamic intake/scan, the framework REST/SSE
// kernel, and a small operator console over one shared SQL thread log and
// durable queue. Workspace-aware queue placement keeps dynamically scanned
// workers on rows they can construct, while remote execution, multi-tenant
// identity and richer console workflows remain later product slices; the
// invariant proven here is that
// every control operation crosses the same authenticated service boundary
// without weakening workspace execution isolation.
func serveCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("coder serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", "127.0.0.1:7788", "loopback listen address")
	workers := flags.Int("workers", 4, "queued run workers in this process (0 makes this a control-plane-only service)")
	tokenFile := flags.String("token-file", "", "operator bearer token file (default: <state>/threads3/sessions/service/operator-token)")
	model := flags.String("model", "", "default intake model in provider:name form")
	mode := flags.String("approve-mode", "ask", "default intake approval mode: plan, ask, auto, or yolo")
	governance := addBudgetFlags(flags)
	safetyFlags := addPolicyFlags(flags)
	sandbox := addSandboxFlags(flags)
	issuePollInterval := flags.Duration("issue-poll-interval", 30*time.Second, "GitHub issue watch poll interval (0 disables hosted issue polling)")
	webhookSecretFile := flags.String("github-webhook-secret-file", "", "GitHub webhook HMAC secret file (alternative to CODER_GITHUB_WEBHOOK_SECRET)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int { return commandError(ctx, stderr, err) }
	if flags.NArg() != 0 || *workers < 0 || *issuePollInterval < 0 || *issuePollInterval != 0 && *issuePollInterval < 5*time.Second {
		return fail(errors.New("usage: coder serve [--addr 127.0.0.1:7788] [--workers 4] [--token-file <path>] [--model provider:name] [--approve-mode mode] [--issue-poll-interval 30s] [--github-webhook-secret-file <path>] [run governance flags]; issue poll interval must be 0 or at least 5s"))
	}
	if err := t3.ValidateApprovalMode(*mode); err != nil {
		return fail(err)
	}
	if err := validateLoopbackAddr(*addr); err != nil {
		return fail(err)
	}
	state, err := workspace.StateDir()
	if err != nil {
		return fail(err)
	}
	budget, fallbackModels, err := governance.config()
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
	webhookSecret, err := loadGitHubWebhookSecret(*webhookSecretFile)
	if err != nil {
		return fail(err)
	}
	if len(webhookSecret) != 0 && *issuePollInterval == 0 {
		return fail(errors.New("GitHub webhook intake requires periodic issue polling as its crash-recovery backstop; choose an interval of at least 5s instead of 0"))
	}
	if len(webhookSecret) != 0 && os.Getenv("GITHUB_TOKEN") == "" && os.Getenv("GH_TOKEN") == "" {
		return fail(errors.New("GitHub webhook intake requires GITHUB_TOKEN or GH_TOKEN because externally triggered scans must not consume the small unauthenticated GitHub API quota"))
	}
	launch := taskLaunchSettings{
		Model:            *model,
		ApprovalMode:     *mode,
		Budget:           budget,
		FallbackModels:   fallbackModels,
		SandboxNetwork:   sandboxNetwork,
		SandboxReadRoots: sandboxReadRoots,
		Policy:           policySnapshot,
	}
	if *tokenFile == "" {
		*tokenFile = filepath.Join(state, "threads3", "sessions", "service", "operator-token")
	}
	workspaces, warnings := serviceWorkspaces(ctx, state)
	token, err := ensureServiceToken(*tokenFile)
	if err != nil {
		return fail(err)
	}
	if err := validateServiceTokenLocation(*tokenFile, workspaces); err != nil {
		return fail(err)
	}
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		return fail(err)
	}
	if *workers != 0 {
		if retired, err := store.ServicePlacementDecommissioned(ctx, store.ExecutionPlacement()); err != nil {
			_ = store.Close()
			return fail(fmt.Errorf("inspect embedded worker placement decommission: %w", err))
		} else if retired {
			_ = store.Close()
			fmt.Fprintf(stderr, "coder serve: placement %s is decommissioned; refusing to start embedded workers\n", store.ExecutionPlacement())
			return 0
		}
	}
	for _, warning := range warnings {
		fmt.Fprintln(stderr, "coder serve:", warning)
	}
	service, err := t3.NewService(t3.ServiceConfig{
		Store: store, Workers: *workers, Token: token,
		CurrentStoreFingerprint: func() (string, error) {
			return currentServiceStoreFingerprint(state)
		},
		// Zero is a deliberate CLI choice here because the flag default is four.
		// Keep the explicit framework opt-in separate so omitting Workers in a
		// ServiceConfig cannot accidentally turn an embedded service into a
		// control-plane-only process.
		DisableWorkers: *workers == 0,
	}, workspaces)
	if err != nil {
		return fail(err)
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		_ = service.Close()
		return fail(err)
	}
	issueWebhookWake := make(chan serviceIssueWebhookWake, githubWebhookWakeDepth)
	control := serviceControl{state: state, service: service, launch: launch, tokenFile: *tokenFile, restoreOps: newServiceRestoreTracker(), githubWebhookSecret: webhookSecret, githubWebhookWake: issueWebhookWake}
	// Embedded serve intentionally has no workspace filesystem watcher, but
	// already admitted migration and provisioning rows cannot wait for a manual
	// scan on the only process capable of materializing them. Registration and
	// discovery of pre-existing workspaces remain the explicit scan boundary;
	// SQL compare-and-swap claims make overlap with independent worker scans
	// safe.
	migrationCtx, stopMigrationWork := context.WithCancel(context.Background())
	migrationWorkDone := make(chan struct{})
	if *workers != 0 {
		migrationReporter := newWorkerWarningReporter(stderr)
		go func() {
			defer close(migrationWorkDone)
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				if err := processServiceMigrations(migrationCtx, state, service); err != nil {
					migrationReporter.report([]error{err})
				}
				if err := processServiceProvisions(migrationCtx, state, service, *tokenFile); err != nil {
					migrationReporter.report([]error{err})
				}
				select {
				case <-migrationCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	} else {
		// Keep shutdown ownership simple while preserving the split-plane
		// invariant: a pure control plane can coordinate migration rows but never
		// performs checkout mutation itself.
		close(migrationWorkDone)
	}
	// Hosted GitHub issue polling is control-plane coordination, not checkout
	// mutation. It therefore runs even in --workers 0 mode: the poller only reads
	// issue metadata and atomically writes dedupe/provisioning rows; the target
	// worker remains responsible for clone, model resolution, and execution.
	issueWatchCtx, stopIssueWatches := context.WithCancel(context.Background())
	issueWatchDone := make(chan struct{})
	if *issuePollInterval != 0 {
		issueReporter := newWorkerWarningReporter(stderr)
		githubClient := codergithub.ClientFromEnv()
		issuePoller := newServiceIssueWatchPoller()
		go func() {
			defer close(issueWatchDone)
			ticker := time.NewTicker(*issuePollInterval)
			defer ticker.Stop()
			runAll := func() {
				if err := issuePoller.process(issueWatchCtx, service, githubClient); err != nil && issueWatchCtx.Err() == nil {
					issueReporter.report([]error{err})
				}
			}
			runAll()
			for {
				select {
				case <-issueWatchCtx.Done():
					return
				case wake := <-issueWebhookWake:
					// Ticker and webhook work share this one goroutine so overlapping
					// triggers cannot run two mutable GitHub list scans for the same
					// watch concurrently. Queued duplicates are coalesced before the
					// authoritative fetch/scan so webhook bursts do not translate one
					// delivery into one GitHub API request. Admission dedupe remains in
					// SQL either way.
					for _, wake := range drainServiceIssueWebhookWakes(wake, issueWebhookWake) {
						if err := issuePoller.processRepository(issueWatchCtx, service, githubClient, wake.Owner, wake.Repo, wake.Number); err != nil && issueWatchCtx.Err() == nil {
							issueReporter.report([]error{err})
						}
					}
				case <-ticker.C:
					runAll()
				}
			}
		}()
	} else {
		close(issueWatchDone)
	}
	// Embedded workers are an execution domain just like independent `coder
	// worker` processes. Watch the permanent tombstone even though the control
	// plane shares this process; once retired, heartbeats/registration must stop
	// instead of silently continuing to drain or advertise the old placement.
	decommissioned := make(chan struct{})
	retireWatchCtx, stopRetireWatch := context.WithCancel(context.Background())
	retireWatchDone := make(chan struct{})
	if *workers != 0 {
		retireReporter := newWorkerWarningReporter(stderr)
		go func() {
			defer close(retireWatchDone)
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				retired, err := service.ServicePlacementDecommissioned(retireWatchCtx, service.ExecutionPlacement())
				if err != nil {
					retireReporter.report([]error{fmt.Errorf("inspect embedded worker placement decommission: %w", err)})
				} else if retired {
					fmt.Fprintf(stderr, "coder serve: placement %s was decommissioned; shutting down embedded workers\n", service.ExecutionPlacement())
					close(decommissioned)
					return
				}
				select {
				case <-retireWatchCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	} else {
		close(retireWatchDone)
	}
	server := newServiceHTTPServer(control.handler(token, service.Handler()))
	serveErr := make(chan error, 1)
	go func() { serveErr <- serveHTTP(server, listener) }()
	workerDescription := fmt.Sprintf("%d embedded workers", *workers)
	if *workers == 0 {
		workerDescription = "control-plane only (execution requires independent coder worker processes)"
	}
	fmt.Fprintf(stderr, "coder service listening on http://%s (%d workspace agents, %s; token file %s)\n", listener.Addr(), len(workspaces), workerDescription, *tokenFile)
	var runErr error
	shutdownHTTP := func() {
		// Stop hosted intake automation before graceful HTTP shutdown begins. An
		// in-flight poll is allowed to unwind, but no new GitHub round should keep
		// admitting work while the control plane is trying to close its stores.
		stopIssueWatches()
		// Close the restore gate before HTTP shutdown starts. A request goroutine
		// that is already inside rollback is counted to completion; one that is
		// scheduled only after this point rejects before mutation, so waiting
		// below cannot race a brand-new rollback.
		control.closeRestoresForShutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		runErr = server.Shutdown(shutdownCtx)
		cancel()
		if runErr != nil {
			// Shutdown can expire while a streaming request or queued invocation is
			// still unwinding. Closing the listener/connections lets Service.Close
			// cancel the durable workers rather than waiting forever for HTTP.
			_ = server.Close()
		}
	}
	select {
	case <-ctx.Done():
		shutdownHTTP()
	case <-decommissioned:
		shutdownHTTP()
	case err := <-serveErr:
		// An abnormal listener failure bypasses graceful HTTP shutdown, but it is
		// still service shutdown. Stop hosted polling before waiting on its done
		// channel; otherwise the process can hang forever with no listener.
		stopIssueWatches()
		control.closeRestoresForShutdown()
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	}
	// The five-second HTTP shutdown deadline protects ordinary long-lived
	// streaming connections. It is not a safe rollback deadline: after that
	// timeout server.Close can stop the listener while an already accepted
	// restore continues on its cancellation-independent context. Wait for those
	// restorations before closing the SQL service store or returning from main;
	// process exit in the middle of Git/file restoration is exactly the partial
	// rollback this endpoint exists to prevent.
	control.waitRestores()
	stopMigrationWork()
	<-migrationWorkDone
	stopRetireWatch()
	<-retireWatchDone
	<-issueWatchDone
	closeErr := service.Close()
	if err := errors.Join(runErr, closeErr); err != nil && ctx.Err() == nil {
		return fail(err)
	}
	if closeErr != nil {
		return fail(closeErr)
	}
	if ctx.Err() != nil {
		return exitCode(t3.Cancelled)
	}
	return 0
}

// validateServiceTokenLocation keeps the service control-plane credential out
// of every exported checkout. File tools are workspace-confined rather than
// shell-policy-confined, so accepting a custom token file inside a workspace
// would let the model read operator credentials through an ordinary read_file
// call even though the default sessions subtree is hidden from shell commands.
func validateServiceTokenLocation(path string, workspaces []t3.ServiceWorkspace) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fmt.Errorf("resolve service token file: %w", err)
	}
	for _, workspace := range workspaces {
		root := workspace.Config.Workdir
		if root == "" {
			continue
		}
		if canonical, err := filepath.EvalSymlinks(root); err == nil {
			root = canonical
		}
		if resolved == root {
			return fmt.Errorf("service token file %q must not be inside exported workspace %q", abs, root)
		}
		if rel, err := filepath.Rel(root, resolved); err == nil && filepath.IsLocal(rel) {
			return fmt.Errorf("service token file %q must not be inside exported workspace %q", abs, root)
		}
	}
	return nil
}

// validateLoopbackAddr keeps v0's bearer-token HTTP transport off physical
// networks. Remote service access needs TLS/OIDC or a reverse proxy design;
// accepting a token alone on an unencrypted wildcard listener would expose
// both the token and full workspace execution capability.
func validateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("coder serve v0 only supports loopback listen addresses")
	}
	return nil
}

// serviceWorkspaces validates and exports every recorded task workspace. The
// service does not take task locks at registration time: a workspace is locked
// only for the lifetime of one invocation, so a paused approval does not block
// later CLI inspection or the approval resume that unblocks it.
func serviceWorkspaces(ctx context.Context, state string) ([]t3.ServiceWorkspace, []error) {
	items, warnings := workspace.ListPartial(state)
	out := make([]t3.ServiceWorkspace, 0, len(items))
	for _, item := range items {
		exported, err := serviceWorkspaceFor(ctx, state, item.ID)
		if err != nil {
			warnings = append(warnings, fmt.Errorf("skip %s: %w", item.ID, err))
			continue
		}
		out = append(out, exported)
	}
	return out, warnings
}

// serviceWorkspaceConfig reads the current durable task settings for one
// exported workspace. validateStore is true only when a workspace is first
// being registered or inspected as current configuration: there the strict
// backend/endpoint migration check is part of the fail-closed boundary. The
// per-operation reload hook passes false because execution never opens that
// current config; it receives the worker process's already-open store. That
// distinction is what lets rows admitted before a credential/endpoint rotation
// drain on their original backend instead of being terminal-acked unread,
// while HTTP admission and registration separately reject new work until the
// operator deliberately restarts service and workers.
func serviceWorkspaceConfig(ctx context.Context, state, id string, validateStore bool) (t3.Config, error) {
	w, err := workspace.Open(ctx, state, id)
	if err != nil {
		return t3.Config{}, err
	}
	if w.Model == "" || w.ApprovalMode == "" {
		return t3.Config{}, errors.New("task does not have recorded session settings")
	}
	cfg, err := taskConfigWithStoreValidation(state, w, validateStore)
	if err != nil {
		return t3.Config{}, err
	}
	// The service injects its already-open shared store object. Clearing the
	// standalone reopen path/config is not merely an optimization: it makes
	// accidental ownership of two backend connections by one agent explicit
	// instead of creating avoidable write contention.
	cfg.SessionStorePath = ""
	cfg.SessionStoreConfig = nil
	return cfg, nil
}

// ensureServiceToken reads or creates the local operator credential. The token
// itself is never printed: shell history and service logs must not become the
// secret store. The state file is mode 0600 and replacement is atomic so a
// crash cannot leave a partially written credential that sometimes
// authenticates and sometimes does not.
func ensureServiceToken(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(abs); err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("service token file %q is not a regular file", abs)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("service token file %q must not be readable or writable by group/other users", abs)
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return "", err
		}
		token := strings.TrimSpace(string(raw))
		if len(token) < 32 {
			return "", errors.New("service token file is too short; replace it with at least 32 random characters")
		}
		return token, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".service-token-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		return "", err
	}
	if dir, err := os.Open(filepath.Dir(abs)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return token, nil
}

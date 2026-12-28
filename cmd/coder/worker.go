package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

// ephemeralWorkerToken creates the bearer credential required by the embedded
// x/serve kernel without persisting it. coder worker deliberately opens no
// network listener; if a future refactoring accidentally exposed the handler,
// this per-process random token still would not give local callers a usable
// control-plane credential.
func ephemeralWorkerToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// workerWarningReporter suppresses repeated scan warnings. A corrupt task
// record otherwise produces the same diagnostic on every watcher tick and can
// drown the operational signal that a new workspace was registered.
type workerWarningReporter struct {
	stderr io.Writer
	seen   map[string]struct{}
}

func newWorkerWarningReporter(stderr io.Writer) *workerWarningReporter {
	return &workerWarningReporter{stderr: stderr, seen: map[string]struct{}{}}
}

func (r *workerWarningReporter) report(warnings []error) {
	for _, warning := range warnings {
		if warning == nil {
			continue
		}
		text := warning.Error()
		if _, ok := r.seen[text]; ok {
			continue
		}
		r.seen[text] = struct{}{}
		fmt.Fprintln(r.stderr, "coder worker:", text)
	}
}

// scanWorkerWorkspaces is the worker pool's dynamic registration step. coder
// task records are already durable operator-owned metadata, so a worker does
// not need an authenticated control-plane callback merely to discover a new
// workspace on the same host. tokenFile is not read here; its path is still
// needed for the same protected-credential location validation as service scan,
// because an in-place workspace must never become executable while it contains
// the control-plane token. Registration remains explicit in the SQL queue
// sense: scanning only makes an agent constructible; it never submits input or
// starts work by itself.
func scanWorkerWorkspaces(ctx context.Context, state string, service *t3.Service, tokenFile string, reporter *workerWarningReporter) int {
	registered, _, warnings := scanServiceWorkspacesWithMigrations(ctx, state, service, tokenFile)
	reporter.report(warnings)
	return registered
}

// workerCommand runs queue workers without exposing coder's HTTP control
// plane. Every worker opens the same shared SQLite thread log/queue and scans
// the same operator state directory, so several local processes can form a
// small worker pool. Correctness across those processes comes from threads3's
// SQL queue leases/placement filters and thread writer leases plus coder's
// checkout lock; this command does not add a second locking authority.
func workerCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	_ = stdout // Worker diagnostics belong on stderr; stdout stays machine-clean.
	flags := flag.NewFlagSet("coder worker", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workers := flags.Int("workers", 4, "queued run workers in this process")
	scanInterval := flags.Duration("scan-interval", 2*time.Second, "workspace registration scan interval")
	tokenFile := flags.String("token-file", "", "service token file used only for workspace-location validation (default: <state>/threads3/sessions/service/operator-token)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int { return commandError(ctx, stderr, err) }
	if flags.NArg() != 0 || *workers <= 0 || *scanInterval <= 0 {
		return fail(errors.New("usage: coder worker [--workers 4] [--scan-interval 2s] [--token-file <path>]"))
	}
	state, err := workspace.StateDir()
	if err != nil {
		return fail(err)
	}
	if team.IsHome(state) {
		return fail(errors.New("team directories require embedded workers; use coder team serve"))
	}
	if *tokenFile == "" {
		*tokenFile = filepath.Join(state, "threads3", "sessions", "service", "operator-token")
	}
	// Register every already valid workspace before the x/serve kernel starts.
	// Server construction starts queue workers immediately; pre-registration
	// prevents an old durable queue row from being leased by this new process
	// before its agent factory exists.
	workspaces, warnings := serviceWorkspaces(ctx, state)
	// The worker never uses the token to authenticate, but the service token's
	// path is a protected-control-plane location. Apply the same startup
	// invariant as coder serve before any automatic registration: an exported
	// in-place checkout must never contain that credential.
	if err := validateServiceTokenLocation(*tokenFile, workspaces); err != nil {
		return fail(err)
	}
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		return fail(err)
	}
	// A decommission tombstone is permanent and checked before opening queue
	// consumers. Otherwise an operator could migrate every task away, retire the
	// domain, and still have a forgotten process resume heartbeat/admission the
	// next time it starts with the same placement identity.
	if retired, err := store.ServicePlacementDecommissioned(ctx, store.ExecutionPlacement()); err != nil {
		_ = store.Close()
		return fail(fmt.Errorf("inspect worker placement decommission: %w", err))
	} else if retired {
		_ = store.Close()
		fmt.Fprintf(stderr, "coder worker: placement %s is decommissioned; refusing to start\n", store.ExecutionPlacement())
		return 0
	}
	token, err := ephemeralWorkerToken()
	if err != nil {
		_ = store.Close()
		return fail(fmt.Errorf("create worker-local service credential: %w", err))
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: *workers, Token: token, CurrentStoreFingerprint: func() (string, error) {
		return currentServiceStoreFingerprint(state)
	}}, workspaces)
	if err != nil {
		return fail(err)
	}
	reporter := newWorkerWarningReporter(stderr)
	reporter.report(warnings)
	registered := scanWorkerWorkspaces(ctx, state, service, *tokenFile, reporter)
	if registered != 0 {
		fmt.Fprintf(stderr, "coder worker: registered %d workspace agents\n", registered)
	}
	fmt.Fprintf(stderr, "coder worker running (%d workers, %d initial workspace agents, scan every %s)\n", *workers, len(workspaces), scanInterval.String())

	ticker := time.NewTicker(*scanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := service.Close(); err != nil {
				return fail(err)
			}
			// SIGTERM/SIGINT are the normal operational shutdown path for a
			// worker process. A clean durable-worker shutdown is success even
			// though the command context reports cancellation.
			return 0
		case <-ticker.C:
			retired, err := service.ServicePlacementDecommissioned(ctx, service.ExecutionPlacement())
			if err != nil {
				reporter.report([]error{fmt.Errorf("inspect worker placement decommission: %w", err)})
				continue
			}
			if retired {
				fmt.Fprintf(stderr, "coder worker: placement %s was decommissioned; shutting down\n", service.ExecutionPlacement())
				if err := service.Close(); err != nil {
					return fail(err)
				}
				return 0
			}
			if registered := scanWorkerWorkspaces(ctx, state, service, *tokenFile, reporter); registered != 0 {
				fmt.Fprintf(stderr, "coder worker: registered %d workspace agents\n", registered)
			}
		}
	}
}

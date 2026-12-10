package t3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/threads3/threads3/integrations/store/sqlite"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/x/serve"
)

const serviceSQLScope = "coder-service"

// ServiceStorePath is the single on-host database shared by service workers
// and newly launched CLI tasks. It deliberately lives below the threads3
// sessions subtree: x/code already denies that whole subtree to shell commands,
// while a database elsewhere in the config directory could be readable in the
// broad offline shell view.
func ServiceStorePath(state string) string {
	return filepath.Join(state, "threads3", "sessions", "service", "coder.db")
}

// ServiceThreadID is the hierarchical single-operator principal prefix used
// for new service-backed CLI tasks. x/serve's authenticated namespace checks
// require tenant/user/thread IDs; keeping the same prefix for CLI-created
// threads lets the operator inspect and resume them through the service API.
func ServiceThreadID(taskID string) string {
	return serviceTenant + "/" + serviceUser + "/" + taskID
}

// configuredThreadStore resolves Config's service-store forms. An explicit
// store is owned by the caller (the service process); a path is opened and
// owned by the returned closer. Returning nil for both selects x/code's
// legacy per-project JSONL store.
func configuredThreadStore(cfg Config) (log.Store, func() error, error) {
	if cfg.SessionStore != nil && cfg.SessionStorePath != "" {
		return nil, nil, errors.New("session store and session store path are mutually exclusive")
	}
	if cfg.SessionStore != nil {
		return cfg.SessionStore, nil, nil
	}
	if cfg.SessionStorePath == "" {
		return nil, nil, nil
	}
	threads, closer, err := openSQLThreadStore(cfg.SessionStorePath)
	if err != nil {
		return nil, nil, err
	}
	return threads, closer.Close, nil
}

// openSQLThreadStore opens only the thread-log half of the service database.
// Standalone CLI commands use it so they do not create queue workers merely to
// resume or inspect one task.
func openSQLThreadStore(path string) (log.Store, io.Closer, error) {
	db, err := openServiceSQLite(path)
	if err != nil {
		return nil, nil, err
	}
	threads, err := log.NewSQL(db.Writer(), log.SQLite, serviceSQLScope)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return threads, db, nil
}

// ServiceStore is the shared persistence bundle used by a coder service
// process. Threads is the authoritative coding conversation log; Queue is the
// durable at-least-once runner queue. Both share SQLite's serialized writer so
// one database file is the single-host service backend.
type ServiceStore struct {
	Threads log.Store
	Queue   serve.Queue
	db      io.Closer
}

// OpenServiceStore opens the shared service database, creating the small
// thread-log and queue schemas when needed. The SQLite integration is used as
// the opening layer because it owns the audited WAL, busy-timeout and
// synchronous pragmas; its additional reference-store tables are inert here
// and keep this package dependent on one supported database opening path
// rather than a copied DSN string.
func OpenServiceStore(path string) (*ServiceStore, error) {
	db, err := openServiceSQLite(path)
	if err != nil {
		return nil, err
	}
	threads, err := log.NewSQL(db.Writer(), log.SQLite, serviceSQLScope)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	queue, err := serve.NewSQLQueue(db.Writer(), log.SQLite, serviceSQLScope)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &ServiceStore{Threads: threads, Queue: queue, db: db}, nil
}

// Close releases the database. The log store and queue do not own it.
func (s *ServiceStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// openServiceSQLite rejects symlink relocation before opening the database.
// The content is a sensitive service backend: conversation transcripts, shell
// commands and pending approvals all flow through it. Following a symlink out
// of the hidden sessions subtree would defeat the shell confinement boundary
// that x/code derives from the configured sessions location.
func openServiceSQLite(path string) (*sqlite.Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create service store directory: %w", err)
	}
	// Symlinked user/state roots are legitimate (x/code canonicalizes the
	// configured root the same way). The sessions subtree itself remains
	// fail-closed because replacing that interior component could move hidden
	// transcripts outside the shell policy path after x/code computed it.
	for _, path := range []string{filepath.Dir(dir), dir} {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("service sessions path %q must not relocate through a symlink", path)
		}
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve service store directory: %w", err)
	}
	dbPath := filepath.Join(resolved, filepath.Base(abs))
	if info, err := os.Lstat(dbPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("service store %q must not be a symlink", dbPath)
	}
	db, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open service store: %w", err)
	}
	return db, nil
}

// ReadServiceTranscriptAtPath opens the shared thread store only long enough
// to reconstruct artifact evidence. Artifact generation is once per terminal
// run, so this small extra SQLite connection is preferable to threading a
// service-owned store handle back through workspace registration closures;
// the underlying SQLite integration already serializes writers and uses its
// audited busy-timeout behavior for concurrent service readers.
func ReadServiceTranscriptAtPath(ctx context.Context, path, rootThread string, cursors map[string]int64) (ServiceTranscript, error) {
	threads, closer, err := openSQLThreadStore(path)
	if err != nil {
		return ServiceTranscript{}, err
	}
	defer closer.Close()
	return ReadServiceTranscript(ctx, threads, rootThread, cursors)
}

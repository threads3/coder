package t3

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
	// placementHost is the stable random identity of the local execution
	// domain using this database. It is not a secret and never leaves the
	// service directory except as an input to opaque workspace placement
	// hashes; making it random rather than a host name avoids both machine
	// renames and accidental collisions between two machines with the same
	// hostname or state path.
	placementHost string
	sqlQueue      *serve.SQLQueue
	db            io.Closer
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
	placementHost, err := ensureServicePlacementHost(path)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &ServiceStore{Threads: threads, Queue: queue, placementHost: placementHost, sqlQueue: queue, db: db}, nil
}

// SetQueuePlacementFilter atomically replaces the workspace placement keys
// this process may dequeue. internal/t3 keeps the concrete framework type
// behind this small method so cmd/coder never imports x/serve merely to
// update scheduling state after a dynamic workspace scan.
func (s *ServiceStore) SetQueuePlacementFilter(placements ...string) error {
	if s == nil || s.sqlQueue == nil {
		return errors.New("service SQL queue is required for placement filtering")
	}
	return s.sqlQueue.SetPlacementFilter(placements...)
}

// workspacePlacementKey derives the opaque equality token shared by the
// control plane that admits a workspace run and every worker on the same local
// execution domain. The public workspace name and path are hashed rather than
// copied so queue metadata discloses neither task naming nor operator directory
// layout. Both inputs matter: the name distinguishes multiple task agents that
// happen to share one checkout, while the path prevents a same-named stale
// record on another machine from matching an unrelated local directory. Hash
// input also includes the stable random placement host because two machines may
// use the same absolute path spelling for unrelated checkouts. SHA-256 hex is
// short enough for the framework's 191-byte key bound and is valid portable
// UTF-8.
func workspacePlacementKey(host, name, workdir string) string {
	sum := sha256.Sum256([]byte(host + "\x00" + name + "\x00" + filepath.Clean(workdir)))
	return "ws-" + hex.EncodeToString(sum[:])
}

// ensureServicePlacementHost reads or creates the stable random identity for
// this service database directory. The file lives in the same protected
// sessions subtree as the database even though it is only scheduling identity,
// not a credential. Creation never publishes an incomplete final path: the
// bytes are written and synced to a temporary file first, then a hard-link
// operation atomically either wins the final name or loses to another creator.
// A corrupt final file still fails closed because silently minting a new
// identity would strand every already queued row under the old placement keys.
func ensureServicePlacementHost(dbPath string) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(abs), "placement-host-id")
	readExisting := func() (string, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read service placement host identity: %w", err)
		}
		id := strings.TrimSpace(string(raw))
		decoded, err := hex.DecodeString(id)
		if err != nil || len(decoded) != 32 {
			return "", fmt.Errorf("service placement host identity %q is corrupt", path)
		}
		return id, nil
	}
	if id, err := readExisting(); err == nil {
		return id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var randomness [32]byte
	if _, err := rand.Read(randomness[:]); err != nil {
		return "", fmt.Errorf("create service placement host identity: %w", err)
	}
	id := hex.EncodeToString(randomness[:])

	// CreateTemp chooses a hidden sibling on the same filesystem, so the later
	// hard link is atomic and cannot cross devices. Write the complete content
	// before the final name exists; a crash here leaves only an inert temporary
	// file rather than a permanently corrupt empty identity at the final path.
	file, err := os.CreateTemp(filepath.Dir(path), ".placement-host-id-*")
	if err != nil {
		return "", fmt.Errorf("create service placement host identity: %w", err)
	}
	tmpName := file.Name()
	// CreateTemp also applies the process umask. The identity is not a
	// credential, but future service processes must always be able to read it;
	// make the owner-only mode explicit just like the adjacent token path.
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("chmod service placement host identity: %w", err)
	}
	if _, err := file.WriteString(id + "\n"); err != nil {
		_ = file.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("write service placement host identity: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("sync service placement host identity: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("close service placement host identity: %w", err)
	}

	// os.Link is the portable no-replace publication primitive available in Go:
	// it either atomically creates the final hard link or fails because another
	// creator won. Rename cannot provide that race-free no-replace contract on
	// both POSIX and Windows. Filesystems without hard-link support fail closed
	// instead of reintroducing a visible partially written identity file.
	if err := os.Link(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		if existing, readErr := readExisting(); readErr == nil {
			return existing, nil
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return "", readErr
		}
		return "", fmt.Errorf("publish service placement host identity: %w", err)
	}
	if err := os.Remove(tmpName); err != nil {
		return "", fmt.Errorf("remove temporary service placement host identity: %w", err)
	}
	// The file content is durable only together with its directory entry. If a
	// power-loss recovery can lose the entry, the next process would mint a new
	// identity and every already committed queue row under the old placement
	// keys would become invisible even though SQLite preserved the rows.
	if err := syncServiceDirectory(filepath.Dir(path)); err != nil {
		return "", fmt.Errorf("sync service placement host directory: %w", err)
	}
	return id, nil
}

// syncServiceDirectory flushes one parent directory after creating the
// placement identity file. The small platform-specific helper exists because
// Windows requires a write-capable directory handle while POSIX handles opened
// read-only can be fsynced directly.
func syncServiceDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return syncServiceDirectoryHandle(dir)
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

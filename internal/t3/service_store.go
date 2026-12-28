package t3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgxpool"
	storemysql "github.com/threads3/threads3/integrations/store/mysql"
	storepostgres "github.com/threads3/threads3/integrations/store/postgres"
	"github.com/threads3/threads3/integrations/store/sqlite"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/x/serve"
)

const serviceSQLScope = "coder-service"

const (
	// ServiceStoreBackendSQLite is the default single-host backend. Its database
	// path remains fixed below ServiceDir so x/code's sessions-shell denial also
	// covers transcripts and approvals.
	ServiceStoreBackendSQLite = "sqlite"
	// ServiceStoreBackendPostgres and ServiceStoreBackendMySQL are shared-network
	// SQL backends. They are operational infrastructure only: coder still requires
	// every worker that shares the queue to scan an equivalent local workspace
	// inventory, and this slice does not implement remote workspace assignment.
	ServiceStoreBackendPostgres = "postgres"
	ServiceStoreBackendMySQL    = "mysql"
)

// ServiceStoreConfig selects the SQL backend used for the shared thread log and
// queue. It is loaded from service-store.json rather than task records because
// DSNs can contain credentials and must not be copied into every workspace.json.
// The fixed file lives in the same protected service directory as operator-token.
type ServiceStoreConfig struct {
	Backend string `json:"backend"`
	DSN     string `json:"dsn,omitempty"`
}

// serviceStoreConfigMaxBytes keeps a corrupted or accidentally replaced config
// from becoming an unbounded memory read. A backend name plus DSN is orders of
// magnitude smaller; legitimate non-secret settings belong in explicit fields,
// not in arbitrary trailing JSON.
const serviceStoreConfigMaxBytes = 64 * 1024

// ServiceDir is the protected per-operator service directory. It holds the
// SQLite database, operator token, placement identity and optional backend
// configuration; x/code already denies shell reads below this sessions subtree.
func ServiceDir(state string) string {
	return filepath.Join(state, "threads3", "sessions", "service")
}

// ServiceStoreConfigPath is the fixed backend configuration location. Keeping
// it fixed matters for safety: a symlink or operator-supplied arbitrary path
// could move credentials outside the protected sessions subtree.
func ServiceStoreConfigPath(state string) string {
	return filepath.Join(ServiceDir(state), "service-store.json")
}

// LoadServiceStoreConfig reads the optional backend configuration. Absence
// means the historical SQLite backend. A present file is strict: owner-only,
// regular, one JSON object, no unknown fields, and a supported backend. Error
// text deliberately never echoes the DSN because it may contain a password.
func LoadServiceStoreConfig(state string) (ServiceStoreConfig, error) {
	serviceDir, err := prepareServiceDir(ServiceDir(state))
	if err != nil {
		return ServiceStoreConfig{}, err
	}
	path := filepath.Join(serviceDir, "service-store.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, nil
	}
	if err != nil {
		return ServiceStoreConfig{}, fmt.Errorf("inspect service store config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return ServiceStoreConfig{}, fmt.Errorf("service store config %q is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return ServiceStoreConfig{}, fmt.Errorf("service store config %q must not be readable or writable by group/other users", path)
	}
	if info.Size() > serviceStoreConfigMaxBytes {
		return ServiceStoreConfig{}, fmt.Errorf("service store config %q exceeds %d bytes", path, serviceStoreConfigMaxBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ServiceStoreConfig{}, fmt.Errorf("read service store config: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var cfg ServiceStoreConfig
	if err := decoder.Decode(&cfg); err != nil {
		return ServiceStoreConfig{}, fmt.Errorf("parse service store config: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return ServiceStoreConfig{}, errors.New("service store config must contain exactly one JSON object")
	}
	cfg.Backend = strings.TrimSpace(cfg.Backend)
	cfg.DSN = strings.TrimSpace(cfg.DSN)
	switch cfg.Backend {
	case ServiceStoreBackendSQLite:
		if cfg.DSN != "" {
			return ServiceStoreConfig{}, errors.New("sqlite service store config must not contain a DSN")
		}
	case ServiceStoreBackendPostgres, ServiceStoreBackendMySQL:
		if cfg.DSN == "" {
			return ServiceStoreConfig{}, fmt.Errorf("%s service store config requires a DSN", cfg.Backend)
		}
	default:
		return ServiceStoreConfig{}, errors.New("service store backend must be sqlite, postgres, or mysql")
	}
	return cfg, nil
}

// ServiceStorePath is the single on-host database shared by service workers
// and newly launched CLI tasks. It deliberately lives below the threads3
// sessions subtree: x/code already denies that whole subtree to shell commands,
// while a database elsewhere in the config directory could be readable in the
// broad offline shell view.
func ServiceStorePath(state string) string {
	return filepath.Join(ServiceDir(state), "coder.db")
}

// ServiceThreadID is the hierarchical single-operator principal prefix used
// for new service-backed CLI tasks. x/serve's authenticated namespace checks
// require tenant/user/thread IDs; keeping the same prefix for CLI-created
// threads lets the operator inspect and resume them through the service API.
func ServiceThreadID(taskID string) string {
	return serviceTenant + "/" + serviceUser + "/" + taskID
}

// serviceForkThreadID maps an interactive /fork argument into the same
// authenticated service namespace as service-backed top-level task threads.
// x/code intentionally keeps fork IDs opaque and exact; coder's service API,
// however, can only read tenant/user-prefixed threads. Without this mapping a
// plain `/fork my-branch` creates the valid framework thread `my-branch` but
// then becomes invisible to the console's transcript, approval and revision
// controls. Shared-store task configs always carry AgentName, so prefer that
// stable task identity over deriving a root from an already nested fork.
func serviceForkThreadID(cfg Config, thread, requested string) string {
	if cfg.SessionStore == nil && cfg.SessionStorePath == "" && cfg.SessionStoreConfig == nil {
		return requested
	}
	if requested != "" {
		parts := strings.Split(requested, "/")
		if len(parts) >= 3 && parts[0] == serviceTenant && parts[1] == serviceUser {
			return requested
		}
	} else {
		// The TUI hook cannot return an error, while an empty return means
		// x/code will generate a random top-level fork outside the service
		// namespace. Match x/code's 64-bit random fork suffix locally instead;
		// panic is preferable to a deterministic fallback because these IDs are
		// durable routing identities and collisions must not be hidden.
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			panic(err)
		}
		requested = "fork-" + hex.EncodeToString(raw[:])
	}
	root := ""
	if cfg.AgentName != "" {
		root = ServiceThreadID(cfg.AgentName)
	} else if parts := strings.Split(thread, "/"); len(parts) >= 3 && parts[0] == serviceTenant && parts[1] == serviceUser {
		root = strings.Join(parts[:3], "/")
	}
	if root == "" {
		// A legacy shared-store record without a durable task identity cannot
		// be mapped honestly. Preserve framework behavior rather than inventing
		// a tenant path that may belong to a different task.
		return requested
	}
	return root + "/fork/" + requested
}

// configuredThreadStore resolves Config's service-store forms. An explicit
// store is owned by the caller (the service process); path/config forms are
// opened and owned by the returned closer. Returning nil for both selects
// x/code's legacy per-project JSONL store.
func configuredThreadStore(ctx context.Context, cfg Config) (log.Store, func() error, error) {
	forms := 0
	for _, present := range []bool{cfg.SessionStore != nil, cfg.SessionStorePath != "", cfg.SessionStoreConfig != nil} {
		if present {
			forms++
		}
	}
	if forms > 1 {
		return nil, nil, errors.New("session store object, path, and config are mutually exclusive")
	}
	if cfg.SessionStore != nil {
		return cfg.SessionStore, nil, nil
	}
	if cfg.SessionStorePath != "" {
		threads, closer, err := openSQLThreadStore(cfg.SessionStorePath)
		if err != nil {
			return nil, nil, err
		}
		return threads, closer.Close, nil
	}
	if cfg.SessionStoreConfig != nil {
		threads, closer, err := openSQLThreadStoreConfig(ctx, *cfg.SessionStoreConfig, "")
		if err != nil {
			return nil, nil, err
		}
		return threads, closer.Close, nil
	}
	return nil, nil, nil
}

// serviceSQLBackend is the small common surface coder needs from the three
// threads3 SQL integrations. log.NewSQLContext and serve.NewSQLQueueContext
// deliberately use the writer pool: queue admission/lease mutation and log
// ownership are write path operations, and keeping one adapter object per
// backend avoids copying dialect-specific DSN or migration logic into coder.
type serviceSQLBackend struct {
	writer  *sql.DB
	dialect log.SQLDialect
	closer  io.Closer
}

// ServiceStoreEndpoint returns the non-secret logical database endpoint used
// for migration detection in task records. It intentionally excludes passwords
// and TLS/credentials parameters: rotating a password for the same database is
// operational configuration, while pointing at another host, socket, database
// or PostgreSQL search_path is a different logical store for unqualified
// schema tables. The canonical JSON array avoids separator-escaping ambiguity.
// SQLite returns empty because its durable task records already live beside the
// moving state directory and are protected by the fixed service path instead.
func ServiceStoreEndpoint(cfg ServiceStoreConfig) (string, error) {
	parts := []string{cfg.Backend}
	switch cfg.Backend {
	case ServiceStoreBackendSQLite:
		return "", nil
	case ServiceStoreBackendPostgres:
		parsed, err := pgxpool.ParseConfig(cfg.DSN)
		if err != nil {
			return "", fmt.Errorf("parse postgres service store endpoint: %w", sanitizeServiceStoreError(err, cfg.DSN))
		}
		conn := parsed.ConnConfig
		searchPath, err := postgresEndpointSearchPath(conn.RuntimeParams)
		if err != nil {
			return "", fmt.Errorf("parse postgres service store search path: %w", err)
		}
		parts = append(parts, conn.Host, fmt.Sprint(conn.Port), conn.Database, searchPath)
		// pgx represents the default sslmode=prefer as a second connection attempt
		// to the same host/port without TLS. Those transport fallbacks are not extra
		// logical databases, while explicitly repeated or distinct multi-host entries
		// are part of the target inventory. Deduplicating exact host/port pairs makes
		// a TLS hardening edit keep the same endpoint without discarding real
		// failover topology.
		seenTargets := map[string]struct{}{conn.Host + "\x00" + fmt.Sprint(conn.Port): {}}
		for _, fallback := range conn.Fallbacks {
			key := fallback.Host + "\x00" + fmt.Sprint(fallback.Port)
			if _, duplicate := seenTargets[key]; duplicate {
				continue
			}
			seenTargets[key] = struct{}{}
			parts = append(parts, fallback.Host, fmt.Sprint(fallback.Port))
		}
	case ServiceStoreBackendMySQL:
		parsed, err := gomysql.ParseDSN(cfg.DSN)
		if err != nil {
			return "", fmt.Errorf("parse mysql service store endpoint: %w", sanitizeServiceStoreError(err, cfg.DSN))
		}
		parts = append(parts, parsed.Net, parsed.Addr, parsed.DBName)
	default:
		return "", errors.New("service store backend must be sqlite, postgres, or mysql")
	}
	raw, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// postgresEndpointSearchPath derives the search path that actually controls
// unqualified table lookup. PostgreSQL gives a direct search_path startup
// parameter precedence over `-c`/`--` assignments inside options; when direct
// input is absent, later options assignments win. The comparison must follow
// that server behavior exactly: treating options as invisible would let a
// schema migration pass as the same endpoint, while treating unrelated TLS or
// credential edits as schema changes would strand valid tasks.
func postgresEndpointSearchPath(params map[string]string) (string, error) {
	// PostgreSQL GUC names are case-insensitive even though pgx preserves the
	// caller's RuntimeParams key spelling. Duplicate spellings with different
	// values are ambiguous because map ordering cannot tell which startup
	// parameter the server will retain; fail closed rather than inventing a
	// logical schema identity for a configuration that may flip by process.
	direct := ""
	directPresent := false
	for key, value := range params {
		if !strings.EqualFold(key, "search_path") {
			continue
		}
		if directPresent && direct != value {
			return "", errors.New("postgres config contains conflicting search_path parameters")
		}
		direct, directPresent = value, true
	}
	if directPresent {
		return direct, nil
	}
	options := params["options"]
	if options == "" {
		return "", nil
	}
	return postgresOptionsSearchPath(options)
}

// postgresOptionsSearchPath extracts the effective search_path assignments
// from PostgreSQL's server-side options string. The server accepts the long
// `--name=value` form plus both compact and separate `-c` spellings; GUC names
// are case-insensitive and the last assignment wins. Unknown unrelated options
// are deliberately ignored because they do not change where unqualified
// framework tables resolve.
func postgresOptionsSearchPath(options string) (string, error) {
	tokens, err := splitPostgresOptions(options)
	if err != nil {
		return "", err
	}
	value := ""
	assignment := func(text string) (string, bool) {
		key, val, ok := strings.Cut(text, "=")
		// PostgreSQL command-line options follow the server's long-option spelling
		// convention: hyphens in a GUC name are aliases for underscores. This is
		// different from direct startup-packet parameters, where search-path is
		// rejected as an unknown GUC; normalizing here is therefore scoped strictly
		// to the -c/-- options parser.
		key = strings.ReplaceAll(key, "-", "_")
		if !ok || !strings.EqualFold(key, "search_path") {
			return "", false
		}
		return val, true
	}
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if strings.HasPrefix(token, "--") {
			if val, ok := assignment(strings.TrimPrefix(token, "--")); ok {
				value = val
			}
			continue
		}
		if strings.HasPrefix(token, "-c") && token != "-c" {
			if val, ok := assignment(strings.TrimPrefix(token, "-c")); ok {
				value = val
			}
			continue
		}
		if token == "-c" && i+1 < len(tokens) {
			if val, ok := assignment(tokens[i+1]); ok {
				value = val
			}
			// Consume the value token even when it is another -c setting. It cannot
			// itself be an option flag in the server-accepted separate form, and
			// skipping it prevents `search_path` there from being examined twice.
			i++
		}
	}
	return value, nil
}

// splitPostgresOptions tokenizes PostgreSQL's server-side options string.
// PostgreSQL uses ASCII whitespace separators and backslash escaping; quote
// characters are ordinary bytes rather than shell-style grouping. That detail
// matters because `-c search_path='schema'` really does include the quotes in
// the GUC value. Tokenizing like a shell would canonicalize the wrong logical
// schema and could hide a real migration or report a false one.
func splitPostgresOptions(options string) ([]string, error) {
	var tokens []string
	var token strings.Builder
	tokenStarted := false
	escaped := false
	isSpace := func(b byte) bool {
		switch b {
		case ' ', '\t', '\n', '\r', '\v', '\f':
			return true
		default:
			return false
		}
	}
	finish := func() {
		if tokenStarted {
			tokens = append(tokens, token.String())
			token.Reset()
			tokenStarted = false
		}
	}
	for i := 0; i < len(options); i++ {
		b := options[i]
		if escaped {
			token.WriteByte(b)
			tokenStarted = true
			escaped = false
			continue
		}
		if b == '\\' {
			escaped = true
			tokenStarted = true
			continue
		}
		if isSpace(b) {
			finish()
			continue
		}
		token.WriteByte(b)
		tokenStarted = true
	}
	if escaped {
		return nil, errors.New("postgres options end with an unfinished escape")
	}
	finish()
	return tokens, nil
}

// ServiceStoreFingerprint identifies the exact configured backend endpoint for
// in-process consistency checks. It is a SHA-256 fingerprint rather than the
// DSN itself so comparisons never need to copy credentials into another
// structure. The result is still not a public identifier or log field: a DSN
// can be low-entropy in development, and there is no reason to help offline
// guessing. Callers must treat the value as process-local implementation state.
func ServiceStoreFingerprint(cfg ServiceStoreConfig, sqlitePath string) string {
	h := sha256.New()
	h.Write([]byte(cfg.Backend))
	h.Write([]byte{0})
	if cfg.Backend == ServiceStoreBackendSQLite {
		// Canonicalize the local path component just like openServiceSQLite.
		// CODER_HOME itself may legitimately be a symlink; without this the same
		// physical database could produce different fingerprints depending on
		// which spelling a CLI and a long-lived service happened to receive.
		abs, err := filepath.Abs(sqlitePath)
		if err == nil {
			if resolved, resolveErr := filepath.EvalSymlinks(filepath.Dir(abs)); resolveErr == nil {
				abs = filepath.Join(resolved, filepath.Base(abs))
			}
			sqlitePath = abs
		}
		h.Write([]byte(filepath.Clean(sqlitePath)))
	} else {
		h.Write([]byte(cfg.DSN))
	}
	return hex.EncodeToString(h.Sum(nil))
}

var serviceStoreConnStringLiteral = regexp.MustCompile("`[^`]*`")

// sanitizeServiceStoreError removes credential-bearing connection strings
// from backend constructor errors. pgx already masks userinfo and keyword
// passwords, but its parse diagnostics can quote a valid URL whose password
// travels in the query string. Replacing only the exact input is not enough
// because drivers may normalize quoting; redacting every backtick-quoted
// conninfo literal is deliberately conservative and affects diagnostics, never
// connection behavior. The original error is not wrapped afterward because
// wrapping would keep the unsanitized text reachable through %v.
func sanitizeServiceStoreError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if dsn != "" {
		text = strings.ReplaceAll(text, dsn, "<redacted service store DSN>")
	}
	text = serviceStoreConnStringLiteral.ReplaceAllString(text, "`<redacted service store DSN>`")
	return errors.New(text)
}

// serviceStoreOpenTimeout is the outer bound for network connection plus
// schema initialization. Callers may impose an earlier deadline or cancellation;
// this bounded context also keeps a standalone CLI resume/restore from looking
// like a local deadlock when the operational database is unavailable. The
// schema is small and additive, so fifteen seconds is deliberately generous
// rather than a latency target.
const serviceStoreOpenTimeout = 15 * time.Second

func openServiceSQLBackend(ctx context.Context, cfg ServiceStoreConfig, sqlitePath string) (*serviceSQLBackend, error) {
	openCtx, cancel := context.WithTimeout(ctx, serviceStoreOpenTimeout)
	defer cancel()
	switch cfg.Backend {
	case ServiceStoreBackendSQLite:
		if cfg.DSN != "" {
			return nil, errors.New("sqlite service store config must not contain a DSN")
		}
		if sqlitePath == "" {
			return nil, errors.New("sqlite service store path is required")
		}
		db, err := openServiceSQLite(sqlitePath)
		if err != nil {
			return nil, err
		}
		return &serviceSQLBackend{writer: db.Writer(), dialect: log.SQLite, closer: db}, nil
	case ServiceStoreBackendPostgres:
		if cfg.DSN == "" {
			return nil, errors.New("postgres service store DSN is required")
		}
		db, err := storepostgres.Open(openCtx, cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("open postgres service store: %w", sanitizeServiceStoreError(err, cfg.DSN))
		}
		writer, dialect := db.SQLDB()
		return &serviceSQLBackend{writer: writer, dialect: dialect, closer: db}, nil
	case ServiceStoreBackendMySQL:
		if cfg.DSN == "" {
			return nil, errors.New("mysql service store DSN is required")
		}
		db, err := storemysql.Open(openCtx, cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("open mysql service store: %w", sanitizeServiceStoreError(err, cfg.DSN))
		}
		return &serviceSQLBackend{writer: db.Writer(), dialect: log.MySQL, closer: db}, nil
	default:
		return nil, errors.New("service store backend must be sqlite, postgres, or mysql")
	}
}

// openSQLThreadStoreConfig opens only the thread-log half of a configured
// service backend. Standalone CLI commands use it so they do not create queue
// metadata or placement identity merely to resume or inspect one task.
func openSQLThreadStoreConfig(ctx context.Context, cfg ServiceStoreConfig, sqlitePath string) (log.Store, io.Closer, error) {
	openCtx, cancel := context.WithTimeout(ctx, serviceStoreOpenTimeout)
	defer cancel()
	backend, err := openServiceSQLBackend(openCtx, cfg, sqlitePath)
	if err != nil {
		return nil, nil, err
	}
	threads, err := log.NewSQLContext(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, nil, err
	}
	return threads, backend.closer, nil
}

// OpenServiceThreadStore opens only the thread-log half of an explicitly
// loaded service-store configuration. It is exported for destructive safety
// preflights such as restore, which must scan the current network service
// database without creating queue rows or placement identity as a side effect.
// The caller owns the returned closer.
func OpenServiceThreadStore(ctx context.Context, cfg ServiceStoreConfig, sqlitePath string) (log.Store, io.Closer, error) {
	return openSQLThreadStoreConfig(ctx, cfg, sqlitePath)
}

// openSQLThreadStore opens only the SQLite thread-log half of the service
// database. It remains the fast path for tests and for the historical default
// configuration, whose path is the only backend-specific value legacy task
// reconstruction already knows.
func openSQLThreadStore(path string) (log.Store, io.Closer, error) {
	return openSQLThreadStoreConfig(context.Background(), ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, path)
}

// ServiceStore is the shared persistence bundle used by a coder service
// process. Threads is the authoritative coding conversation log; Queue is the
// durable at-least-once runner queue. SQLite remains the default single-host
// backend; postgres/mysql use their integration-owned connection pools and are
// operational shared-SQL infrastructure, not yet remote workspace assignment.
type ServiceStore struct {
	Threads log.Store
	Queue   serve.Queue
	// placementHost is the stable random identity of the local execution
	// domain using this database. It is not a secret and never leaves the
	// service directory except as the opaque execution-domain placement
	// identity; making it random rather than a host name avoids both machine
	// renames and accidental collisions between two machines with the same
	// hostname or state path.
	placementHost string
	// placementKey is the single queue equality token for this execution
	// domain. coder workers discover their capabilities by scanning the same
	// operator inventory rather than receiving per-workspace assignments, so
	// the useful heterogeneous boundary is the domain itself. Keeping one key
	// per domain avoids unbounded per-workspace filter cardinality while still
	// preventing another host's workers from dequeueing rows they cannot run.
	placementKey string
	// fingerprint is the process-local exact backend endpoint identity used to
	// reject a reloaded service configuration that changed underneath this
	// long-lived process. It is intentionally never rendered in errors.
	fingerprint string
	// artifacts is the product-owned review transport in the same logical SQL
	// database. It borrows backend.writer rather than opening a second pool so
	// artifact reads observe the exact backend generation this service process
	// is allowed to use, including while already admitted rows drain after a
	// protected configuration rotation.
	artifacts *ServiceArtifactStore
	// migrations is the product-owned checkout-migration coordination table. It
	// shares the service connection for the same lifecycle reason as artifacts:
	// a worker that is legitimately draining after endpoint rotation must still
	// observe the exact migration row generation embedded in its open store.
	migrations *ServiceMigrationStore
	// provisions is the product-owned remote-intake coordination table. It uses
	// the same connection/scope as migrations because control-plane admission,
	// worker claiming and cancellation must observe one backend generation.
	provisions *ServiceProvisionStore
	// messages is the product-owned chat-input admission table. It shares the
	// exact backend generation as the queue so an operator message cannot be
	// durable in one database while the run it targets is admitted to another.
	messages *ServiceOperatorMessageStore
	// turnSnapshots is the product-owned branch-snapshot index. It is metadata
	// only: the checkpoint objects remain in the execution domain's Git store,
	// but the SQL row must share the backend generation that executed the turn.
	turnSnapshots *ServiceTurnSnapshotStore
	modelLogs     *serviceModelLogs
	db            io.Closer
}

// OpenServiceStore opens the historical SQLite shared service database. It is
// retained as a small test/development helper; production commands use
// OpenServiceStoreForState so service-store.json selects the same backend for
// service, worker, resume, restore and artifact reconstruction.
func OpenServiceStore(path string) (*ServiceStore, error) {
	return openConfiguredServiceStore(context.Background(), ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, path, filepath.Dir(path))
}

// OpenServiceStoreWithPlacementIdentity opens the SQLite backend while taking
// the execution-domain identity from an explicit protected directory. Normal
// production commands must use OpenServiceStoreForState so database and
// identity stay anchored in the operator's service directory; this internal
// helper exists for multi-domain tests and migration tooling that deliberately
// share one database file while proving that placement identities remain
// distinct. It does not make SQLite itself a safe cross-machine network store.
func OpenServiceStoreWithPlacementIdentity(path, identityDir string) (*ServiceStore, error) {
	return openConfiguredServiceStore(context.Background(), ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, path, identityDir)
}

// OpenServiceStoreForState loads service-store.json and opens that backend's
// shared thread log and queue. The placement identity still comes from the
// local protected service directory even for network SQL: it describes the
// execution domain scanning this operator inventory, not the database server.
func OpenServiceStoreForState(ctx context.Context, state string) (*ServiceStore, error) {
	cfg, err := LoadServiceStoreConfig(state)
	if err != nil {
		return nil, err
	}
	return openConfiguredServiceStore(ctx, cfg, ServiceStorePath(state), ServiceDir(state))
}

func openConfiguredServiceStore(ctx context.Context, cfg ServiceStoreConfig, sqlitePath, identityDir string) (*ServiceStore, error) {
	openCtx, cancel := context.WithTimeout(ctx, serviceStoreOpenTimeout)
	defer cancel()
	backend, err := openServiceSQLBackend(openCtx, cfg, sqlitePath)
	if err != nil {
		return nil, err
	}
	// Compute after the backend open because SQLite creation first materializes
	// and canonicalizes its protected directory. Otherwise a first startup
	// through a symlinked CODER_HOME would hash the link spelling while later
	// task reconstruction hashes the canonical spelling of the same database.
	fingerprint := ServiceStoreFingerprint(cfg, sqlitePath)
	threads, err := log.NewSQLContext(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	queue, err := serve.NewSQLQueueContext(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	placementHost, err := ensureServicePlacementHostInDir(identityDir)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	placementKey := executionPlacementKey(placementHost)
	// Install the execution-domain filter before any service or worker can use
	// the queue. The generated token is printable ASCII and far below the
	// framework's key bound, so a validation error here can only mean a broken
	// framework/service invariant and must fail startup rather than silently
	// reverting to the historical unfiltered queue.
	if err := queue.SetPlacementFilter(placementKey); err != nil {
		_ = backend.closer.Close()
		return nil, fmt.Errorf("initialize service placement filter: %w", err)
	}
	artifacts, err := newServiceArtifactStore(openCtx, backend.writer, backend.dialect, serviceSQLScope, placementKey, nil)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	migrations, err := newServiceMigrationStore(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	provisions, err := newServiceProvisionStore(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	messages, err := newServiceOperatorMessageStore(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	turnSnapshots, err := newServiceTurnSnapshotStore(openCtx, backend.writer, backend.dialect, serviceSQLScope)
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	return &ServiceStore{Threads: threads, Queue: queue, placementHost: placementHost, placementKey: placementKey, fingerprint: fingerprint, artifacts: artifacts, migrations: migrations, provisions: provisions, messages: messages, turnSnapshots: turnSnapshots, modelLogs: newServiceModelLogs(openCtx, messages.store), db: backend.closer}, nil
}

// executionPlacementKey derives the opaque equality token shared by every
// control-plane admission and worker in one local execution domain. The random
// host identity already hides machine names, operator paths and task names, so
// no per-workspace hash input is needed. Prefixing the 64 hex characters keeps
// the framework equality token self-describing while remaining valid portable
// UTF-8 and far below its 191-byte bound.
func executionPlacementKey(host string) string {
	return "coder-exec-" + host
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
	return ensureServicePlacementHostInDir(filepath.Dir(abs))
}

func ensureServicePlacementHostInDir(dir string) (string, error) {
	dir, err := prepareServiceDir(dir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "placement-host-id")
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

// prepareServiceDir creates and validates the protected service directory.
// Symlinked user/state roots are legitimate (x/code canonicalizes the
// configured root the same way). The fixed threads3/sessions subtree itself remains
// fail-closed because replacing that interior component could move hidden
// transcripts, credentials or scheduling identity outside the shell policy
// path after x/code computed it. The returned spelling is symlink-resolved.
func prepareServiceDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	rejectSymlink := func() error {
		for _, path := range []string{filepath.Dir(filepath.Dir(abs)), filepath.Dir(abs), abs} {
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("service sessions path %q must not relocate through a symlink", path)
			}
		}
		return nil
	}
	// Reject an existing relocation before MkdirAll can create anything through
	// it, then re-check after creation because local directory entries can be
	// replaced concurrently. The latter failure is operational and recoverable;
	// silently moving hidden state outside the policy path is not.
	if err := rejectSymlink(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", fmt.Errorf("create service store directory: %w", err)
	}
	if err := enforceServiceDirMode(abs); err != nil {
		return "", err
	}
	if err := rejectSymlink(); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve service store directory: %w", err)
	}
	return resolved, nil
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
	resolved, err := prepareServiceDir(filepath.Dir(abs))
	if err != nil {
		return nil, err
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

// ReadServiceTranscriptAtConfig opens the configured shared thread store only
// long enough to reconstruct artifact evidence. Artifact generation is once
// per terminal run, so this small extra connection is preferable to threading
// a service-owned store handle back through workspace registration closures.
func ReadServiceTranscriptAtConfig(ctx context.Context, cfg ServiceStoreConfig, sqlitePath, rootThread string, cursors map[string]int64) (ServiceTranscript, error) {
	return ReadServiceTranscriptAtConfigWithOptions(ctx, cfg, sqlitePath, rootThread, cursors, ServiceTranscriptOptions{})
}

// ReadServiceTranscriptAtConfigWithOptions opens the configured thread store
// for one explicit evidence projection. The options are deliberately passed
// only by product code that knows the workspace provenance; store access alone
// must not decide whether copied fork history is valid workspace evidence.
func ReadServiceTranscriptAtConfigWithOptions(ctx context.Context, cfg ServiceStoreConfig, sqlitePath, rootThread string, cursors map[string]int64, options ServiceTranscriptOptions) (ServiceTranscript, error) {
	threads, closer, err := openSQLThreadStoreConfig(ctx, cfg, sqlitePath)
	if err != nil {
		return ServiceTranscript{}, err
	}
	defer closer.Close()
	return ReadServiceTranscriptWithOptions(ctx, threads, rootThread, cursors, options)
}

// ReadServiceTranscriptAtPath is the SQLite compatibility wrapper used by
// tests and pre-configuration artifact paths.
func ReadServiceTranscriptAtPath(ctx context.Context, path, rootThread string, cursors map[string]int64) (ServiceTranscript, error) {
	return ReadServiceTranscriptAtConfig(ctx, ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, path, rootThread, cursors)
}

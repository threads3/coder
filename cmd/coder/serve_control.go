package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/threads3/coder/internal/agentlink"
	"github.com/threads3/coder/internal/browserauth"
	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

// serviceControl exposes coder's product-level task operations beside the
// framework-native x/serve REST API. These endpoints are deliberately small
// and explicit: they do not implement multi-tenant identity or ambient GitHub
// writeback. Issue polling is explicit operator-managed watch configuration,
// and pull-request publication remains a separate reviewed operator action.
// These endpoints let a local operator register work created after startup and
// submit one reviewed intake request without restarting the worker process.
type serviceControl struct {
	directory        *team.Directory
	spaces           *spaceHub
	team             *team.Store
	links            *agentlink.Links
	controlOnly      bool
	independent      bool
	pauseAgentIntake bool
	state            string
	service          *t3.Service
	launch           taskLaunchSettings
	tokenFile        string
	// githubWebhookSecret/Wake configure the unauthenticated-by-operator-token
	// GitHub ingress edge. The secret remains process memory only; the wake is a
	// best-effort scheduling hint and is never a durable admission authority.
	githubWebhookSecret []byte
	githubWebhookWake   chan<- serviceIssueWebhookWake
	// detachedWork is shared by pointer because the HTTP handler intentionally
	// copies this small configuration struct into method values. Production
	// shutdown waits on it before closing service stores or exiting; tests that
	// construct the control plane directly may leave it nil because they never
	// simulate process shutdown.
	detachedWork *serviceWorkTracker
	// issuePollInterval rides the watches response because the creation form
	// cannot honestly preview automation cost without it: "every N seconds"
	// is a fact of the running service, not copy the console may invent (C38).
	// Zero means hosted polling is disabled, which the preview must say out
	// loud rather than letting the operator wait for a run that never comes.
	issuePollInterval time.Duration
}

// serviceWorkTracker separates durable intake and restore lifecycles from the
// HTTP server's fixed graceful-shutdown deadline. Closing the gate and then
// waiting are separate operations so HTTP shutdown can proceed concurrently:
// handlers already preparing a workspace are counted to completion. A handler
// scheduled after the gate closes rejects before touching the workspace. This
// avoids the Add/Wait race a bare WaitGroup would have when process shutdown
// starts while a request goroutine has not reached the handler body yet.
type serviceWorkTracker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	active  int
	closing bool
}

func newServiceWorkTracker() *serviceWorkTracker {
	tracker := &serviceWorkTracker{}
	tracker.cond = sync.NewCond(&tracker.mu)
	return tracker
}

func (t *serviceWorkTracker) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.active++
	return true
}

func (t *serviceWorkTracker) done() {
	t.mu.Lock()
	t.active--
	if t.active == 0 {
		t.cond.Broadcast()
	}
	t.mu.Unlock()
}

func (t *serviceWorkTracker) closeForShutdown() {
	t.mu.Lock()
	t.closing = true
	t.mu.Unlock()
}

func (t *serviceWorkTracker) wait() {
	t.mu.Lock()
	for t.active != 0 {
		t.cond.Wait()
	}
	t.mu.Unlock()
}

func (c serviceControl) beginDetachedWork() bool {
	if c.detachedWork == nil {
		return true
	}
	return c.detachedWork.begin()
}

func (c serviceControl) endDetachedWork() {
	if c.detachedWork != nil {
		c.detachedWork.done()
	}
}

func (c serviceControl) closeWorkForShutdown() {
	if c.detachedWork != nil {
		c.detachedWork.closeForShutdown()
	}
}

func (c serviceControl) waitForWork() {
	if c.detachedWork != nil {
		c.detachedWork.wait()
	}
}

type serviceIntakeRequest struct {
	teamOwner string // authenticated account, never decoded from JSON
	// Populated only by the verified handoff receiver, never by JSON intake.
	handoff       *handoffDelivery
	project       *projectDelivery
	continuation  *projectContinuation
	RequestID     string                  `json:"request_id,omitempty"`
	BaseCommit    string                  `json:"base_commit,omitempty"`
	BaseBranch    string                  `json:"base_branch,omitempty"`
	Uploads       []serviceUploadResponse `json:"uploads,omitempty"`
	Repo          string                  `json:"repo"`
	CloneURL      string                  `json:"clone_url,omitempty"`
	Placement     string                  `json:"placement,omitempty"`
	Prompt        string                  `json:"prompt,omitempty"`
	IssueURL      string                  `json:"issue_url,omitempty"`
	Model         string                  `json:"model,omitempty"`
	ApprovalMode  string                  `json:"approval_mode,omitempty"`
	BrowserPreset string                  `json:"browser_preset,omitempty"`
	Memory        string                  `json:"memory,omitempty"`
	InPlace       bool                    `json:"in_place,omitempty"`
	// Legacy single-service clients can still provide IDs alone. Paired
	// requests must bind each ID to a reviewed filename, size and digest.
	UploadIDs []string `json:"upload_ids,omitempty"`
}

type serviceIntakeResponse struct {
	TaskID               string `json:"task_id"`
	Agent                string `json:"agent"`
	Thread               string `json:"thread"`
	RunID                string `json:"run_id,omitempty"`
	Workspace            string `json:"workspace,omitempty"`
	Model                string `json:"model"`
	ApprovalMode         string `json:"approval_mode"`
	Status               string `json:"status"`
	OperatorMessageID    string `json:"operator_message_id,omitempty"`
	OperatorMessageState string `json:"operator_message_state,omitempty"`
	OperatorMessageError string `json:"operator_message_error,omitempty"`
	TargetPlacement      string `json:"target_placement,omitempty"`
	CheckpointWarning    string `json:"checkpoint_warning,omitempty"`
}

type serviceProvisionResponse struct {
	TaskID    string              `json:"task_id"`
	Provision t3.ServiceProvision `json:"provision"`
	Notice    string              `json:"notice,omitempty"`
}

// serviceIssueWatchRequest is explicit operator automation configuration. It
// carries no GitHub token: read credentials remain environment-only in the
// control-plane process, while clone credentials remain worker-local Git/SSH
// configuration. Repo is owner/name rather than a URL so this API cannot be
// repurposed into sending GitHub credentials toward an arbitrary host.
type serviceIssueWatchRequest struct {
	Repo         string `json:"repo"`
	Label        string `json:"label,omitempty"`
	Placement    string `json:"placement"`
	CloneURL     string `json:"clone_url,omitempty"`
	Model        string `json:"model,omitempty"`
	ApprovalMode string `json:"approval_mode,omitempty"`
}

type serviceIssueWatchResponse struct {
	Watch  t3.ServiceIssueWatch `json:"watch"`
	Notice string               `json:"notice,omitempty"`
}

// currentServiceStoreFingerprint is the production rotation detector shared
// by service and worker processes. Loading through the fixed protected config
// keeps credentials out of workspace metadata while still detecting any DSN
// edit, including a password-only rotation that requires process restart.
func currentServiceStoreFingerprint(state string) (string, error) {
	cfg, err := t3.LoadServiceStoreConfig(state)
	if err != nil {
		return "", err
	}
	return t3.ServiceStoreFingerprint(cfg, t3.ServiceStorePath(state)), nil
}

type serviceScanResponse struct {
	Scanned    int      `json:"scanned"`
	Registered int      `json:"registered"`
	Warnings   []string `json:"warnings,omitempty"`
}

type serviceReviseRequest struct {
	BriefRevision *int64 `json:"brief_revision,omitempty"`
	Prompt        string `json:"prompt"`
	Delivery      string `json:"delivery,omitempty"`
	Thread        string `json:"thread_id,omitempty"`
	Key           string `json:"idempotency_key,omitempty"`
}

type serviceReviseResponse struct {
	TaskID    string `json:"task_id"`
	Thread    string `json:"thread"`
	MessageID string `json:"message_id"`
	RunID     string `json:"run_id,omitempty"`
	Delivery  string `json:"delivery"`
	Status    string `json:"status"`
}

type serviceApprovalModeRequest struct {
	ApprovalMode     string `json:"approval_mode"`
	BaseApprovalMode string `json:"base_approval_mode"`
}

type serviceApprovalModeResponse struct {
	TaskID       string `json:"task_id"`
	ApprovalMode string `json:"approval_mode"`
	Application  string `json:"application"`
}

type serviceOperatorMessageCancelResponse struct {
	TaskID    string `json:"task_id"`
	MessageID string `json:"message_id"`
	State     string `json:"state"`
}

type serviceOperatorMessageEditRequest struct {
	Prompt             string `json:"prompt"`
	BaseOperatorPrompt string `json:"base_operator_prompt"`
}

type serviceOperatorMessageEditResponse struct {
	TaskID    string    `json:"task_id"`
	MessageID string    `json:"message_id"`
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
}

// serviceRestoreRequest carries the exact immutable checkpoint target chosen by
// the operator. The initial task checkpoint is not privileged: safety
// checkpoints created before earlier rollbacks are equally valid recovery
// targets. Requiring the explicit ID is the confirmation boundary rather than
// an authorization rule; the authenticated local operator already has the same
// recovery power through the CLI, and audit history is a discovery aid rather
// than a permission gate.
type serviceRestoreRequest struct {
	Checkpoint string `json:"checkpoint"`
}

type serviceRestoreResponse struct {
	TaskID           string `json:"task_id"`
	Checkpoint       string `json:"checkpoint"`
	SafetyCheckpoint string `json:"safety_checkpoint"`
	Status           string `json:"status"`
	ArtifactWarning  string `json:"artifact_warning,omitempty"`
	AuditWarning     string `json:"audit_warning,omitempty"`
	// PatchRefreshed is intentionally separate from ArtifactWarning. A warning
	// can describe only the optional pre-restore snapshot copy while the mutable
	// post-restore patch is still accurate; the console must clear an open patch
	// only when this post-rollback refresh failed.
	PatchRefreshed bool `json:"patch_refreshed"`
}

type serviceAssignmentRequest struct {
	Placement string `json:"placement"`
	// Source is optional disambiguating evidence for the first migration of a
	// task scanned by multiple execution domains before any durable assignment
	// exists. Reinstatement ignores it; migration stores it only as the initial
	// immutable source half of the workflow row.
	Source string `json:"source,omitempty"`
}

// serviceAssignmentResponse returns the committed lifecycle row plus an
// explicit scope notice. The notice is part of the API contract because
// revocation/reinstatement is easy to over-read as a file or queue operation:
// it neither copies remote bytes nor rewrites already queued placement pins.
type serviceAssignmentResponse struct {
	TaskID     string                     `json:"task_id"`
	Assignment t3.ServiceWorkerAssignment `json:"assignment"`
	Notice     string                     `json:"notice"`
}

type serviceMigrationResponse struct {
	TaskID    string              `json:"task_id"`
	Migration t3.ServiceMigration `json:"migration"`
	Notice    string              `json:"notice"`
}

type servicePlacementDecommissionRequest struct {
	Placement string `json:"placement"`
}

type servicePlacementDecommissionResponse struct {
	Placement string    `json:"placement"`
	Notice    string    `json:"notice"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// handler installs the control plane under /coder/ and leaves every other
// path to the framework service. The product endpoints share the same bearer
// credential as x/serve but authenticate independently because the outer mux
// cannot rely on the inner adapter routing accidentally matching first.
func (c serviceControl) handler(token string, framework http.Handler) http.Handler {
	mux := http.NewServeMux()
	if c.links == nil {
		c.links = agentlink.New(c.state)
	}
	c.installTargets(mux, token)
	c.installConsole(mux, token)
	mux.Handle("GET /coder/v1/memories", operatorAuth(token, http.HandlerFunc(c.memories)))
	mux.Handle("POST /coder/v1/memories", operatorAuth(token, http.HandlerFunc(c.memories)))
	mux.Handle("POST /coder/v1/projects/inspect", operatorAuth(token, http.HandlerFunc(c.inspectProject)))
	mux.Handle("POST /coder/v1/projects/folders", operatorAuth(token, http.HandlerFunc(c.projectFolders)))
	mux.Handle("POST /coder/v1/tasks/intake/receipt", operatorAuth(token, http.HandlerFunc(c.intakeReceipt)))
	mux.Handle("POST /coder/v1/uploads", operatorAuth(token, http.HandlerFunc(c.uploadIntakeFile)))
	mux.Handle("GET /coder/v1/service", operatorAuth(token, http.HandlerFunc(c.serviceInfo)))
	mux.Handle("POST /coder/v1/tasks/intake", operatorAuth(token, http.HandlerFunc(c.intake)))
	mux.Handle("POST /coder/v1/tasks/scan", operatorAuth(token, http.HandlerFunc(c.scan)))
	mux.Handle("GET /coder/v1/provisions", operatorAuth(token, http.HandlerFunc(c.provisions)))
	mux.Handle("POST /coder/v1/provisions/{id}/retry", operatorAuth(token, http.HandlerFunc(c.retryProvision)))
	mux.Handle("POST /coder/v1/provisions/{id}/cancel", operatorAuth(token, http.HandlerFunc(c.cancelProvision)))
	mux.Handle("POST /coder/v1/github/webhook", http.HandlerFunc(c.githubWebhook))
	mux.Handle("GET /coder/v1/issue-watches", operatorAuth(token, http.HandlerFunc(c.issueWatches)))
	mux.Handle("POST /coder/v1/issue-watches", operatorAuth(token, http.HandlerFunc(c.createIssueWatch)))
	mux.Handle("POST /coder/v1/issue-watches/{id}/pause", operatorAuth(token, http.HandlerFunc(c.pauseIssueWatch)))
	mux.Handle("POST /coder/v1/issue-watches/{id}/resume", operatorAuth(token, http.HandlerFunc(c.resumeIssueWatch)))
	mux.Handle("DELETE /coder/v1/issue-watches/{id}", operatorAuth(token, http.HandlerFunc(c.deleteIssueWatch)))
	mux.Handle("POST /coder/v1/tasks/{id}/archive", operatorAuth(token, http.HandlerFunc(c.archiveTask)))
	mux.Handle("POST /coder/v1/tasks/{id}/unarchive", operatorAuth(token, http.HandlerFunc(c.unarchiveTask)))
	mux.Handle("POST /coder/v1/tasks/{id}/revise", operatorAuth(token, http.HandlerFunc(c.revise)))
	mux.Handle("POST /coder/v1/tasks/{id}/brief", operatorAuth(token, http.HandlerFunc(c.saveBrief)))
	mux.Handle("POST /coder/v1/tasks/{id}/revise/receipt", operatorAuth(token, http.HandlerFunc(c.revisionReceipt)))
	mux.Handle("POST /coder/v1/tasks/{id}/branch", operatorAuth(token, http.HandlerFunc(c.branch)))
	mux.Handle("POST /coder/v1/tasks/{id}/approval-mode", operatorAuth(token, http.HandlerFunc(c.approvalMode)))
	mux.Handle("GET /coder/v1/tasks/{id}/publication", operatorAuth(token, http.HandlerFunc(c.publication)))
	mux.Handle("POST /coder/v1/tasks/{id}/publish", operatorAuth(token, http.HandlerFunc(c.publish)))
	mux.Handle("GET /coder/v1/tasks/{id}/publication/status", operatorAuth(token, http.HandlerFunc(c.publicationStatus)))
	mux.Handle("POST /coder/v1/tasks/{id}/publication/comment", operatorAuth(token, http.HandlerFunc(c.publicationComment)))
	mux.Handle("POST /coder/v1/tasks/{id}/operator-messages/{message}/cancel", operatorAuth(token, http.HandlerFunc(c.cancelOperatorMessage)))
	mux.Handle("POST /coder/v1/tasks/{id}/operator-messages/{message}/edit", operatorAuth(token, http.HandlerFunc(c.editOperatorMessage)))
	mux.Handle("POST /coder/v1/tasks/{id}/restore", operatorAuth(token, http.HandlerFunc(c.restore)))
	mux.Handle("POST /coder/v1/tasks/{id}/assignment/revoke", operatorAuth(token, http.HandlerFunc(c.revokeAssignment)))
	mux.Handle("POST /coder/v1/tasks/{id}/assignment/migrate", operatorAuth(token, http.HandlerFunc(c.migrateAssignment)))
	mux.Handle("POST /coder/v1/tasks/{id}/assignment/reinstate", operatorAuth(token, http.HandlerFunc(c.reinstateAssignment)))
	mux.Handle("POST /coder/v1/tasks/{id}/migration/retry", operatorAuth(token, http.HandlerFunc(c.retryMigration)))
	mux.Handle("POST /coder/v1/tasks/{id}/migration/cancel", operatorAuth(token, http.HandlerFunc(c.cancelMigration)))
	mux.Handle("POST /coder/v1/tasks/{id}/migration/unlock", operatorAuth(token, http.HandlerFunc(c.unlockMigration)))
	mux.Handle("GET /coder/v1/placements/decommissioned", operatorAuth(token, http.HandlerFunc(c.decommissionedPlacements)))
	mux.Handle("POST /coder/v1/placements/decommission", operatorAuth(token, http.HandlerFunc(c.decommissionPlacement)))
	mux.Handle("/", framework)
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Product endpoints routed outside the framework need the same rotation
		// boundary. Intake/revise admit new durable work; restore is destructive
		// operational mutation whose safety preflight must inspect one coherent
		// backend. Scan is deliberately allowed: it writes no thread/queue row,
		// and registration remains the fail-closed boundary for newly scanned
		// workspaces whose records now belong to the rotated configuration.
		if controlStoreMutation(r) {
			if !validOperatorToken(r, token) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="coder"`)
				writeServiceError(w, http.StatusUnauthorized, errors.New("missing or invalid operator bearer token"))
				return
			}
			if err := c.service.CheckStoreConfigCurrent(); err != nil {
				writeServiceError(w, http.StatusConflict, err)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
	paired := c.agentAccess(local, token)
	localInvite := operatorAuth(token, http.HandlerFunc(c.targetInvite))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			c.links.Channel(w, r, paired, localInvite)
			return
		}
		local.ServeHTTP(w, r)
	})
}

// controlStoreMutation identifies the product writes that must stop after
// service-store rotation. URL.Path is already unescaped by net/http, so fixed
// segments written with percent-encoded letters cannot bypass this guard.
func controlStoreMutation(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	path := r.URL.Path
	if path == "/coder/v1/memories" || path == "/coder/v1/tasks/intake" || path == handoffSendPath || path == handoffReceivePath || strings.HasPrefix(path, projectPrefix) || path == "/coder/v1/placements/decommission" {
		return true
	}
	if strings.HasPrefix(path, "/coder/v1/provisions/") || strings.HasPrefix(path, "/coder/v1/issue-watches") {
		return true
	}
	if !strings.HasPrefix(path, "/coder/v1/tasks/") {
		return false
	}
	return strings.HasSuffix(path, "/logs/pause") || strings.HasSuffix(path, "/logs/clear") || strings.HasSuffix(path, "/brief") || strings.HasSuffix(path, "/revise") || strings.HasSuffix(path, "/approval-mode") || strings.HasSuffix(path, "/restore") || strings.HasSuffix(path, "/publish") || strings.HasSuffix(path, "/publication/comment") || strings.Contains(path, "/operator-messages/") || strings.Contains(path, "/assignment/") || strings.Contains(path, "/migration/")
}

func validOperatorToken(r *http.Request, token string) bool {
	expected := "Bearer " + token
	got := r.Header.Get("Authorization")
	return len(got) == len(expected) && subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func operatorAuth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validOperatorToken(r, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="coder"`)
			writeServiceError(w, http.StatusUnauthorized, errors.New("missing or invalid operator bearer token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeServiceFieldError attaches a machine-readable field/code pair so
// clients can localize the message and point at the exact form control,
// instead of exposing raw internal names like "repo" to end users (C26).
func writeServiceFieldError(w http.ResponseWriter, status int, field, code, message string) {
	writeServiceJSON(w, status, map[string]string{"error": message, "field": field, "code": code})
}

func writeServiceError(w http.ResponseWriter, status int, err error) {
	writeServiceJSON(w, status, map[string]string{"error": err.Error()})
}

func writeServiceJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	// Operational task/run state changes while workers execute. Product API
	// responses must never be heuristically reused by a browser cache merely
	// because the same console poll URL is requested again seconds later.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeServiceJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	return decodeServiceJSONLimit(w, r, value, 1<<20)
}

func decodeServiceJSONLimit(w http.ResponseWriter, r *http.Request, value any, limit int64) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("read JSON request: %w", err))
		return false
	}
	// encoding/json intentionally replaces malformed UTF-8 inside strings with
	// U+FFFD. That is unacceptable for exact outward text such as reviewer
	// comments: silently posting replacement characters would make the wire
	// payload differ from what the operator supplied. JSON is defined as Unicode
	// text, so reject malformed input before decoding any control-plane request.
	if !utf8.Valid(raw) {
		writeServiceError(w, http.StatusBadRequest, errors.New("JSON request must be valid UTF-8"))
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("decode JSON request: %w", err))
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeServiceError(w, http.StatusBadRequest, errors.New("JSON request must contain one object"))
		return false
	}
	return true
}

func writeServiceAssignmentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, t3.ErrServiceWorkerAssignmentInvalidPlacement):
		writeServiceError(w, http.StatusBadRequest, err)
	case errors.Is(err, t3.ErrServiceWorkerAssignmentNotFound), errors.Is(err, t3.ErrServiceMigrationNotFound):
		writeServiceError(w, http.StatusNotFound, err)
	case errors.Is(err, t3.ErrServiceWorkerAssignmentConflict),
		errors.Is(err, t3.ErrServiceWorkerAssignmentRevoked),
		errors.Is(err, t3.ErrServiceWorkerAssignmentMigrating),
		errors.Is(err, t3.ErrServiceWorkerAssignmentTargetNotAdvertised),
		errors.Is(err, t3.ErrServiceMigrationConflict),
		errors.Is(err, t3.ErrServiceMigrationSourceNotAdvertised):
		writeServiceError(w, http.StatusConflict, err)
	case errors.Is(err, t3.ErrServiceWorkerAssignmentUnavailable):
		writeServiceError(w, http.StatusNotImplemented, err)
	default:
		writeServiceError(w, http.StatusInternalServerError, err)
	}
}

func writeServiceAssignmentResult(w http.ResponseWriter, id string, assignment t3.ServiceWorkerAssignment, notice string) {
	writeServiceJSON(w, http.StatusOK, serviceAssignmentResponse{TaskID: id, Assignment: assignment, Notice: notice})
}

// revokeAssignment is the explicit retirement primitive for a task identity.
// It is intentionally not tied to local workspace deletion: remote operators
// need a lifecycle tombstone even when all checkout bytes remain on the remote
// machine, and CLI cleanup uses the same primitive before deleting local
// metadata. Existing queued rows keep their admission-time placement and may
// drain; new admission is what becomes fail-closed.
func (c serviceControl) revokeAssignment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("assignment revoke requires POST"))
		return
	}
	id := r.PathValue("id")
	if err := c.service.RequireNoUnresolvedServiceMigration(r.Context(), id); err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	assignment, err := c.service.RevokeServiceWorkerAssignment(r.Context(), id)
	if err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	writeServiceAssignmentResult(w, id, assignment, "assignment retired for new input; already queued work keeps its original placement and remote files/artifacts are not deleted")
}

// migrateAssignment now starts explicit checkout migration rather than
// flipping routing metadata alone. The endpoint is asynchronous because drain,
// package export/import and final routing release belong to workers in the
// source/target execution domains; the SQL migration row is the authoritative
// progress/cancellation state polled by the console.
func (c serviceControl) migrateAssignment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("assignment migrate requires POST"))
		return
	}
	var request serviceAssignmentRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	id := r.PathValue("id")
	// When this endpoint runs on the source execution domain, the local record
	// mutex gives migration start and permission mutation a fast same-machine
	// ordering. Cross-domain correctness must not depend on that accidental
	// topology because another control plane does not share these files: the
	// source exporter separately takes the owning worker's record mutex before
	// reading workspace.json. Once the SQL row exists, new mode writes reject;
	// a write that validated just before row creation is therefore either
	// committed before export reads the record or impossible afterward.
	unlock, err := workspace.LockRecord(r.Context(), c.state, id)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("lock task record for migration: %w", err))
		return
	}
	migration, err := c.service.StartServiceCheckoutMigration(r.Context(), id, request.Placement, request.Source)
	if unlockErr := unlock(); err == nil && unlockErr != nil {
		err = fmt.Errorf("unlock task record after migration start: %w", unlockErr)
	}
	if err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusAccepted, serviceMigrationResponse{TaskID: id, Migration: migration, Notice: "checkout migration started; new input is frozen while already admitted work drains, then checkpoint and review artifacts are transported explicitly"})
}

func (c serviceControl) retryMigration(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("migration retry requires POST"))
		return
	}
	id := r.PathValue("id")
	migration, err := c.service.RetryServiceMigration(r.Context(), id)
	if err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	notice := "migration retry queued; a fresh export package must be published before import"
	if migration.State == t3.ServiceMigrationExported {
		notice = "migration retry queued; target import will resume with the already published immutable package"
	}
	writeServiceJSON(w, http.StatusAccepted, serviceMigrationResponse{TaskID: id, Migration: migration, Notice: notice})
}

func (c serviceControl) cancelMigration(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("migration cancel requires POST"))
		return
	}
	id := r.PathValue("id")
	migration, err := c.service.CancelServiceMigration(r.Context(), id)
	if err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusAccepted, serviceMigrationResponse{TaskID: id, Migration: migration, Notice: "migration cancellation requested while no worker owns a package step; routing is released back to the source after the control-plane handshake"})
}

// unlockMigration records the operator's decision to abandon a failed
// destructive import. The endpoint itself never touches the remote checkout:
// the target worker claims the durable row, restores the first pre-import
// checkpoint plus pre-import workspace metadata, and only then reuses the
// ordinary cancellation handshake that releases routing to the source.
func (c serviceControl) unlockMigration(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("migration unlock requires POST"))
		return
	}
	id := r.PathValue("id")
	migration, err := c.service.RequestServiceMigrationUnlock(r.Context(), id)
	if err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusAccepted, serviceMigrationResponse{TaskID: id, Migration: migration, Notice: "migration unlock requested; the target worker will restore the pre-import checkpoint and workspace metadata before routing is released back to the source"})
}

// reinstateAssignment is the deliberate inverse of retirement. Heartbeat
// rediscovery never resurrects a revoked row because cleanup could otherwise
// be undone by a stale worker scan; this endpoint requires fresh same-task
// target evidence before making the identity routable again.
func (c serviceControl) reinstateAssignment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("assignment reinstate requires POST"))
		return
	}
	var request serviceAssignmentRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	id := r.PathValue("id")
	if err := c.service.RequireNoUnresolvedServiceMigration(r.Context(), id); err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	assignment, err := c.service.ReinstateServiceWorkerAssignment(r.Context(), id, request.Placement)
	if err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	writeServiceAssignmentResult(w, id, assignment, "assignment reinstated for new input; remote checkout/artifact availability remains the worker domain's responsibility")
}

func (c serviceControl) decommissionedPlacements(w http.ResponseWriter, r *http.Request) {
	rows, err := c.service.ListServicePlacementDecommissions(r.Context())
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]any{"placements": rows})
}

// decommissionPlacement is the final placement-retirement step, intentionally
// separate from task migration. Migration moves routing authority; this durable
// tombstone then prevents a forgotten worker process with the old random
// placement identity from rejoining the fleet. Because the identity is opaque
// and random, retirement is permanent rather than reversible.
func (c serviceControl) decommissionPlacement(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("placement decommission requires POST"))
		return
	}
	var request servicePlacementDecommissionRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	if err := c.service.DecommissionServicePlacement(r.Context(), request.Placement); err != nil {
		writeServiceAssignmentError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, servicePlacementDecommissionResponse{Placement: request.Placement, Notice: "placement permanently decommissioned; workers using it will shut down or refuse to start"})
}

// restore is the console's destructive undo boundary. It combines three
// independent guards rather than relying on any one snapshot: the operator
// must submit the exact checkpoint ID being restored, active queued/running
// service work is rejected through the framework's agent-wide operational
// projection, and the normal workspace execution lock serializes rollback with
// CLI or worker execution. The active-run projection is deliberately checked
// again inside
// the lock; a run admitted after that second check cannot execute until the
// lock is released, so its execution is ordered after the completed rollback.
func (c serviceControl) restore(w http.ResponseWriter, r *http.Request) {
	// Track every accepted restore request from entry, not merely the mutation
	// critical section. Process shutdown may otherwise finish its fixed HTTP
	// grace period while preflight or Git I/O is still in progress; serveCommand
	// waits for this tracker before closing stores or exiting.
	if !c.beginDetachedWork() {
		writeServiceError(w, http.StatusServiceUnavailable, errors.New("service is shutting down"))
		return
	}
	defer c.endDetachedWork()
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("restore requires POST"))
		return
	}
	var request serviceRestoreRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	target := strings.TrimSpace(request.Checkpoint)
	if target == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("checkpoint is required"))
		return
	}
	if len(target) != 24 {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("invalid checkpoint id %q", target))
		return
	}
	if _, err := hex.DecodeString(target); err != nil {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("invalid checkpoint id %q", target))
		return
	}
	id := r.PathValue("id")
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id); remoteErr == nil && ok && remote.Name != "" {
				writeServiceError(w, http.StatusConflict, errors.New("remote workspace files are not locally available; checkpoint restore is not implemented"))
				return
			}
		}
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	if item.InPlace {
		writeServiceError(w, http.StatusConflict, errors.New("in-place tasks do not support checkpoint restore"))
		return
	}
	if item.Checkpoint == "" {
		writeServiceError(w, http.StatusConflict, errors.New("task does not have a recorded checkpoint"))
		return
	}
	active, err := c.activeRunsForRestore(r.Context(), id)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	if len(active) != 0 {
		writeServiceError(w, http.StatusConflict, serviceActiveRunsError(active))
		return
	}
	// Once rollback has been accepted, browser disconnects must not turn it
	// into a half-completed filesystem operation. The pre-lock checks above are
	// still cancellation-sensitive because no mutation has started; the locked
	// restore itself is cancellation-independent instead. Do not impose an
	// arbitrary seconds-scale deadline here: large worktrees can legitimately
	// exceed it, and timeout interruption is exactly the partial rollback this
	// boundary is meant to avoid.
	opCtx := context.WithoutCancel(r.Context())
	unlock, err := workspace.Lock(opCtx, c.state, id)
	if err != nil {
		status := http.StatusInternalServerError
		if workspace.LockInUse(err) {
			status = http.StatusConflict
		}
		writeServiceError(w, status, fmt.Errorf("lock task workspace: %w", err))
		return
	}
	artifactWarning := ""
	auditWarning := ""
	var restoreResult t3.CheckpointRestore
	var restoreArtifacts map[string]workspace.RestoreArtifactFile
	restorePatchRefreshed := false
	restoreErr := func() error {
		active, err := c.activeRunsForRestore(opCtx, id)
		if err != nil {
			return err
		}
		if len(active) != 0 {
			return serviceActiveRunsError(active)
		}
		restore := restoreTaskCheckpointWithArtifactHistory(opCtx, c.state, item, target, io.Discard)
		restoreResult = restore.Restore
		restoreArtifacts = restore.Artifacts
		artifactWarning = restore.ArtifactWarning
		restorePatchRefreshed = restore.PostPatchRefreshed
		if restore.Err != nil {
			// Undo can fail after the mandatory backup checkpoint was created. Keep
			// that pointer and any already copied pre-restore artifacts in the audit
			// even though the overall operation failed; they may be the only precise
			// review evidence for a partially restored worktree. Audit failure is
			// secondary to the original rollback error.
			if restoreResult.SafetyCheckpoint != "" {
				_ = workspace.AppendRestoreAudit(c.state, id, workspace.RestoreAuditEntry{
					Checkpoint: target, SafetyCheckpoint: restoreResult.SafetyCheckpoint,
					Status: "failed", Error: restore.Err.Error(), ArtifactWarning: artifactWarning,
					Artifacts: restoreArtifacts,
				})
			}
			return restore.Err
		}
		if err := workspace.AppendRestoreAudit(c.state, id, workspace.RestoreAuditEntry{
			Checkpoint: target, SafetyCheckpoint: restoreResult.SafetyCheckpoint,
			Status: "restored", ArtifactWarning: artifactWarning,
			Artifacts: restoreArtifacts,
		}); err != nil {
			auditWarning = err.Error()
		}
		return nil
	}()
	unlockErr := unlock()
	if err := errors.Join(restoreErr, unlockErr); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(restoreErr, t3.ErrRestoreCheckpointNotFound) {
			status = http.StatusBadRequest
		} else if restoreConflict(restoreErr) {
			status = http.StatusConflict
		}
		writeServiceError(w, status, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceRestoreResponse{TaskID: id, Checkpoint: target, SafetyCheckpoint: restoreResult.SafetyCheckpoint, Status: "restored", ArtifactWarning: artifactWarning, AuditWarning: auditWarning, PatchRefreshed: restorePatchRefreshed})
}

func restoreConflict(err error) bool {
	if err == nil {
		return false
	}
	var active serviceActiveRunsError
	return errors.As(err, &active) || errors.Is(err, t3.ErrRestoreNeedsReconciliation) || errors.Is(err, t3.ErrRestoreAwaitingAnswer) || errors.Is(err, t3.ErrRestoreActiveProcesses)
}

// activeRunsForRestore treats every unknown operational status as active.
// Terminal rows are useful audit context but cannot still write after the
// rollback; unknown future states must fail closed rather than being silently
// classified by omission in this destructive preflight.
func (c serviceControl) activeRunsForRestore(ctx context.Context, agentName string) ([]t3.ServiceRunSummary, error) {
	runs, err := c.service.RunsForAgent(ctx, agentName)
	if err != nil {
		return nil, fmt.Errorf("list workspace service runs: %w", err)
	}
	active := make([]t3.ServiceRunSummary, 0, len(runs))
	for _, run := range runs {
		switch run.Status {
		case "done", "paused", "outcome_unknown", "failed", "cancelled":
			continue
		default:
			active = append(active, run)
		}
	}
	return active, nil
}

// serviceActiveRunsError is typed because restore conflict mapping must not
// depend on matching prose through errors.Join. The message still includes a
// few concrete run IDs so the operator knows what to wait for or cancel.
type serviceActiveRunsError []t3.ServiceRunSummary

func (e serviceActiveRunsError) Error() string {
	parts := make([]string, 0, min(3, len(e)))
	for i, run := range e {
		if i == 3 {
			break
		}
		parts = append(parts, run.ID+" ("+run.Status+")")
	}
	if len(e) > len(parts) {
		parts = append(parts, fmt.Sprintf("and %d more", len(e)-len(parts)))
	}
	return fmt.Sprintf("active service run %s must finish or be cancelled before restore", strings.Join(parts, ", "))
}

// cancelOperatorMessage recalls one still-queued durable chat input. The
// service layer owns the exact state machine because only its SQL
// compare-and-swap can race honestly with admission; the HTTP surface merely
// preserves not-found, conflict and successful terminal-state distinctions for
// browser retry/concurrency handling.
func (c serviceControl) cancelOperatorMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("operator message cancellation requires POST"))
		return
	}
	id := r.PathValue("id")
	messageID := r.PathValue("message")
	message, err := c.service.CancelOperatorMessage(r.Context(), id, messageID)
	if err == nil {
		writeServiceJSON(w, http.StatusOK, serviceOperatorMessageCancelResponse{TaskID: id, MessageID: message.ID, State: message.State})
		return
	}
	switch {
	case errors.Is(err, t3.ErrServiceOperatorMessageNotFound):
		writeServiceError(w, http.StatusNotFound, err)
	case errors.Is(err, t3.ErrServiceOperatorMessageNotCancelable), errors.Is(err, t3.ErrServiceOperatorMessageConflict):
		writeServiceError(w, http.StatusConflict, err)
	default:
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("cancel operator message: %w", err))
	}
}

// editOperatorMessage rewrites one still-queued durable chat input without
// changing its order or stable input key. The endpoint passes only operator
// text plus the exact base text the operator chose to edit; that optimistic
// concurrency boundary prevents a stale second browser tab from silently
// overwriting a newer queued edit. The service preserves the row's existing
// prompt envelope so editing an opening instruction cannot accidentally rewrite
// it as a revision, and editing a revision cannot strip the product wrapping
// that keeps pasted feedback in the untrusted-data role.
func (c serviceControl) editOperatorMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("operator message edit requires POST"))
		return
	}
	var request serviceOperatorMessageEditRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	prompt := request.Prompt
	if strings.TrimSpace(prompt) == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("prompt is required"))
		return
	}
	if strings.TrimSpace(request.BaseOperatorPrompt) == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("base_operator_prompt is required"))
		return
	}
	id := r.PathValue("id")
	messageID := r.PathValue("message")
	message, err := c.service.EditOperatorMessage(r.Context(), id, messageID, request.BaseOperatorPrompt, prompt)
	if err == nil {
		writeServiceJSON(w, http.StatusOK, serviceOperatorMessageEditResponse{TaskID: id, MessageID: message.ID, State: message.State, UpdatedAt: message.UpdatedAt})
		return
	}
	switch {
	case errors.Is(err, t3.ErrServiceOperatorMessageNotFound):
		writeServiceError(w, http.StatusNotFound, err)
	case errors.Is(err, t3.ErrServiceOperatorMessageNotEditable), errors.Is(err, t3.ErrServiceOperatorMessageConflict):
		writeServiceError(w, http.StatusConflict, err)
	default:
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("edit operator message: %w", err))
	}
}

var errApprovalModeBaseConflict = errors.New("task approval mode changed since the operator reviewed it")
var errApprovalModeRemoteWorkspace = errors.New("approval mode control for remote workspaces is not durable yet; change it on the owning worker")
var errApprovalModeMigrationActive = errors.New("approval mode cannot change while checkout migration is unresolved")
var errApprovalModeNotServiceThread = errors.New("approval mode control requires a shared-SQL service thread")

// approvalModeControlBlock is the pure routing/lifecycle predicate shared by
// the detail projection and the write path. Active routing to another
// placement is remote work even when the source checkout file remains for
// artifacts and audit history. Completed/cancelled migrations are historical;
// every unresolved state is fail-closed because an immutable export package
// may already have captured the policy bytes.
func approvalModeControlBlock(item workspace.Workspace, assignment t3.ServiceWorkerAssignment, hasAssignment bool, migration *t3.ServiceMigration, localPlacement string) error {
	if item.SessionBackend != workspace.SessionBackendSharedSQL || item.Thread == "" {
		return errApprovalModeNotServiceThread
	}
	if hasAssignment && assignment.State == t3.ServiceWorkerAssignmentActive && assignment.Placement != "" && assignment.Placement != localPlacement {
		return errApprovalModeRemoteWorkspace
	}
	if migration != nil && migration.State != t3.ServiceMigrationCompleted && migration.State != t3.ServiceMigrationCancelled {
		return errApprovalModeMigrationActive
	}
	return nil
}

// approvalModeMutationAllowed loads the freshest routing/migration rows for
// the write path. approvalMode invokes it inside the workspace-record mutex;
// migration start holds that same mutex while creating its coordination row,
// so a permission write cannot slip between "no migration existed" and the
// first export package generation.
func (c serviceControl) approvalModeMutationAllowed(ctx context.Context, item workspace.Workspace) error {
	assignment, hasAssignment, err := c.taskAssignment(ctx, item.ID)
	if err != nil {
		return fmt.Errorf("read approval-mode worker assignment: %w", err)
	}
	migration, err := c.taskMigration(ctx, item.ID)
	if err != nil {
		return fmt.Errorf("read approval-mode migration state: %w", err)
	}
	return approvalModeControlBlock(item, assignment, hasAssignment, migration, c.service.ExecutionPlacement())
}

// approvalMode persists one explicit operator permission decision for future
// agent construction. The update is intentionally a control-plane write, not a
// chat message: it must never become model-visible prompt text, and it must
// not retroactively mutate a run whose tools are already executing. Once the
// workspace record is committed, the service workspace factory rereads it when
// the next queued operator input is admitted; any invocation already built
// from the previous mode remains an honest artifact of that older decision.
//
// BaseApprovalMode is required for the same reason queued-message edits carry
// base text: two browser tabs may both render ask and then choose different
// modes. Reapplying the same target is idempotently successful because an
// outcome-unknown POST retry cannot otherwise be distinguished from the first
// successful write. That idempotence is deliberately scoped to unchanged local
// routing: once a checkout migration or remote reassignment intervenes, the
// retained file is no longer proof that the retry's desired policy is effective.
// A conflicting stale base is a synchronization error rather than silent
// last-writer-wins policy mutation.
func (c serviceControl) approvalMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("approval mode requires POST"))
		return
	}
	var request serviceApprovalModeRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	// x/code accepts case-insensitive spellings as a user convenience. The
	// durable control plane must still canonicalize before compare-and-swap:
	// otherwise AUTO and auto would validate to the same policy while stale-base
	// comparisons treated them as different bytes.
	mode := t3.CanonicalApprovalMode(request.ApprovalMode)
	base := t3.CanonicalApprovalMode(request.BaseApprovalMode)
	if mode == "" || base == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("approval_mode and base_approval_mode are required"))
		return
	}
	if err := t3.ValidateApprovalMode(mode); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}
	if err := t3.ValidateApprovalMode(base); err != nil {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("invalid base approval mode: %w", err))
		return
	}
	id := r.PathValue("id")
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Remote workspaces deliberately do not use the control-plane local
			// filesystem as a side channel back into the worker. A production
			// remote mode control needs a durable desired-state row and worker
			// reconciliation; until that exists, fail closed and say so instead
			// of rendering a selector whose write would not affect execution.
			_ = c.service.SyncRemoteWorkspaces(r.Context())
			remote, remoteOK, remoteErr := c.remoteWorkspace(r.Context(), id)
			if remoteErr == nil && remoteOK && remote.Name != "" {
				writeServiceError(w, http.StatusConflict, errApprovalModeRemoteWorkspace)
				return
			}
		}
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	if item.SessionBackend != workspace.SessionBackendSharedSQL || item.Thread == "" {
		writeServiceError(w, http.StatusConflict, errApprovalModeNotServiceThread)
		return
	}
	updated, err := workspace.Update(r.Context(), c.state, id, func(next *workspace.Workspace) error {
		// Even a same-target retry must revalidate routing inside the record
		// mutex. After migration the retained local file can coincidentally carry
		// the requested bytes while no longer authoritative for execution; calling
		// that success would recreate the fake remote control this endpoint rejects.
		if err := c.approvalModeMutationAllowed(r.Context(), *next); err != nil {
			return err
		}
		// x/code has always interpreted modes case-insensitively. Compare the
		// durable record in that same policy space; a task launched as AUTO must
		// not make every lowercase browser base look stale merely because the
		// migration to canonical spellings happened after the record was written.
		current := t3.CanonicalApprovalMode(next.ApprovalMode)
		if current == mode {
			return nil
		}
		// Thread is itself operator-mutable through /fork and merge-based record
		// updates. Compatibility must therefore be checked against the freshest
		// record inside the mutation, not against the snapshot read before the
		// record mutex was acquired.
		if err := t3.ApprovalModeChangeSupported(r.Context(), c.service.ThreadStore(), next.Thread); err != nil {
			return err
		}
		if current != base {
			return errApprovalModeBaseConflict
		}
		next.ApprovalMode = mode
		return nil
	})
	if err != nil {
		if errors.Is(err, errApprovalModeBaseConflict) || errors.Is(err, errApprovalModeRemoteWorkspace) || errors.Is(err, errApprovalModeMigrationActive) || t3.ApprovalModeLegacy(err) {
			writeServiceError(w, http.StatusConflict, err)
		} else {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("persist approval mode: %w", err))
		}
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceApprovalModeResponse{TaskID: id, ApprovalMode: updated.ApprovalMode, Application: "next_agent_construction"})
}

// revise stores one explicit operator message for an existing service task.
// The endpoint is product-level rather than a thin proxy for POST /v1/runs
// because coder owns the durable chat lifecycle and prompt-authority wrapping:
// pasted review feedback remains untrusted data, while input typed during a
// busy invocation or paused approval stays queued in SQL until the service
// controller observes a real input boundary. Routing/rotation failures that
// are knowable before storage stay synchronous; x/serve remains authoritative
// for races after admission.
// archiveTask/unarchiveTask implement C33's separation of housekeeping from
// execution control: archiving only flips an organizational flag on the
// workspace record. It never stops running work, revokes routing, or touches
// files — which is exactly why it is safe to offer beside every session while
// retirement stays behind the operations page with its own warnings.
func (c serviceControl) archiveTask(w http.ResponseWriter, r *http.Request) {
	c.setTaskArchived(w, r, true)
}

func (c serviceControl) unarchiveTask(w http.ResponseWriter, r *http.Request) {
	c.setTaskArchived(w, r, false)
}

func (c serviceControl) setTaskArchived(w http.ResponseWriter, r *http.Request, archived bool) {
	id := r.PathValue("id")
	_, err := workspace.Update(r.Context(), c.state, id, func(next *workspace.Workspace) error {
		if archived {
			next.ArchivedAt = time.Now().UTC()
		} else {
			next.ArchivedAt = time.Time{}
		}
		return nil
	})
	if err != nil {
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("update archive state for task %s: %w", id, err))
		return
	}
	if archived {
		writeServiceJSON(w, http.StatusOK, map[string]string{"notice": "session archived; running work continues — unarchive from the archived group anytime"})
	} else {
		writeServiceJSON(w, http.StatusOK, map[string]string{"notice": "session restored to the active list"})
	}
}

// revisionThread resolves the current registered thread for an operator
// message or a task brief. Neither write may follow an obsolete checkout.
func (c serviceControl) revisionThread(w http.ResponseWriter, r *http.Request, id string) (string, bool) {
	item, err := workspace.Open(r.Context(), c.state, id)
	thread := ""
	if err == nil {
		thread = item.Thread
		if authoritativeThread, remoteAuthority, authoritativeErr := c.service.AssignedRemoteWorkspaceRoutingThread(r.Context(), id); remoteAuthority {
			if authoritativeErr != nil {
				writeServiceError(w, http.StatusConflict, fmt.Errorf("resolve authoritative remote revision thread: %w", authoritativeErr))
				return "", false
			}
			thread = authoritativeThread
		}
		if thread == "" {
			writeServiceError(w, http.StatusConflict, errors.New("task does not have a service thread"))
			return "", false
		}
		if !c.service.WorkspaceRegistered(id) {
			writeServiceError(w, http.StatusConflict, errors.New("task workspace is not registered; run scan first"))
			return "", false
		}
	} else {
		if !errors.Is(err, os.ErrNotExist) {
			writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
			return "", false
		}
		// Remote revision uses the same product safety rules as local revision,
		// but assignment evidence comes from the shared worker directory rather
		// than a local checkout record. Synchronize first so a just-started
		// worker does not depend on the background loop's next tick. A conflict
		// or missing heartbeat remains fail-closed at the exact registration
		// check below even if another workspace produced a synchronization error.
		_ = c.service.SyncRemoteWorkspaces(r.Context())
		remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id)
		if remoteErr != nil {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("discover remote task: %w", remoteErr))
			return "", false
		}
		if !ok {
			writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
			return "", false
		}
		thread = t3.ServiceWorkspaceRoutingThread(remote.Metadata)
		if thread == "" {
			writeServiceError(w, http.StatusConflict, errors.New("remote task heartbeat does not carry a service thread"))
			return "", false
		}
		if !c.service.RemoteWorkspaceRegistered(id) {
			writeServiceError(w, http.StatusConflict, errors.New("remote task workspace is not safely registered for assignment"))
			return "", false
		}
	}
	return thread, true
}

func (c serviceControl) revise(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("revise requires POST"))
		return
	}
	var request serviceReviseRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	prompt := request.Prompt
	if strings.TrimSpace(prompt) == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("prompt is required"))
		return
	}
	if request.Key != "" && !validRevisionKey(request.Key, request.Thread) {
		writeServiceError(w, http.StatusBadRequest, errors.New("a keyed revision requires thread_id and a 32-character lowercase hex idempotency_key"))
		return
	}
	delivery := request.Delivery
	if delivery == "" {
		delivery = t3.ServiceOperatorMessageKindInput
	}
	if delivery != t3.ServiceOperatorMessageKindInput && delivery != t3.ServiceOperatorMessageKindSteer {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("unsupported message delivery %q", request.Delivery))
		return
	}
	id := r.PathValue("id")
	thread, ok := c.revisionThread(w, r, id)
	if !ok {
		return
	}
	if request.BriefRevision != nil && (request.Thread == "" || *request.BriefRevision < 0) {
		writeServiceError(w, http.StatusBadRequest, errors.New("a brief condition requires thread_id and a non-negative brief_revision"))
		return
	}
	if request.Thread != "" && request.Thread != thread {
		writeServiceError(w, http.StatusConflict, errors.New("task thread changed before submission"))
		return
	}
	// Retired/decommissioned routing authority is a synchronous product error,
	// not a durable chat failure that the user has to notice asynchronously.
	// This precheck is non-reserving; the framework queue transaction remains
	// authoritative if the assignment races after validation. Steering uses the
	// stricter local-ownership check because it writes the thread directly
	// rather than passing through x/serve's assignment-aware queue transaction.
	validate := c.service.ValidatePromptAdmission
	if delivery == t3.ServiceOperatorMessageKindSteer {
		validate = c.service.ValidateSteeringAdmission
	}
	if err := validate(r.Context(), id); err != nil {
		if errors.Is(err, t3.ErrServiceWorkerAssignmentRevoked) || errors.Is(err, t3.ErrServiceWorkerAssignmentConflict) || errors.Is(err, t3.ErrServiceStoreConfigChanged) || errors.Is(err, t3.ErrServiceSteeringRemoteWorkspace) || errors.Is(err, t3.ErrServiceWorkerAssignmentMigrating) || errors.Is(err, t3.ErrServiceWorkerAssignmentNotFound) {
			writeServiceError(w, http.StatusConflict, err)
		} else {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("validate prompt admission: %w", err))
		}
		return
	}
	// Chat-first operation stores the exact operator text before
	// acknowledgement. A service-side controller admits the wrapped prompt only
	// when the durable thread reaches a real input boundary; this preserves
	// ordering across running work and paused approvals instead of relying on
	// browser retries or terminalizing a queued run with a state conflict.
	wrapped := revisionPrompt(prompt)
	if delivery == t3.ServiceOperatorMessageKindSteer {
		wrapped = steeringPrompt(prompt)
	}
	if err := t3.ValidateServiceOperatorPrompt(wrapped); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}
	if c.team != nil {
		if request.Key == "" {
			writeServiceError(w, 400, errors.New("a team message requires an idempotency key"))
			return
		}
		request.Key = teamRevisionKey(r, request.Key)
		if err := c.team.BindSender(r.Context(), id, t3.RevisionMessageID(id, request.Key)); err != nil {
			writeServiceError(w, 403, errors.New("cannot verify team message sender"))
			return
		}
	}
	message, err := c.service.QueueCheckedRevision(r.Context(), id, thread, wrapped, prompt, delivery, request.Key, request.BriefRevision)
	if errors.Is(err, t3.ErrBriefChanged) {
		writeServiceFieldError(w, http.StatusConflict, "brief_revision", "brief_changed", err.Error())
		return
	}
	if err != nil {
		if errors.Is(err, t3.ErrServiceWorkerAssignmentRevoked) || errors.Is(err, t3.ErrRevisionKeyConflict) {
			writeServiceError(w, http.StatusConflict, err)
		} else {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("queue operator message: %w", err))
		}
		return
	}
	writeServiceJSON(w, http.StatusAccepted, serviceReviseResponse{TaskID: id, Thread: thread, MessageID: message.ID, RunID: message.RunID, Delivery: message.Kind, Status: message.State})
}

// scan is the explicit dynamic-registration boundary for tasks created by a
// separate CLI process while the service is running. Registration itself is
// cheap and idempotent; invalid task records remain warnings rather than
// disabling unrelated workspaces.
func (c serviceControl) scan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("scan requires POST"))
		return
	}
	registered, scanned, warnings := scanServiceWorkspaces(r.Context(), c.state, c.service, c.tokenFile)
	out := serviceScanResponse{Scanned: scanned, Registered: registered}
	for _, warning := range warnings {
		out.Warnings = append(out.Warnings, warning.Error())
	}
	writeServiceJSON(w, http.StatusOK, out)
}

// provisions exposes the durable remote-intake lifecycle to the console. The
// rows are intentionally operator-visible operational metadata: they explain
// why a preallocated task has no workspace yet and carry retry/cancel state,
// while the worker-local checkout and thread log remain authoritative after
// materialization.
func (c serviceControl) provisions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("provisions requires GET"))
		return
	}
	rows, err := c.service.ListServiceProvisions(r.Context())
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("list service provisions: %w", err))
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]any{"provisions": rows})
}

// modelForNewTask deliberately leaves an empty spec for environment-based
// selection on the executing worker. Explicit task and service choices win.
func (c serviceControl) modelForNewTask(requested string) (string, error) {
	if model := strings.TrimSpace(requested); model != "" {
		return model, nil
	}
	if c.launch.Model != "" {
		return c.launch.Model, nil
	}
	return t3.DefaultModel(c.modelConfigDir())
}

// Reusable defaults are deliberately narrow. A service with additional
// filesystem access, shell networking, custom policy or remote provisioning
// needs a fresh task-specific decision rather than yesterday's scope.
func (c serviceControl) browserPresets() bool {
	return !c.controlOnly && !c.launch.SandboxNetwork && len(c.launch.SandboxReadRoots) == 0 && len(c.launch.Policy) == 0
}

// serviceInfo exposes the non-secret launch defaults so task-creation forms
// can resolve "service default" into the actual effective model and approval
// posture before anything is submitted. It intentionally carries no secrets,
// tokens, or provider credentials — only the same operational settings the
// models and approval UI surfaces after authentication.
func (c serviceControl) serviceInfo(w http.ResponseWriter, r *http.Request) {
	model, err := c.modelForNewTask("")
	// Capture the selection before resolution fills in provider defaults.
	// This describes the choice of model, never the source of its credentials.
	source := "auto"
	if c.launch.Model != "" {
		source = "launch"
	} else if model != "" {
		source = "saved"
	}
	// Validate configuration locally. Never probe a provider from this GET.
	if err == nil {
		model, err = t3.ResolveModelWithConfig(c.modelConfigDir(), model)
	}
	if c.team != nil {
		writeServiceJSON(w, 200, map[string]any{
			"default_model": model, "model_source": source, "has_workers": true, "intake_receipts": true,
			"memory":    c.memoryOwner(r) != "",
			"git_clone": !team.IsPersonal(r.Context()) && len(c.team.Config.Projects) > 0, "max_files": serviceUploadMaxCount, "max_file_bytes": serviceUploadMaxBytes,
			"model_setup_required": err != nil, "model_pinned": true, "default_approval_mode": "ask",
		})
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]any{
		"default_model":          model,
		"model_source":           source,
		"paired_intake_paused":   c.pauseAgentIntake,
		"independent_agent":      c.independent && !c.controlOnly,
		"has_workers":            !c.controlOnly,
		"intake_receipts":        true,
		"memory":                 c.memoryOwner(r) != "",
		"git_clone":              true,
		"file_handoff":           true,
		"git_handoff":            true,
		"git_context":            true,
		"project_return":         c.projectReminder(r, ""),
		"max_files":              serviceUploadMaxCount,
		"max_file_bytes":         serviceUploadMaxBytes,
		"model_setup_required":   err != nil,
		"model_pinned":           c.launch.Model != "",
		"default_approval_mode":  c.launch.ApprovalMode,
		"local_approval_presets": c.browserPresets(),
	})
}

// issueWatches exposes automation configuration plus the recent dedupe/audit
// mapping in one console read. The intake list is bounded; it is operational
// evidence for dedupe and task correlation, not a replacement for the durable
// provisioning/thread history of any individual task.
func (c serviceControl) issueWatches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("issue watches requires GET"))
		return
	}
	watches, err := c.service.ListServiceIssueWatches(r.Context())
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("list service issue watches: %w", err))
		return
	}
	intakes, err := c.service.ListServiceIssueIntakes(r.Context(), 100)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("list service issue intakes: %w", err))
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]any{"watches": watches, "intakes": intakes, "poll_interval_seconds": int64(c.issuePollInterval / time.Second)})
}

// createIssueWatch enables hosted polling only after the operator names a
// remote execution-domain placement. That placement requirement is a safety
// boundary rather than a missing feature: untrusted issue input must not begin
// executing on the control-plane host as an accidental side effect of creating
// automation configuration.
func (c serviceControl) createIssueWatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("issue watch creation requires POST"))
		return
	}
	var request serviceIssueWatchRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	launch := c.launch
	model, err := c.modelForNewTask(request.Model)
	if err != nil {
		writeServiceFieldError(w, http.StatusBadRequest, "model", "model_configuration", err.Error())
		return
	}
	launch.Model = model
	watch, err := validateServiceIssueWatchRequest(request, launch)
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}
	created, err := c.service.CreateServiceIssueWatch(r.Context(), watch)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("create issue watch: %w", err))
		return
	}
	writeServiceJSON(w, http.StatusCreated, serviceIssueWatchResponse{Watch: created, Notice: "issue watch enabled; matching open issues are admitted at most once to the target execution domain"})
}

func writeServiceIssueWatchError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, t3.ErrServiceIssueWatchNotFound):
		status = http.StatusNotFound
	case errors.Is(err, t3.ErrServiceIssueWatchConflict):
		status = http.StatusConflict
	}
	writeServiceError(w, status, err)
}

func (c serviceControl) pauseIssueWatch(w http.ResponseWriter, r *http.Request) {
	watch, err := c.service.PauseServiceIssueWatch(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceIssueWatchError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceIssueWatchResponse{Watch: watch, Notice: "issue watch paused; existing provisioning rows are not cancelled"})
}

func (c serviceControl) resumeIssueWatch(w http.ResponseWriter, r *http.Request) {
	watch, err := c.service.ResumeServiceIssueWatch(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceIssueWatchError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceIssueWatchResponse{Watch: watch, Notice: "issue watch resumed; already admitted issues remain deduplicated"})
}

// deleteIssueWatch removes only paused automation configuration. Dedupe rows
// are intentionally retained forever in v0: recreating a watch must not turn
// operator cleanup of configuration into a way to rerun the same GitHub issue
// under a fresh task identity.
func (c serviceControl) deleteIssueWatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("issue watch deletion requires DELETE"))
		return
	}
	if err := c.service.DeleteServiceIssueWatch(r.Context(), r.PathValue("id")); err != nil {
		writeServiceIssueWatchError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]string{"notice": "paused issue watch deleted; existing issue intake dedupe and tasks are retained"})
}

func writeServiceProvisionError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, t3.ErrServiceProvisionNotFound):
		status = http.StatusNotFound
	case errors.Is(err, t3.ErrServiceProvisionConflict), errors.Is(err, t3.ErrServiceWorkerAssignmentConflict):
		status = http.StatusConflict
	}
	writeServiceError(w, status, err)
}

// retryProvision is deliberately explicit: failure can mean ambiguous Git or
// queue-admission state, so automatic retry would hide the operator decision
// to reuse/recover that exact preallocated task identity.
func (c serviceControl) retryProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("provision retry requires POST"))
		return
	}
	provision, err := c.service.RetryServiceProvisionForControl(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceProvisionError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceProvisionResponse{TaskID: provision.Task, Provision: provision, Notice: "provision returned to pending"})
}

// cancelPendingProvision is safe only before a worker claim. After claiming,
// filesystem mutation or first-input admission may already be in progress, so
// the lifecycle fails closed instead of falsely reporting cancellation.
func (c serviceControl) cancelProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("provision cancel requires POST"))
		return
	}
	provision, err := c.service.CancelPendingServiceProvision(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceProvisionError(w, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceProvisionResponse{TaskID: provision.Task, Provision: provision, Notice: "pending provision cancelled"})
}

// intake creates one task workspace, persists the same launch snapshot used
// by the CLI, registers its workspace agent dynamically, and stores the first
// prompt in the same durable operator-message lifecycle used by later chat.
// The immediate admission attempt normally returns a run ID synchronously;
// after a crash or retryable storage error the admitted/queued product row is
// still the exact recovery record, so the browser never has to guess whether
// the first visible chat message exists.
func (c serviceControl) intake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("intake requires POST"))
		return
	}
	var request serviceIntakeRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	c.acceptIntake(w, r, request)
}

func (c serviceControl) acceptIntake(w http.ResponseWriter, r *http.Request, request serviceIntakeRequest) {
	if (request.BaseBranch != "" || request.BaseCommit != "") && (request.Repo == "" || request.InPlace || request.Placement != "" || request.BaseCommit == "") {
		writeServiceError(w, 400, errors.New("reviewed revision requires an isolated worktree"))
		return
	}
	if request.RequestID != "" && (!validRevisionKey(request.RequestID, "intake") || request.Placement != "") {
		writeServiceError(w, http.StatusBadRequest, errors.New("invalid intake request key or placement"))
		return
	}
	paired := r.Context().Value(pairedDeviceKey{}) == true
	if paired {
		if c.controlOnly || request.Repo != "" && request.BaseCommit == "" || request.Placement != "" || request.InPlace || request.RequestID == "" || len(request.UploadIDs) != 0 {
			writeServiceError(w, http.StatusBadRequest, errors.New("paired intake requires a dedicated workspace, an active host, a request ID and verified files"))
			return
		}
		if request.ApprovalMode == "" {
			request.ApprovalMode = "ask"
		}
	}
	if c.team != nil && !c.teamIntake(r, &request) {
		writeServiceFieldError(w, 403, "repo", "team_workspace_required", "use a team workspace, an allowed Git project and the team model")
		return
	}
	if request.RequestID != "" && c.existingIntake(w, r, request) {
		return
	}
	if request.Memory != "" && (request.Memory != "use" && request.Memory != "learn" && request.Memory != "suggest" ||
		c.memoryOwner(r) == "" || request.Placement != "" || request.IssueURL != "" || request.handoff != nil || request.project != nil || request.continuation != nil) {
		writeServiceFieldError(w, 400, "memory", "memory_unavailable", "memory requires an eligible personal text task")
		return
	}
	if request.BrowserPreset != "" && (paired || !c.browserPresets() || request.InPlace || request.Placement != "" ||
		request.CloneURL != "" || request.IssueURL != "" || request.project != nil || request.continuation != nil || request.handoff != nil ||
		!browserauth.MatchesPreset(r.Context(), request.BrowserPreset, request.Repo, request.BaseCommit, request.ApprovalMode)) {
		writeServiceFieldError(w, 409, "approval_mode", "preset_changed", "saved permissions changed; review this task again")
		return
	}
	if paired && c.pauseAgentIntake {
		writeIntakePaused(w)
		return
	}
	if err := validateUploadManifest(request, paired || c.team != nil); err != nil {
		writeServiceFieldError(w, 400, "file", "upload_manifest_invalid", err.Error())
		return
	}
	repo := strings.TrimSpace(request.Repo)
	cloneURL := strings.TrimSpace(request.CloneURL)
	direct, valid := validateDirectClone(w, request, paired || c.team != nil)
	if !valid {
		return
	}
	placement := strings.TrimSpace(request.Placement)
	prompt := request.Prompt
	issueURL := strings.TrimSpace(request.IssueURL)
	switch {
	case placement == "" && repo != "" && !filepath.IsAbs(repo):
		writeServiceFieldError(w, http.StatusBadRequest, "repo", "repo_not_absolute", "repo must be an absolute path")
		return
	case placement == "" && repo == "" && request.InPlace:
		writeServiceFieldError(w, http.StatusBadRequest, "in_place", "empty_in_place", "a new empty workspace cannot be in-place")
		return
	case placement == "" && repo == "" && direct == "" && issueURL != "":
		writeServiceFieldError(w, http.StatusBadRequest, "issue_url", "issue_needs_repo", "issue intake requires a repository path or Git URL")
		return
	case placement != "" && request.InPlace:
		writeServiceFieldError(w, http.StatusBadRequest, "in_place", "remote_in_place", "remote intake does not support in-place workspaces")
		return
	case placement != "" && (repo == "") == (cloneURL == ""):
		writeServiceError(w, http.StatusBadRequest, errors.New("remote intake requires exactly one of repo or clone_url"))
		return
	case placement != "" && repo != "" && !remoteAbsolutePathAdmission(repo):
		writeServiceError(w, http.StatusBadRequest, errors.New("remote repo must be an absolute path on the target worker"))
		return
	case strings.TrimSpace(prompt) == "" && issueURL == "":
		writeServiceError(w, http.StatusBadRequest, errors.New("prompt or issue_url is required"))
		return
	case strings.TrimSpace(prompt) != "" && issueURL != "":
		writeServiceError(w, http.StatusBadRequest, errors.New("pass either prompt or issue_url, not both"))
		return
	}
	// C26 follow-through: a well-formed absolute path that does not exist (or
	// is not a directory) is still operator input error, not a workspace
	// preparation failure — surface it with the same field/code shape as the
	// other intake validation so the console can attach it inline.
	if placement == "" && repo != "" && filepath.IsAbs(repo) {
		if info, statErr := os.Stat(repo); statErr != nil {
			writeServiceFieldError(w, http.StatusBadRequest, "repo", "repo_not_found", "repo path does not exist on this machine")
			return
		} else if !info.IsDir() {
			writeServiceFieldError(w, http.StatusBadRequest, "repo", "repo_not_directory", "repo path is not a directory")
			return
		}
	}

	launch := c.launch
	requestedModel := request.Model
	if request.handoff != nil || request.project != nil || request.continuation != nil {
		// A handoff is approved against the destination's displayed default.
		// Reject changed defaults even if the old model is still installed.
		requestedModel = ""
	}
	modelSpec, err := c.modelForNewTask(requestedModel)
	if err != nil {
		writeServiceFieldError(w, http.StatusBadRequest, "model", "model_configuration", err.Error())
		return
	}
	if placement == "" {
		// Local intake executes in this service's own environment, so resolving
		// here preserves the historical fail-fast behavior and stores the exact
		// canonical provider:model spelling in workspace.json.
		resolvedModel, err := t3.ResolveModelWithConfig(filepath.Join(c.state, "threads3"), modelSpec)
		if err != nil {
			writeServiceFieldError(w, http.StatusBadRequest, "model", "model_configuration", fmt.Sprintf("model: %v", err))
			return
		}
		if (request.handoff != nil || request.project != nil || request.continuation != nil) && resolvedModel != request.Model {
			writeServiceFieldError(w, 409, "model", "handoff_model_changed", "review the destination model again")
			return
		}
		launch.Model = resolvedModel
	} else {
		// Remote execution may deliberately have a different credential
		// environment from a zero-worker control plane. The control plane copies
		// the requested spelling into durable provisioning input; the claiming
		// worker resolves and validates it immediately before materializing the
		// workspace, so a missing worker-side key becomes an operator-visible
		// provisioning failure instead of a false local admission error.
		launch.Model = modelSpec
	}
	if strings.TrimSpace(request.ApprovalMode) != "" {
		launch.ApprovalMode = t3.CanonicalApprovalMode(request.ApprovalMode)
	}
	launch.ApprovalMode = t3.CanonicalApprovalMode(launch.ApprovalMode)
	if err := t3.ValidateApprovalMode(launch.ApprovalMode); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}

	var issue codergithub.Issue
	if issueURL != "" {
		issue, err = fetchGitHubIssue(r.Context(), issueURL)
		if err != nil {
			writeServiceError(w, http.StatusBadGateway, fmt.Errorf("fetch issue: %w", err))
			return
		}
		prompt = codergithub.IssuePrompt(issue)
	}
	var projectInput *projectNote
	if d := request.project; d != nil && d.Context != nil {
		projectInput = &projectNote{From: "local", Context: *d.Context}
	} else if p := request.continuation; p != nil {
		projectInput = p.Note
	}
	operatorPrompt := prompt
	if projectInput != nil {
		prompt = projectPrompt(*projectInput, prompt)
	} else if request.project != nil || request.continuation != nil {
		prompt = t3.ProjectOnlyPreamble + prompt
	}
	// Opening input uses the same durable operator-message store as later chat.
	// Validate that fixed boundary before workspace/provisioning side effects:
	// otherwise an oversized prompt can leave a registered task whose very
	// first queue insert is guaranteed to fail.
	if err := t3.ValidateServiceOperatorPrompt(prompt); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}

	if placement != "" && (len(request.UploadIDs) > 0 || len(request.Uploads) > 0) {
		writeServiceFieldError(w, http.StatusBadRequest, "file", "remote_uploads_unsupported", "attachments are supported for local tasks only in v0; remote provisioning has no byte transport yet")
		return
	}
	if placement != "" {
		sourceKind := t3.ServiceProvisionSourcePath
		source := repo
		if cloneURL != "" {
			if err := validateProvisionCloneSource(cloneURL); err != nil {
				writeServiceError(w, http.StatusBadRequest, err)
				return
			}
			sourceKind = t3.ServiceProvisionSourceClone
			source = cloneURL
		}
		taskID, err := workspace.GenerateTaskID()
		if err != nil {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("allocate remote task ID: %w", err))
			return
		}
		spec := t3.ServiceProvisionSpec{
			Version:          1,
			SourceKind:       sourceKind,
			Source:           source,
			Prompt:           prompt,
			Model:            launch.Model,
			ApprovalMode:     launch.ApprovalMode,
			Budget:           launch.Budget,
			FallbackModels:   append([]string(nil), launch.FallbackModels...),
			SandboxNetwork:   launch.SandboxNetwork,
			SandboxReadRoots: append([]string(nil), launch.SandboxReadRoots...),
			Policy:           append([]byte(nil), launch.Policy...),
		}
		if issue.Reference.Number != 0 {
			spec.IssueURL = issue.HTMLURL
			if spec.IssueURL == "" {
				spec.IssueURL = issueURL
			}
			spec.IssueRepository = issue.Reference.Repository()
			spec.IssueNumber = issue.Reference.Number
			spec.IssueTitle = issue.Title
		}
		provision, err := c.service.StartRemoteServiceProvision(r.Context(), taskID, placement, spec)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, t3.ErrServiceProvisionConflict) || errors.Is(err, t3.ErrServiceWorkerAssignmentConflict) {
				status = http.StatusConflict
			}
			writeServiceError(w, status, fmt.Errorf("queue remote intake for task %s: %w", taskID, err))
			return
		}
		writeServiceJSON(w, http.StatusAccepted, serviceIntakeResponse{
			TaskID: taskID, Agent: taskID, Thread: t3.ServiceThreadID(taskID),
			Model: launch.Model, ApprovalMode: launch.ApprovalMode,
			Status: provision.State, TargetPlacement: placement,
		})
		return
	}

	var taskWorkspace workspace.Workspace
	taskID, idErr := workspace.GenerateTaskID()
	if idErr != nil {
		writeServiceError(w, http.StatusInternalServerError, idErr)
		return
	}
	admissionAttempted := false
	if request.RequestID != "" {
		if !c.beginDetachedWork() {
			writeServiceError(w, 503, errors.New("service is shutting down"))
			return
		}
		defer c.endDetachedWork()
		if !c.reserveIntake(w, r, request, taskID) {
			return
		}
		defer func() {
			if !admissionAttempted {
				c.failIntake(request, taskID)
			}
		}()
		// Complete preparation and durable admission even if the tab closes.
		r = r.WithContext(context.WithoutCancel(r.Context()))
	}
	if request.RequestID != "" || direct != "" {
		ctx, cancel := context.WithTimeout(r.Context(), intakeTimeout(direct != ""))
		defer cancel()
		r = r.WithContext(ctx)
	}
	var published bool
	if direct != "" {
		var discard func()
		taskWorkspace, discard, err = workspace.StageClone(r.Context(), c.state, taskID, direct)
		if err != nil {
			writeCloneError(w, r.Context(), err)
			return
		}
		defer func() {
			if !published {
				discard()
			}
		}()
	} else if repo == "" {
		// General-purpose tasks must not require beginners to understand Git or
		// prepare a coding repository before they can ask for help. Create a
		// worker-owned empty source repository under the same provision-cache
		// layout cleanup already understands, then prepare the normal detached
		// task worktree from its single empty root commit. The agent's output
		// therefore remains checkpointable and reviewable as a patch even when
		// the task is writing a document, organizing files, or creating a new
		// project from scratch.
		source, pathErr := workspace.ProvisionSourceRepositoryPath(c.state, taskID)
		if pathErr != nil {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("locate empty workspace repository: %w", pathErr))
			return
		}
		initialize := workspace.InitializeEmptyRepository
		if request.project != nil {
			initialize = request.project.seed
		}
		if initErr := initialize(r.Context(), source); initErr != nil {
			// Only the private, newly allocated copy lives under this path.
			_ = os.RemoveAll(filepath.Dir(source))
			if request.project != nil {
				writeServiceFieldError(w, 409, "repo", "git_seed_failed", "could not create the project workspace")
				return
			}
			writeServiceError(w, http.StatusBadRequest, fmt.Errorf("initialize empty workspace repository: %w", initErr))
			return
		}
		taskWorkspace, err = workspace.PrepareWithID(r.Context(), source, c.state, false, taskID)
		if d := request.project; d != nil && err == nil {
			err = d.verify(r.Context(), taskWorkspace)
			taskWorkspace.ProjectOrigin = &d.Origin
		}
		if err != nil {
			// No task has been admitted. Remove the partially registered private
			// worktree before deleting the worker-owned source, including on a
			// failed project digest check. Never clean up the operator's checkout.
			if taskDir, taskErr := workspace.TaskDir(c.state, taskID); taskErr == nil {
				_ = workspace.RemoveWorktreeRegistration(r.Context(), source, filepath.Join(taskDir, "worktree"))
				_ = os.RemoveAll(taskDir)
			}
			_ = os.RemoveAll(filepath.Dir(source))
			if request.project != nil {
				writeServiceFieldError(w, 409, "repo", "git_seed_failed", "could not verify the project workspace")
				return
			}
			writeServiceError(w, http.StatusBadRequest, fmt.Errorf("prepare empty workspace: %w", err))
			return
		}
		// Preserve the empty-source provenance after successful preparation.
		// Branch workspaces copy their source record, so this marker also keeps
		// review artifact behavior correct for a branch continuation of an empty task.
		taskWorkspace.EmptyWorkspace = request.project == nil
	} else {
		if request.BaseCommit != "" {
			taskWorkspace, err = workspace.PrepareReviewed(r.Context(), repo, c.state, taskID, request.BaseBranch, request.BaseCommit)
		} else {
			taskWorkspace, err = workspace.PrepareWithID(r.Context(), repo, c.state, request.InPlace, taskID)
		}
		if errors.Is(err, workspace.ErrProjectSubfolder) {
			writeServiceFieldError(w, 409, "repo", "project_subfolder", err.Error())
			return
		}
		if errors.Is(err, workspace.ErrBaseChanged) {
			writeServiceFieldError(w, 409, "repo", "base_changed", err.Error())
			return
		}
		if err != nil {
			writeServiceError(w, http.StatusBadRequest, fmt.Errorf("prepare workspace: %w", err))
			return
		}
	}
	if p := request.continuation; p != nil {
		// Until the shared session metadata is saved this is only a private
		// checkout. Clean it up on installation or sync checkpoint failure.
		defer func() {
			if !published {
				c.discardContinuation(r.Context(), taskWorkspace)
			}
		}()
		if err := p.install(r.Context(), taskWorkspace, launch.Policy); err != nil {
			projectError(w, err)
			return
		}
	}
	if file := request.handoff; file != nil {
		if err := file.copyInto(&taskWorkspace); err != nil {
			writeServiceFieldError(w, 409, "file", "handoff_copy_failed", "could not copy the reviewed file")
			return
		}
	}
	if len(request.UploadIDs) > 0 || len(request.Uploads) > 0 {
		uploads := request.Uploads
		for _, id := range request.UploadIDs {
			uploads = append(uploads, serviceUploadResponse{ID: id})
		}
		attachmentNames, copyErr := copyStagedUploadsIntoWorkspace(c.state, taskWorkspace.Path, uploads)
		if copyErr != nil {
			writeServiceFieldError(w, http.StatusBadRequest, "file", "upload_copy_failed", copyErr.Error())
			return
		}
		taskWorkspace.InputFiles = attachmentNames
		if len(request.Uploads) != 0 {
			taskWorkspace.InputDigests = make(map[string]string, len(attachmentNames))
			for i, name := range attachmentNames {
				taskWorkspace.InputDigests[name] = request.Uploads[i].Digest
			}
		}
		// The manifest is appended to the operator-visible opening prompt rather
		// than hidden in a system channel: what the model knows about the
		// materials must be exactly what the operator can read back (C23).
		prompt += "\n\nAttached files copied into the workspace: " + strings.Join(attachmentNames, ", ") + "."
	}
	taskWorkspace.SessionBackend = workspace.SessionBackendSharedSQL
	storeCfg, err := t3.LoadServiceStoreConfig(c.state)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("load service store config: %w", err))
		return
	}
	taskWorkspace.SessionStoreBackend = storeCfg.Backend
	taskWorkspace.SessionStoreEndpoint, err = t3.ServiceStoreEndpoint(storeCfg)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("parse service store endpoint: %w", err))
		return
	}
	checkpointErr := launch.apply(r.Context(), &taskWorkspace)
	if p := request.continuation; p != nil {
		point, err := projectSyncPoint(r.Context(), taskWorkspace, taskWorkspace.Checkpoint, p.Snapshot)
		if err != nil {
			projectError(w, err)
			return
		}
		taskWorkspace.ProjectSync = point
	}
	if issue.Reference.Number != 0 {
		taskWorkspace.IssueURL = issue.HTMLURL
		if taskWorkspace.IssueURL == "" {
			taskWorkspace.IssueURL = issueURL
		}
		taskWorkspace.IssueRepository = issue.Reference.Repository()
		taskWorkspace.IssueNumber = issue.Reference.Number
		taskWorkspace.IssueTitle = issue.Title
	}
	if err := taskWorkspace.Save(c.state); err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("save task record: %w", err))
		return
	}
	published = true
	exported, err := serviceWorkspaceFor(r.Context(), c.state, taskWorkspace.ID)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("build workspace agent: %w", err))
		return
	}
	// Intake itself only records metadata and admits queue work; it must not
	// take the checkout execution lock. In particular, an in-place intake can
	// safely queue behind another active task in the same checkout because the
	// service worker acquires and retries that lock when execution actually
	// starts. Rejecting intake merely because that lock is currently held would turn durable
	// queueing back into a local startup race.
	if err := validateDynamicServiceToken(c.tokenFile, exported); err != nil {
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	if err := c.service.RegisterWorkspace(exported); err != nil && !errors.Is(err, t3.ErrServiceWorkspaceExists) {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("register workspace agent: %w", err))
		return
	}
	if request.Memory != "" {
		if err := c.service.BindMemory(r.Context(), c.memoryOwner(r), memoryTask(taskWorkspace), request.Memory != "suggest", request.Memory != "use"); err != nil {
			writeMemoryError(w, err)
			return
		}
	}
	// A concurrent scan may have registered this exact task after workspace.json
	// was saved but before intake reached registration. That duplicate is benign:
	// task IDs are unique, the worktree binding is immutable, and the factory's
	// reload hook rereads the same launch snapshot. Treating it as a conflict
	// would leave a registered workspace whose first prompt was never queued.
	// The first prompt deliberately uses the operator-message queue rather than
	// a one-off EnqueuePrompt call. Besides making the opening message visible
	// before a worker creates the thread log, this gives the first input the
	// same stable operator-message/<id> key and outcome-unknown admission
	// lifecycle as every later chat input. There is no duplication because the
	// admission controller is the only path that publishes this row.
	admissionAttempted = true
	if request.project == nil && request.continuation == nil {
		operatorPrompt = prompt
	}
	if file := request.handoff; file != nil {
		// Use the same attachment reference as ordinary intake. The model's
		// revalidation instructions must not appear as words the user typed.
		operatorPrompt = file.Prompt + "\n\nAttached files copied into the workspace: " + file.Origin.Name + "."
	}
	if c.team != nil {
		if err := c.team.BindSender(r.Context(), taskWorkspace.ID, t3.RevisionMessageID(taskWorkspace.ID, request.RequestID)); err != nil {
			writeServiceError(w, 403, errors.New("cannot verify team message sender"))
			return
		}
	}
	message, err := c.service.QueueOperatorMessageWithKey(r.Context(), taskWorkspace.ID, taskWorkspace.Thread, prompt, operatorPrompt, t3.ServiceOperatorMessageKindInput, request.RequestID)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("store intake chat for task %s: %w", taskWorkspace.ID, err))
		return
	}
	status := message.State
	if message.RunID != "" {
		// "queued" remains the historical intake response for a successfully
		// admitted first run even though the product message row is more precise
		// and already says admitted.
		status = "queued"
	}
	response := serviceIntakeResponse{
		TaskID:               taskWorkspace.ID,
		Agent:                taskWorkspace.ID,
		Thread:               taskWorkspace.Thread,
		RunID:                message.RunID,
		Workspace:            taskWorkspace.Path,
		Model:                launch.Model,
		ApprovalMode:         launch.ApprovalMode,
		Status:               status,
		OperatorMessageID:    message.ID,
		OperatorMessageState: message.State,
		OperatorMessageError: message.Error,
	}
	if checkpointErr != nil {
		response.CheckpointWarning = checkpointErr.Error()
	}
	writeServiceJSON(w, http.StatusCreated, response)
}

// validateDynamicServiceToken repeats startup's credential-location invariant
// for a workspace that did not exist when the listener started. This matters
// most for in-place intake: a custom token file inside that checkout would
// otherwise become readable by the very agent the token authorizes.
func validateDynamicServiceToken(tokenFile string, exported t3.ServiceWorkspace) error {
	if tokenFile == "" {
		return nil
	}
	return validateServiceTokenLocation(tokenFile, []t3.ServiceWorkspace{exported})
}

// serviceWorkspaceMetadata selects immutable non-secret facts that a remote
// control plane may need in order to correlate a worker capability with the
// canonical durable thread and display the task accurately. Mutable policy
// such as approval mode is deliberately omitted: local reload remains
// authoritative, and copying it into a heartbeat would make stale operational
// metadata look like enforcement state.
func serviceWorkspaceMetadata(item workspace.Workspace) map[string]string {
	metadata := map[string]string{
		t3.ServiceWorkspaceMetadataInPlace:        strconv.FormatBool(item.InPlace),
		t3.ServiceWorkspaceMetadataSessionBackend: item.SessionBackend,
	}
	put := func(key, value string) {
		// Display facts are useful only when they fit the bounded operational
		// heartbeat. Omitting an unusually long path/title is safer than either
		// truncating it into a misleading value or rejecting the entire workspace.
		if value != "" && len(value) <= t3.ServiceWorkspaceMetadataValueLimit {
			metadata[key] = value
		}
	}
	put(t3.ServiceWorkspaceMetadataRepository, item.Repository)
	put(t3.ServiceWorkspaceMetadataWorkspace, item.Path)
	canonicalThread := t3.ServiceThreadID(item.ID)
	put(t3.ServiceWorkspaceMetadataThread, canonicalThread)
	if item.Thread != canonicalThread {
		put(t3.ServiceWorkspaceMetadataActiveThread, item.Thread)
	}
	put(t3.ServiceWorkspaceMetadataIssueURL, item.IssueURL)
	put(t3.ServiceWorkspaceMetadataIssueRepo, item.IssueRepository)
	put(t3.ServiceWorkspaceMetadataIssueTitle, item.IssueTitle)
	put(t3.ServiceWorkspaceMetadataOpeningTitle, item.OpeningTitle)
	put(t3.ServiceWorkspaceMetadataBranchSource, item.BranchSourceTaskID)
	put(t3.ServiceWorkspaceMetadataBranchBoundary, item.BranchBoundaryEntry)
	if item.IssueNumber != 0 {
		metadata[t3.ServiceWorkspaceMetadataIssueNumber] = strconv.Itoa(item.IssueNumber)
	}
	return metadata
}

// serviceWorkspaceFor builds one exported workspace with the same lock and
// reload closures used by startup scanning. The ID is copied into a local
// variable before either closure is created so later loop iteration cannot
// mutate the target of a registered service agent.
func serviceWorkspaceFor(ctx context.Context, state, id string) (t3.ServiceWorkspace, error) {
	cfg, err := serviceWorkspaceConfig(ctx, state, id, true)
	if err != nil {
		return t3.ServiceWorkspace{}, err
	}
	item, err := workspace.Open(ctx, state, id)
	if err != nil {
		return t3.ServiceWorkspace{}, err
	}
	return t3.ServiceWorkspace{
		Name:     id,
		Config:   cfg,
		Metadata: serviceWorkspaceMetadata(item),
		Lock: func(ctx context.Context) (func() error, error) {
			return workspace.Lock(ctx, state, id)
		},
		Reload: func(ctx context.Context) (t3.Config, error) {
			return serviceWorkspaceConfig(ctx, state, id, false)
		},
		ObserveRun: func(ctx context.Context, thread string, result t3.Result) {
			writeServiceReviewArtifacts(ctx, state, id, thread, result, cfg.ExpectedServiceStoreFingerprint)
		},
	}, nil
}

type serviceArtifactError struct {
	Time  time.Time `json:"time"`
	Kind  string    `json:"kind"`
	Error string    `json:"error"`
}

// writeServiceReviewArtifacts writes service-local review artifacts in the
// same formats used by headless CLI issue runs. This is task-scoped rather than
// issue-scoped because coder is a general workspace agent: a local writing or
// analysis task can create exactly the same reviewable files and validation
// evidence as a GitHub issue task. The hook is intentionally best-effort
// because the model's durable result is already authoritative; artifact I/O
// failures are appended to a local diagnostic file instead of rewriting the
// run outcome or causing a replay loop.
func writeServiceReviewArtifacts(ctx context.Context, state, id, thread string, result t3.Result, expectedStoreFingerprint string) {
	// Operators cancel runs precisely when they still need a trustworthy local
	// review artifact. Artifact generation therefore gets a bounded
	// cancellation-independent context; without it the first Git metadata read
	// would fail immediately with the invocation's already-cancelled context.
	artifactCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	transport := false
	defer func() {
		// Transport is deliberately deferred until after every generation branch,
		// including branches that record an artifact error and return early. That
		// makes the replicated artifact-errors.jsonl the remote counterpart of the
		// local diagnostic instead of hiding why patch/evidence stopped moving.
		if transport {
			transportArtifactsForTask(artifactCtx, state, id, expectedStoreFingerprint)
		}
	}()
	w, err := workspace.Open(artifactCtx, state, id)
	if err != nil {
		recordServiceArtifactError(state, id, "open", err)
		return
	}
	if thread != t3.ServiceThreadID(id) && thread != w.Thread {
		// Workspace agents can also serve operator-created REST threads. Those
		// threads are not the task's canonical execution history, so merging
		// their commands would misrepresent unrelated work as validation for
		// the task patch. The active workspace thread is different: `/fork`
		// deliberately moves the task conversation there, and later approved or
		// revised execution is still evidence for the same task.
		return
	}
	transport = true
	if _, patchError := writeCurrentPatchArtifact(artifactCtx, state, w, io.Discard); patchError != "" {
		recordServiceArtifactError(state, id, "patch", errors.New(patchError))
		// The mutable top-level patch is a current-workspace projection, not
		// immutable historical evidence. Once extraction fails, the previous bytes
		// may describe an older run (for example before a user-requested local
		// commit) and must not remain clickable as the ready result. Immutable
		// before/after copies are preserved separately by restore artifact history.
		if err := removeServicePatchArtifact(state, id); err != nil {
			recordServiceArtifactError(state, id, "patch", fmt.Errorf("remove stale patch artifact after extraction failure: %w", err))
		}
	}
	cursors, err := readIssueEvidenceCursorSnapshot(state, id)
	if err != nil {
		recordServiceArtifactError(state, id, "evidence", err)
		return
	}
	storeCfg, err := t3.LoadServiceStoreConfig(state)
	if err != nil {
		recordServiceArtifactError(state, id, "evidence", err)
		return
	}
	if expectedStoreFingerprint != "" && t3.ServiceStoreFingerprint(storeCfg, t3.ServiceStorePath(state)) != expectedStoreFingerprint {
		recordServiceArtifactError(state, id, "evidence", errors.New("service store configuration changed while service was running"))
		return
	}
	transcriptOptions := t3.ServiceTranscriptOptions{InheritedForkBoundary: w.BranchBoundaryEntry}
	transcript, err := t3.ReadServiceTranscriptAtConfigWithOptions(artifactCtx, storeCfg, t3.ServiceStorePath(state), thread, cursors, transcriptOptions)
	if err != nil {
		recordServiceArtifactError(state, id, "evidence", err)
		return
	}
	// Replace the invocation-local projection with the cursor-bounded durable
	// trajectory. This distinction is what prevents an approval pause's older
	// passes from masquerading as evidence produced by the resume while still
	// recovering messages whose original process crashed before artifact write.
	result.ToolCalls = transcript.Calls
	result.WithheldTestClaim = transcript.WithheldTestClaim
	// The run result text belongs to whichever invocation the framework last
	// observed; operator-chat answers that make completion claims live in the
	// durable transcript instead. Prefer the transcript's newest root-thread
	// answer and keep the run text only as the legacy CLI fallback.
	if transcript.FinalText != "" {
		result.Text = transcript.FinalText
	}
	if _, err := writeTaskEvidenceArtifactWithCursors(state, w, result, transcript.Cursors); err != nil {
		recordServiceArtifactError(state, id, "evidence", err)
	}
}

// removeServicePatchArtifact deletes only the mutable current patch projection.
// It intentionally does not touch restore-scoped immutable copies: those copies
// are labeled by checkpoint and direction, whereas an unlabeled top-level patch
// has no honest meaning once the extraction that owns it has failed.
func removeServicePatchArtifact(state, id string) error {
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return err
	}
	var removalErrors []error
	for _, name := range []string{"patch.diff", "patch.json"} {
		if err := os.Remove(filepath.Join(task, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			removalErrors = append(removalErrors, fmt.Errorf("remove %s: %w", name, err))
		}
	}
	return errors.Join(removalErrors...)
}

func recordServiceArtifactError(state, id, kind string, artifactErr error) {
	if artifactErr == nil {
		return
	}
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return
	}
	file, err := os.OpenFile(filepath.Join(task, "artifact-errors.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_ = json.NewEncoder(file).Encode(serviceArtifactError{Time: time.Now().UTC(), Kind: kind, Error: artifactErr.Error()})
}

// scanServiceWorkspaces reports every candidate record as scanned, including
// records later skipped as invalid. Operators need that denominator to tell
// "nothing new on disk" apart from "records exist but could not be exported".
func scanServiceWorkspaces(ctx context.Context, state string, service *t3.Service, tokenFile string) (registered, scanned int, warnings []error) {
	return scanServiceWorkspacesWithMigrationControl(ctx, state, service, tokenFile, false)
}

// scanServiceWorkspacesWithMigrations is the execution-plane scan variant used
// only by worker processes. Control-plane scan/admission endpoints deliberately
// use the wrapper above: a --workers 0 service may discover and coordinate
// migration rows, but it must not mutate checkouts merely because an operator
// pressed scan in the console.
func scanServiceWorkspacesWithMigrations(ctx context.Context, state string, service *t3.Service, tokenFile string) (registered, scanned int, warnings []error) {
	return scanServiceWorkspacesWithMigrationControl(ctx, state, service, tokenFile, true)
}

func scanServiceWorkspacesWithMigrationControl(ctx context.Context, state string, service *t3.Service, tokenFile string, executeMigrations bool) (registered, scanned int, warnings []error) {
	items, listWarnings := workspace.ListPartial(state)
	warnings = append(warnings, listWarnings...)
	scanned = len(items) + len(listWarnings)
	transportBackend := false
	if transportCfg, err := t3.LoadServiceStoreConfig(state); err != nil {
		warnings = append(warnings, fmt.Errorf("artifact transport config unavailable: %w", err))
	} else {
		transportBackend = serviceArtifactTransportEnabled(transportCfg.Backend)
	}
	constructible := make([]string, 0, len(items))
	for _, item := range items {
		exported, err := serviceWorkspaceFor(ctx, state, item.ID)
		if err != nil {
			warnings = append(warnings, fmt.Errorf("skip %s: %w", item.ID, err))
			continue
		}
		if err := validateDynamicServiceToken(tokenFile, exported); err != nil {
			warnings = append(warnings, fmt.Errorf("skip %s: %w", item.ID, err))
			continue
		}
		constructibleNow := false
		if err := service.RegisterWorkspace(exported); err != nil {
			if errors.Is(err, t3.ErrServiceWorkspaceExists) {
				if refreshErr := service.UpdateWorkspaceMetadata(item.ID, exported.Metadata); refreshErr != nil {
					warnings = append(warnings, fmt.Errorf("refresh %s metadata: %w", item.ID, refreshErr))
				} else {
					constructibleNow = true
				}
			} else {
				warnings = append(warnings, fmt.Errorf("register %s: %w", item.ID, err))
			}
		} else {
			constructibleNow = true
			registered++
		}
		// Artifact replication is intentionally independent of constructibility.
		// Revocation closes only future input admission; already admitted drain may
		// still finish and publish its final review artifact. Likewise a store
		// rotation makes registration fail closed, but this service's existing
		// backend generation remains the correct transport for work it already
		// admitted. Scan replication is the recovery path for a publication that
		// was transiently unavailable at run completion.
		if transportBackend {
			allowed, ownershipErr := service.ServiceArtifactReplicationAllowed(ctx, item.ID)
			switch {
			case ownershipErr != nil:
				warnings = append(warnings, fmt.Errorf("inspect %s artifact transport ownership: %w", item.ID, ownershipErr))
			case !allowed:
				// First scans legitimately precede heartbeat/assignment creation,
				// and migration targets legitimately scan before reassignment. Both
				// are quiet waiting states rather than artifact corruption.
			default:
				needed, freshnessErr := serviceArtifactReplicationNeeded(ctx, state, item.ID, service.ExecutionPlacement(), service.ServiceArtifactMetadata)
				switch {
				case freshnessErr != nil:
					warnings = append(warnings, fmt.Errorf("inspect %s artifact transport freshness: %w", item.ID, freshnessErr))
				case needed:
					if transportErr := transportArtifactsForTaskThroughService(ctx, service, state, item.ID); transportErr != nil {
						warnings = append(warnings, fmt.Errorf("replicate %s review artifacts: %w", item.ID, transportErr))
					}
				}
			}
		}
		if !constructibleNow {
			continue
		}
		constructible = append(constructible, item.ID)
	}
	// A missing/deleted record cannot be unregistered because x/serve factories
	// remain responsible for already admitted drain, but it must immediately
	// stop being evidence of future constructibility. Only publish the narrowed
	// set when the inventory root itself was readable and the scan context was
	// not cancelled; otherwise a transient directory/error or disconnected API
	// request would erase every capability rather than merely failing closed for
	// the affected scan. Per-record warnings are still a complete scan: those
	// records are deliberately absent from constructibility.
	inventoryReadable := true
	if len(items) == 0 {
		for _, warning := range listWarnings {
			if !strings.HasPrefix(warning.Error(), "task-") {
				inventoryReadable = false
				break
			}
		}
	}
	if inventoryReadable && ctx.Err() == nil {
		service.NoteWorkspaceScan(constructible)
	}
	// Migration work is scan-driven because worker processes already perform a
	// bounded inventory loop on every machine. Claims remain SQL compare-and-swap
	// operations, so overlapping same-domain worker scans cannot duplicate
	// ownership even when their intervals overlap.
	if executeMigrations {
		if err := processServiceMigrations(ctx, state, service); err != nil {
			warnings = append(warnings, fmt.Errorf("process service migrations: %w", err))
		}
		// Remote intake is scan-driven for the same reason as migration package
		// work: every execution-domain worker already has a bounded periodic wake-up,
		// while SQL compare-and-swap claims prevent duplicate materialization when
		// multiple worker processes share that domain.
		if err := processServiceProvisions(ctx, state, service, tokenFile); err != nil {
			warnings = append(warnings, fmt.Errorf("process service provisions: %w", err))
		}
	}
	return registered, scanned, warnings
}

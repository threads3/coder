package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

// consoleAssets contains only static presentation code. It is intentionally
// served without the bearer credential: no task data is embedded in it, and
// browsers cannot attach an Authorization header to an ordinary top-level
// navigation. Every data endpoint behind the UI still requires the operator
// token or an approved local browser session.
//
//go:embed console.html console_google.png console.js console_spaces.js console_spaces.css console_account.js console_account.css console_settings.js console_personalization.js console_settings.css console_memory.js console_memory.css console_browser.js console_team.js console_team.css console_select.js console_table.js console_table_review.js console_files.js console_sources.js console_bundle.js console_question.js console_log_content.js console_logs.js console_branches.js console_brief.js console_reader.js console_attachments.js console_receipts.js console_review.js console_terminal.js console_preview.js console_cloud.js console_targets.js console_projects.js console_handoff.js console_git.js console_studio.js console_acceptance.js console_markdown.js console_i18n.js console.css
var consoleAssets embed.FS

const consoleCSP = "default-src 'self'; connect-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

type serviceTaskSummary struct {
	Team                *team.Access             `json:"team,omitempty"`
	RecordUpdatedMS     int64                    `json:"record_updated_ms,omitempty"`
	TaskID              string                   `json:"task_id"`
	Agent               string                   `json:"agent"`
	Thread              string                   `json:"thread_id,omitempty"`
	Repository          string                   `json:"repository"`
	CloneURL            string                   `json:"clone_url,omitempty"`
	CloneBranch         string                   `json:"clone_branch,omitempty"`
	Workspace           string                   `json:"workspace"`
	InPlace             bool                     `json:"in_place"`
	Model               string                   `json:"model,omitempty"`
	ApprovalMode        string                   `json:"approval_mode,omitempty"`
	SessionBackend      string                   `json:"session_backend,omitempty"`
	IssueURL            string                   `json:"issue_url,omitempty"`
	IssueRepository     string                   `json:"issue_repository,omitempty"`
	IssueNumber         int                      `json:"issue_number,omitempty"`
	IssueTitle          string                   `json:"issue_title,omitempty"`
	OpeningTitle        string                   `json:"opening_title,omitempty"`
	FileOrigin          *workspace.FileOrigin    `json:"file_origin,omitempty"`
	ProjectOrigin       *workspace.ProjectOrigin `json:"project_origin,omitempty"`
	BranchSourceTaskID  string                   `json:"branch_source_task_id,omitempty"`
	BranchBoundaryEntry string                   `json:"branch_boundary_entry,omitempty"`
	PublishedURL        string                   `json:"published_url,omitempty"`
	Checkpoint          string                   `json:"checkpoint_id,omitempty"`
	// ArtifactFiles is the bounded list-level projection of delivered file
	// names. It exists for the console's session search (C29): users remember
	// the file a task produced long after forgetting the opening prompt, and
	// requiring a detail fetch per session would make the filter uselessly
	// slow. Thirty names bound the list payload while covering ordinary
	// single-artifact deliveries completely.
	ArtifactFiles    []string `json:"artifact_files,omitempty"`
	Registered       bool     `json:"registered"`
	Remote           bool     `json:"remote,omitempty"`
	RemotePlacement  string   `json:"remote_placement,omitempty"`
	RemoteWorkers    []string `json:"remote_workers,omitempty"`
	RemoteStale      bool     `json:"remote_stale,omitempty"`
	RemoteRegistered bool     `json:"remote_registered,omitempty"`
	// Assignment* is durable lifecycle authority rather than heartbeat display
	// evidence. It can exist for a local task (usually because cleanup retired
	// the identity), for a live remote task, or alone after task metadata was
	// removed. The UI must therefore render it independently of RemoteRegistered.
	AssignmentState     string     `json:"assignment_state,omitempty"`
	AssignmentPlacement string     `json:"assignment_placement,omitempty"`
	AssignmentRevision  int64      `json:"assignment_revision,omitempty"`
	AssignmentUpdatedAt time.Time  `json:"assignment_updated_at,omitempty"`
	PublishedAt         time.Time  `json:"published_at,omitempty"`
	ArchivedAt          *time.Time `json:"archived_at,omitempty"`
	EmptyWorkspace      bool       `json:"empty_workspace,omitempty"`
}

type serviceTasksResponse struct {
	Tasks    []serviceTaskSummary `json:"tasks"`
	Warnings []string             `json:"warnings,omitempty"`
}

// serviceWorkerStatus is the console-facing projection of one operational
// worker heartbeat. AgeSeconds/Stale are approximate local control-plane
// observations, not authoritative leases: remote machine clocks can differ and
// execution safety still comes from SQL queue leases, placement filtering and
// workspace locks rather than this discovery row.
type serviceWorkerStatus struct {
	ID          string                  `json:"id"`
	Placements  []string                `json:"placements"`
	Agents      []t3.ServiceWorkerAgent `json:"agents"`
	HeartbeatAt time.Time               `json:"heartbeat_at"`
	AgeSeconds  int64                   `json:"age_seconds"`
	Stale       bool                    `json:"stale"`
}

type serviceWorkersResponse struct {
	Workers               []serviceWorkerStatus `json:"workers"`
	HeartbeatError        string                `json:"heartbeat_error,omitempty"`
	HeartbeatErrorAt      time.Time             `json:"heartbeat_error_at,omitempty"`
	RemoteSyncError       string                `json:"remote_sync_error,omitempty"`
	RemoteSyncErrorAt     time.Time             `json:"remote_sync_error_at,omitempty"`
	RemoteAssignment      bool                  `json:"remote_assignment"`
	RemoteExecutionNotice string                `json:"remote_execution_notice"`
}

// serviceWorkerStaleAfter is a display heuristic for the production two-second
// heartbeat interval. It is intentionally several intervals wide so one slow
// network write does not make a healthy worker flap in the console.
const serviceWorkerStaleAfter = 10 * time.Second

type servicePatchSummary struct {
	Available     bool      `json:"available"`
	Empty         bool      `json:"empty"`
	GeneratedAt   time.Time `json:"generated_at,omitempty"`
	Files         int       `json:"files"`
	ExcludedFiles int       `json:"excluded_files"`
	SizeBytes     int64     `json:"size_bytes"`
	// FileNames is a bounded copy of the delivered file list. Operators find
	// past work by the name of the thing it produced far more often than by
	// the first prompt sentence (C29), so both the detail artifact view and
	// the session-list search index draw from this same bounded projection.
	FileNames []string `json:"file_names,omitempty"`
	// FileValidations type-checks each delivered file against its format
	// contract (CSV column consistency, JSON parseability, magic bytes for
	// common binary types). This list is a point-in-time hint. An inspected
	// download carries a separate check bound to the exact returned bytes.
	FileValidations map[string]serviceFileValidation `json:"file_validations,omitempty"`
	// FileSizes maps each delivered file to its current workspace size in
	// bytes. Size belongs to the file object, never to the patch: the review
	// report caught operators unable to tell whether a byte count described
	// the file, the diff, or the whole artifact bundle (C11). Only the local
	// detail read fills this map because remote control planes cannot stat
	// the worker's worktree. Reconcile against the actual download if a
	// later turn may have modified the live copy.
	FileSizes map[string]int64 `json:"file_sizes,omitempty"`
}

type serviceEvidenceSummary struct {
	Available          bool      `json:"available"`
	GeneratedAt        time.Time `json:"generated_at,omitempty"`
	AttemptedCommands  int       `json:"attempted_commands"`
	SuccessfulCommands int       `json:"successful_commands"`
	PendingCommands    int       `json:"pending_commands"`
	Claims             int       `json:"claims"`
	FalseClaims        int       `json:"false_claims"`
}

type serviceArtifactsSummary struct {
	Patch          servicePatchSummary    `json:"patch"`
	Evidence       serviceEvidenceSummary `json:"evidence"`
	ArtifactErrors int                    `json:"artifact_errors"`
	// ArtifactErrorDetails carries the newest few diagnostics rather than only
	// a count. Without the text, a remote operator would know that replication
	// or generation failed but would have no way to see why because the raw
	// artifact-errors.jsonl file intentionally is not a public artifact API.
	ArtifactErrorDetails []string `json:"artifact_error_details,omitempty"`
}

type serviceTaskDetailResponse struct {
	TeamAuthors   map[string]team.Author  `json:"team_authors,omitempty"`
	ProjectReturn *projectReminder        `json:"project_return,omitempty"`
	ProjectNotes  map[string]*projectNote `json:"project_notes,omitempty"`
	Brief         *t3.TaskBrief           `json:"brief,omitempty"`
	InputFiles    []string                `json:"input_files,omitempty"`
	BaseCommit    string                  `json:"base_commit,omitempty"`
	InputReview   []string                `json:"input_review,omitempty"`
	LatestRunID   string                  `json:"latest_run_id,omitempty"`
	serviceTaskSummary
	// RemoteLimitation is explicit product evidence rather than a hidden empty
	// artifact view: transcript/approval/revision control works through the
	// shared thread log, but checkout files and generated artifacts remain on
	// the remote worker machine in this milestone.
	RemoteLimitation            string                        `json:"remote_limitation,omitempty"`
	Artifacts                   serviceArtifactsSummary       `json:"artifacts"`
	RestoreHistory              []workspace.RestoreAuditEntry `json:"restore_history,omitempty"`
	RestoreHistoryError         string                        `json:"restore_history_error,omitempty"`
	Migration                   *t3.ServiceMigration          `json:"migration,omitempty"`
	OperatorMessages            []t3.ServiceOperatorMessage   `json:"operator_messages,omitempty"`
	InheritedPromptsUnavailable bool                          `json:"inherited_prompts_unavailable,omitempty"`
	// ApprovalModeControl is a UI affordability hint only. The POST endpoint
	// remains the authority and still re-checks migration/routing state inside
	// the record mutation, because this detail snapshot can already be stale.
	ApprovalModeControl       bool   `json:"approval_mode_control,omitempty"`
	ApprovalModeControlReason string `json:"approval_mode_control_reason,omitempty"`
	// BranchSnapshots is the bounded newest-first eligibility index used to
	// render reply-level branch affordances. The POST endpoint remains
	// authoritative because these rows can become stale immediately after the
	// detail projection is read.
	BranchSnapshots []t3.ServiceTurnSnapshot `json:"branch_snapshots,omitempty"`
}

// installConsole registers the human console and its product read APIs. The
// console deliberately uses HTTP APIs rather than opening the SQL store or
// task internals in the browser; this keeps the browser surface aligned with
// the same authentication and approval boundaries a remote console would use.
func (c serviceControl) installConsole(mux *http.ServeMux, token string) {
	mux.HandleFunc("GET /coder/console", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/coder/console/", http.StatusTemporaryRedirect)
	})
	mux.Handle("POST /coder/console/desktop-proof", desktopProofHandler(token))
	mux.HandleFunc("GET /coder/console/", c.serveConsoleAsset)
	mux.Handle("GET /coder/v1/tasks", operatorAuth(token, http.HandlerFunc(c.tasks)))
	mux.Handle("GET /coder/v1/workers", operatorAuth(token, http.HandlerFunc(c.workers)))
	mux.Handle("GET /coder/v1/tasks/{id}", operatorAuth(token, http.HandlerFunc(c.taskDetail)))
	mux.Handle("GET /coder/v1/tasks/{id}/artifacts/{name}", operatorAuth(token, http.HandlerFunc(c.taskArtifact)))
	mux.Handle("GET /coder/v1/tasks/{id}/logs", operatorAuth(token, http.HandlerFunc(c.taskLogs)))
	mux.Handle("POST /coder/v1/tasks/{id}/logs/pause", operatorAuth(token, http.HandlerFunc(c.pauseTaskLogs)))
	mux.Handle("POST /coder/v1/tasks/{id}/logs/clear", operatorAuth(token, http.HandlerFunc(c.clearTaskLogs)))
	mux.Handle("GET /coder/v1/tasks/{id}/reply-stream", operatorAuth(token, http.HandlerFunc(c.replyStream)))
	mux.Handle("POST /coder/v1/tasks/{id}/question", operatorAuth(token, http.HandlerFunc(c.askQuestion)))
	mux.Handle("POST /coder/v1/tasks/{id}/write-preview", operatorAuth(token, http.HandlerFunc(c.taskWritePreview)))
	mux.Handle("GET /coder/v1/tasks/{id}/bundle", operatorAuth(token, http.HandlerFunc(c.outputBundle)))
	mux.Handle("POST /coder/v1/tasks/{id}/bundle", operatorAuth(token, http.HandlerFunc(c.outputBundle)))
	mux.Handle("GET /coder/v1/tasks/{id}/files/{path...}", operatorAuth(token, http.HandlerFunc(c.taskWorkspaceFile)))
	mux.Handle("GET /coder/v1/tasks/{id}/restore-artifacts/{index}/{side}/{name}", operatorAuth(token, http.HandlerFunc(c.taskRestoreArtifact)))
	mux.Handle("GET /coder/v1/config/models", operatorAuth(token, http.HandlerFunc(c.getModelsConfig)))
	mux.Handle("PUT /coder/v1/config/models", operatorAuth(token, http.HandlerFunc(c.putModelsConfig)))
	mux.Handle("POST /coder/v1/config/models/test", operatorAuth(token, http.HandlerFunc(c.testModelsConfig)))
}

type serviceDesktopProofRequest struct {
	Challenge string `json:"challenge"`
}

type serviceDesktopProofResponse struct {
	Proof string `json:"proof"`
}

// desktopProofHandler is a loopback pairing proof, not an authentication
// bypass. The desktop shell already possesses the same local operator token
// file as the service, but it must not send that token to an unrelated process
// merely because the process copied the public X-Coder-Service marker. A
// random HMAC challenge lets the service prove knowledge of the token without
// exposing it or accepting the proof as API authorization.
func desktopProofHandler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request serviceDesktopProofRequest
		if !decodeServiceJSON(w, r, &request) {
			return
		}
		if len(request.Challenge) != 64 {
			writeServiceError(w, http.StatusBadRequest, errors.New("desktop proof challenge must be 32 bytes encoded as hex"))
			return
		}
		challenge, err := hex.DecodeString(request.Challenge)
		if err != nil {
			writeServiceError(w, http.StatusBadRequest, errors.New("desktop proof challenge must be hex"))
			return
		}
		mac := hmac.New(sha256.New, []byte(token))
		_, _ = mac.Write(challenge)
		writeServiceJSON(w, http.StatusOK, serviceDesktopProofResponse{Proof: hex.EncodeToString(mac.Sum(nil))})
	})
}

// A separate terminal may not inherit the launcher's CODER_HOME. Only
// recognize fixed installer layouts. Never inject a private path or token
// from the environment, a command line argument or a request into HTML.
func (c serviceControl) guidedLoginRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || c.tokenFile != filepath.Join(c.state, "threads3", "sessions", "service", "operator-token") {
		return ""
	}
	if c.state == filepath.Join(home, ".local", "state", "coder-local") {
		return "$HOME/.local/state/coder-local"
	}
	const prefix = ".coder-agent-"
	n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(c.state)), prefix))
	if err != nil || n < 1024 || n > 65535 {
		return ""
	}
	if c.state != filepath.Join(home, prefix+strconv.Itoa(n), "state") {
		return ""
	}
	return fmt.Sprintf("$HOME/.coder-agent-%d/state", n)
}

func (c serviceControl) serveConsoleAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/coder/console/")
	if name == "" {
		name = "console.html"
	}
	var contentType string
	switch name {
	case "console.html":
		contentType = "text/html; charset=utf-8"
	case "console_google.png":
		contentType = "image/png"
	case "console.js", "console_spaces.js", "console_account.js", "console_settings.js", "console_personalization.js", "console_memory.js", "console_browser.js", "console_team.js", "console_select.js", "console_table.js", "console_table_review.js", "console_files.js", "console_sources.js", "console_bundle.js", "console_question.js", "console_log_content.js", "console_logs.js", "console_branches.js", "console_brief.js", "console_reader.js", "console_attachments.js", "console_receipts.js", "console_review.js", "console_terminal.js", "console_preview.js", "console_cloud.js", "console_targets.js", "console_projects.js", "console_handoff.js", "console_git.js", "console_studio.js", "console_acceptance.js", "console_markdown.js", "console_i18n.js":
		contentType = "text/javascript; charset=utf-8"
	case "console.css", "console_spaces.css", "console_account.css", "console_team.css", "console_settings.css", "console_memory.css":
		contentType = "text/css; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	raw, err := consoleAssets.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	// The desktop shell uses this non-secret service marker before it allows
	// Electron's main process to attach the operator credential. It does not
	// authenticate the service by itself, but it prevents an unrelated process
	// that happens to occupy the loopback port from looking like a coder
	// console endpoint by accident.
	w.Header().Set("X-Coder-Service", "coder")
	policy := consoleCSP
	if name == "console.html" {
		if c.directory != nil {
			raw = bytes.Replace(raw, []byte("<body "), []byte(`<body data-directory="true" `), 1)
		}
		if c.spaces != nil && c.team == nil {
			raw = bytes.Replace(raw, []byte("<body "), []byte(`<body data-spaces="true" `), 1)
		}
		if c.team != nil {
			if team.IsPersonal(r.Context()) {
				raw = bytes.Replace(raw, []byte("<body "), []byte(`<body data-account-space="true" `), 1)
			}
			raw = bytes.Replace(raw, []byte("<body "), []byte(`<body data-team="true" data-space="`+c.team.Config.Space+`" `), 1)
			raw = bytes.Replace(raw, []byte(`<script src="./console_browser.js" defer></script>`), []byte(`<link rel="stylesheet" href="./console_team.css">
  <script src="./console_team.js" defer></script>`), 1)
		}
		if root := c.guidedLoginRoot(); root != "" {
			raw = bytes.Replace(raw, []byte(`${CODER_HOME:-${XDG_STATE_HOME:-$HOME/.local/state}/coder}`), []byte(root), 1)
		} else if c.tokenFile != "" && c.tokenFile != filepath.Join(c.state, "threads3", "sessions", "service", "operator-token") {
			raw = bytes.Replace(raw, []byte(`id="tokenGuide"`), []byte(`id="tokenGuide" data-token-source="custom"`), 1)
		}
		// Sandboxed srcdoc frames inherit the document policy. Authorize
		// the isolated preview's stylesheet without enabling inline style
		// attributes or scripts on the console itself.
		var secret [16]byte
		rand.Read(secret[:])
		nonce := hex.EncodeToString(secret[:])
		policy = strings.Replace(policy, "style-src 'self'", "style-src 'self' 'nonce-"+nonce+"'", 1)
		raw = bytes.Replace(raw, []byte("PREVIEW_STYLE_NONCE"), []byte(nonce), 1)
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

// serviceOpeningTitle reduces the already bounded SQL opening-input prefix to
// a compact human-readable session title. It is display-only derived data: the
// durable operator message remains the authority, and this helper deliberately
// does not try to summarize semantics with a model. Markdown/list punctuation
// is removed because operators commonly paste structured prompts whose first
// meaningful line would otherwise start with decorative characters.
func serviceOpeningTitle(prompt string) string {
	const maxRunes = 72
	line := ""
	for _, candidate := range strings.Split(strings.ReplaceAll(prompt, "\r\n", "\n"), "\n") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimLeft(candidate, "#> ")
		candidate = strings.TrimSpace(candidate)
		if len(candidate) > 1 && strings.ContainsRune("-*+", rune(candidate[0])) && candidate[1] == ' ' {
			candidate = strings.TrimSpace(candidate[2:])
		}
		// A markdown bullet marker left by an otherwise blank line is decoration,
		// not a session title; keep scanning for the first content-bearing line.
		if candidate == "-" || candidate == "*" || candidate == "+" {
			continue
		}
		if candidate != "" {
			line = candidate
			break
		}
	}
	if line == "" {
		return ""
	}
	runes := []rune(line)
	if len(runes) <= maxRunes {
		return line
	}
	return string(runes[:maxRunes-1]) + "…"
}

// archivedAtOrNil keeps the zero time out of the wire format: encoding/json
// omitempty has never applied to struct values, so a bare time.Time zero
// serializes as "0001-01-01T00:00:00Z" — truthy in JavaScript, which would
// file every unarchived session under the archived group.
func archivedAtOrNil(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	value := at
	return &value
}

func summarizeServiceTask(w workspace.Workspace, registered bool) serviceTaskSummary {
	return serviceTaskSummary{
		RecordUpdatedMS:     w.RecordUpdatedMS,
		TaskID:              w.ID,
		Agent:               w.ID,
		Thread:              w.Thread,
		Repository:          w.Repository,
		CloneURL:            w.CloneURL,
		CloneBranch:         w.CloneBranch,
		Workspace:           w.Path,
		InPlace:             w.InPlace,
		Model:               w.Model,
		ApprovalMode:        t3.CanonicalApprovalMode(w.ApprovalMode),
		SessionBackend:      w.SessionBackend,
		IssueURL:            w.IssueURL,
		IssueRepository:     w.IssueRepository,
		IssueNumber:         w.IssueNumber,
		IssueTitle:          w.IssueTitle,
		OpeningTitle:        w.OpeningTitle,
		FileOrigin:          w.FileOrigin,
		ProjectOrigin:       w.ProjectOrigin,
		BranchSourceTaskID:  w.BranchSourceTaskID,
		BranchBoundaryEntry: w.BranchBoundaryEntry,
		PublishedURL:        w.PublishedURL,
		Checkpoint:          w.Checkpoint,
		Registered:          registered,
		PublishedAt:         w.PublishedAt,
		ArchivedAt:          archivedAtOrNil(w.ArchivedAt),
		EmptyWorkspace:      w.EmptyWorkspace,
	}
}

// summarizeLocalServiceTask overlays authoritative remote routing state onto a
// local checkout record after migration. The retained file remains valuable for
// artifacts and checkpoint history, but its mutable Thread field freezes at the
// export snapshot; showing it as current would make console transcript and
// approval controls target the pre-migration branch.
func (c serviceControl) summarizeLocalServiceTask(ctx context.Context, item workspace.Workspace, registered bool) serviceTaskSummary {
	summary := summarizeServiceTask(item, registered)
	thread, remoteAuthority, err := c.service.AssignedRemoteWorkspaceRoutingThread(ctx, item.ID)
	if !remoteAuthority {
		return summary
	}
	if err != nil {
		// An empty thread is deliberately safer than a known-stale local thread:
		// console actions requiring a thread disable instead of silently operating
		// on the pre-migration branch while the authoritative heartbeat is bad.
		summary.Thread = ""
		return summary
	}
	summary.Thread = thread
	return summary
}

// summarizeRemoteServiceTask projects immutable heartbeat metadata into the
// same task shape the console already renders. Registered remains false by
// design: that field means locally constructible, while RemoteRegistered is
// the separate admission fact for placement-bound remote work.
func summarizeRemoteServiceTask(remote t3.ServiceRemoteWorkspace, remoteRegistered bool, now time.Time) serviceTaskSummary {
	metadata := remote.Metadata
	issueNumber, _ := strconv.Atoi(metadata[t3.ServiceWorkspaceMetadataIssueNumber])
	inPlace := metadata[t3.ServiceWorkspaceMetadataInPlace] == "true"
	age := now.Sub(remote.HeartbeatAt)
	if age < 0 {
		age = 0
	}
	workers := append([]string(nil), remote.Workers...)
	if workers == nil {
		workers = []string{}
	}
	return serviceTaskSummary{
		TaskID:              remote.Name,
		Agent:               remote.Name,
		Thread:              t3.ServiceWorkspaceRoutingThread(metadata),
		Repository:          metadata[t3.ServiceWorkspaceMetadataRepository],
		Workspace:           metadata[t3.ServiceWorkspaceMetadataWorkspace],
		InPlace:             inPlace,
		SessionBackend:      metadata[t3.ServiceWorkspaceMetadataSessionBackend],
		IssueURL:            metadata[t3.ServiceWorkspaceMetadataIssueURL],
		IssueRepository:     metadata[t3.ServiceWorkspaceMetadataIssueRepo],
		IssueNumber:         issueNumber,
		IssueTitle:          metadata[t3.ServiceWorkspaceMetadataIssueTitle],
		OpeningTitle:        metadata[t3.ServiceWorkspaceMetadataOpeningTitle],
		BranchSourceTaskID:  metadata[t3.ServiceWorkspaceMetadataBranchSource],
		BranchBoundaryEntry: metadata[t3.ServiceWorkspaceMetadataBranchBoundary],
		Remote:              true,
		RemotePlacement:     remote.Placement,
		RemoteWorkers:       workers,
		RemoteStale:         age > serviceWorkerStaleAfter,
		RemoteRegistered:    remoteRegistered,
	}
}

// withServiceAssignment attaches lifecycle authority without overwriting the
// heartbeat fields. During an unauthorized move those two placements can
// deliberately differ, and hiding either one would make the fail-closed state
// harder to diagnose.
func withServiceAssignment(summary serviceTaskSummary, assignment t3.ServiceWorkerAssignment, ok bool) serviceTaskSummary {
	if !ok {
		return summary
	}
	summary.AssignmentState = assignment.State
	summary.AssignmentPlacement = assignment.Placement
	summary.AssignmentRevision = assignment.Revision
	summary.AssignmentUpdatedAt = assignment.UpdatedAt
	return summary
}

// summarizeServiceAssignmentTask is the deliberately sparse row used when the
// lifecycle tombstone is the only remaining evidence. Cleanup may have removed
// workspace.json before first discovery, so there is no trustworthy repository
// or checkout metadata left to display; preserving the bare identity is still
// important because otherwise the operator could not reinstate a mistaken
// retirement or distinguish it from a never-assigned task.
func summarizeServiceAssignmentTask(assignment t3.ServiceWorkerAssignment) serviceTaskSummary {
	return withServiceAssignment(serviceTaskSummary{TaskID: assignment.Agent, Agent: assignment.Agent}, assignment, true)
}

// remoteWorkspace finds one remote capability by task ID. A live heartbeat is
// preferred because worker ownership and conflicts are operational state, but
// an imported registration intentionally survives restart/shutdown gaps. In
// that gap the newest synchronized snapshot remains valid read-only display
// evidence; it never resurrects execution by itself because queue placement
// still waits for an executor in the remote domain.
func (c serviceControl) remoteWorkspace(ctx context.Context, id string) (t3.ServiceRemoteWorkspace, bool, error) {
	discovery, err := c.service.DiscoverRemoteWorkspaces(ctx)
	if err != nil {
		return t3.ServiceRemoteWorkspace{}, false, err
	}
	for _, remote := range discovery.Workspaces {
		if remote.Name == id {
			return remote, true, nil
		}
	}
	assigned := false
	assignmentPlacement := ""
	if !c.service.RemoteWorkspaceRegistered(id) {
		// Retirement removes admission but must not erase the last synchronized
		// read-only routing metadata. The durable lifecycle row is enough to prove
		// that this identity was assigned on this control plane; using the cached
		// snapshot here preserves transcript/run lookup and cancellation for work
		// that was admitted before retirement without making the retired agent
		// eligible for new input.
		assignment, err := c.service.WorkerAssignment(ctx, id)
		if err != nil {
			if errors.Is(err, t3.ErrServiceWorkerAssignmentNotFound) || errors.Is(err, t3.ErrServiceWorkerAssignmentUnavailable) {
				return t3.ServiceRemoteWorkspace{}, false, nil
			}
			return t3.ServiceRemoteWorkspace{}, false, err
		}
		assigned = true
		assignmentPlacement = assignment.Placement
	}
	for _, remote := range c.service.LastRemoteWorkspaces() {
		if remote.Name == id {
			return remote, true, nil
		}
	}
	if assigned {
		// A control-plane restart has no cached heartbeat snapshot, but replication
		// rows and the durable assignment are still shared SQL state. Return a
		// deliberately sparse remote identity rather than fabricating checkout or
		// thread metadata: read-only artifact review must survive worker downtime,
		// while empty metadata keeps transcript/routing projections honest.
		return t3.ServiceRemoteWorkspace{Name: id, Placement: assignmentPlacement}, true, nil
	}
	return t3.ServiceRemoteWorkspace{}, false, nil
}

// tasks lists durable task records without validating each live Git checkout.
// Console rendering must remain useful while one worktree is temporarily moved
// or broken; the detail endpoint performs the stricter workspace.Open check.
func (c serviceControl) tasks(w http.ResponseWriter, r *http.Request) {
	if c.team != nil {
		c.teamTasks(w, r)
		return
	}
	items, warnings := workspace.ListPartial(c.state)
	out := serviceTasksResponse{Tasks: make([]serviceTaskSummary, 0, len(items))}
	assignmentRows, assignmentErr := c.service.ListWorkerAssignments(r.Context())
	assignments := make(map[string]t3.ServiceWorkerAssignment, len(assignmentRows))
	if assignmentErr != nil {
		out.Warnings = append(out.Warnings, "worker assignment lifecycle unavailable: "+assignmentErr.Error())
	} else {
		for _, assignment := range assignmentRows {
			assignments[assignment.Agent] = assignment
		}
	}
	shown := make(map[string]bool, len(items))
	for _, item := range items {
		shown[item.ID] = true
		assignment, hasAssignment := assignments[item.ID]
		summary := withServiceAssignment(c.summarizeLocalServiceTask(r.Context(), item, c.service.WorkspaceRegistered(item.ID)), assignment, hasAssignment)
		summary.ArtifactFiles = serviceArtifactFileNames(c.state, item.ID, 30, item.InputFiles)
		out.Tasks = append(out.Tasks, summary)
	}
	for _, warning := range warnings {
		out.Warnings = append(out.Warnings, warning.Error())
	}
	// Remote rows are additive rather than a substitute for local records. If a
	// workspace exists in both inventories, the local record wins because it
	// carries authoritative artifact/checkpoint metadata. A cross-placement
	// duplicate is ambiguous migration evidence and is surfaced through discovery
	// warnings rather than silently retargeting input to the remote machine.
	discovery, err := c.service.DiscoverRemoteWorkspaces(r.Context())
	if err != nil {
		out.Warnings = append(out.Warnings, "remote worker discovery unavailable: "+err.Error())
	}
	now := time.Now().UTC()
	if err == nil {
		out.Warnings = append(out.Warnings, discovery.Warnings...)
		for _, remote := range discovery.Workspaces {
			if shown[remote.Name] {
				continue
			}
			shown[remote.Name] = true
			assignment, hasAssignment := assignments[remote.Name]
			summary := summarizeRemoteServiceTask(remote, c.service.RemoteWorkspaceRegistered(remote.Name), now)
			out.Tasks = append(out.Tasks, withServiceAssignment(summary, assignment, hasAssignment))
		}
	}
	// Registration is intentionally stable across worker restarts. Mirror that
	// lifecycle in the list read model with cached snapshots; otherwise a
	// graceful heartbeat-row removal would make an existing remote task vanish
	// even though its queued transcript, approvals and future revisions remain
	// valid durable operations waiting for the worker domain to return. A
	// lifecycle row is sufficient evidence to keep the cached display too:
	// revoked tasks must remain inspectable instead of disappearing exactly
	// when the operator needs reinstatement.
	for _, remote := range c.service.LastRemoteWorkspaces() {
		assignment, hasAssignment := assignments[remote.Name]
		if shown[remote.Name] || (!hasAssignment && !c.service.RemoteWorkspaceRegistered(remote.Name)) {
			continue
		}
		shown[remote.Name] = true
		summary := summarizeRemoteServiceTask(remote, c.service.RemoteWorkspaceRegistered(remote.Name), now)
		out.Tasks = append(out.Tasks, withServiceAssignment(summary, assignment, hasAssignment))
	}
	// Assignment-only rows are the important cleanup edge: local metadata may
	// already be gone and the worker may never have been discovered in this
	// process. The sparse row is not a ghost task admission path; it exists so
	// the durable tombstone remains visible and explicitly reversible.
	for _, assignment := range assignmentRows {
		if shown[assignment.Agent] {
			continue
		}
		shown[assignment.Agent] = true
		out.Tasks = append(out.Tasks, summarizeServiceAssignmentTask(assignment))
	}
	c.writeTaskList(w, r, out)
}

func (c serviceControl) writeTaskList(w http.ResponseWriter, r *http.Request, out serviceTasksResponse) {
	// Session titles are derived in one bounded SQL read after the inventory is
	// assembled. A title failure must not hide the authoritative task list: it
	// is cosmetic metadata, and the console still has repository/task-ID
	// fallbacks for rows created before durable chat admission existed.
	visibleTaskIDs := make([]string, 0, len(out.Tasks))
	for _, task := range out.Tasks {
		visibleTaskIDs = append(visibleTaskIDs, task.TaskID)
	}
	openingPrompts, err := c.service.OpeningOperatorPrompts(r.Context(), visibleTaskIDs)
	if err != nil {
		if c.team == nil {
			out.Warnings = append(out.Warnings, "session titles unavailable: "+err.Error())
		}
	} else {
		openingTitles := make(map[string]string, len(openingPrompts))
		for _, opening := range openingPrompts {
			openingTitles[opening.Task] = serviceOpeningTitle(opening.OperatorPrompt)
		}
		for i := range out.Tasks {
			if openingTitle := openingTitles[out.Tasks[i].TaskID]; openingTitle != "" {
				out.Tasks[i].OpeningTitle = openingTitle
			}
		}
	}
	writeServiceJSON(w, http.StatusOK, out)
}

// workers lists operational execution capability discovered through the
// shared SQL service store. It deliberately does not infer workspace
// materialization or liveness: a row proves only that one worker process
// recently advertised exact placement/agent construction capability. Durable
// remote intake rows are the separate creation workflow; non-loopback
// transport security remains outside the v0 boundary.
func (c serviceControl) workers(w http.ResponseWriter, r *http.Request) {
	entries, err := c.service.WorkerDirectory(r.Context())
	if errors.Is(err, t3.ErrServiceWorkerDirectoryUnavailable) {
		writeServiceError(w, http.StatusNotImplemented, err)
		return
	}
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("list service workers: %w", err))
		return
	}
	now := time.Now().UTC()
	out := serviceWorkersResponse{
		Workers:               make([]serviceWorkerStatus, 0, len(entries)),
		RemoteAssignment:      true,
		RemoteExecutionNotice: "remote control covers scanned or provisioned remote workspaces through the shared thread log; fixed review artifacts replicate through the shared service store, while remote checkout restore is not implemented",
	}
	for _, entry := range entries {
		age := now.Sub(entry.HeartbeatAt)
		if age < 0 {
			age = 0
		}
		placements := append([]string(nil), entry.Placements...)
		if placements == nil {
			placements = []string{}
		}
		agents := append([]t3.ServiceWorkerAgent(nil), entry.Agents...)
		if agents == nil {
			agents = []t3.ServiceWorkerAgent{}
		}
		out.Workers = append(out.Workers, serviceWorkerStatus{
			ID:          entry.ID,
			Placements:  placements,
			Agents:      agents,
			HeartbeatAt: entry.HeartbeatAt,
			AgeSeconds:  int64(age / time.Second),
			Stale:       age > serviceWorkerStaleAfter,
		})
	}
	out.HeartbeatError, out.HeartbeatErrorAt = c.service.WorkerHeartbeatError()
	out.RemoteSyncError, out.RemoteSyncErrorAt = c.service.RemoteWorkspaceSyncError()
	writeServiceJSON(w, http.StatusOK, out)
}

// taskAssignment treats a missing lifecycle row as ordinary absence while
// preserving store failures. A missing row and a revoked tombstone are
// different lifecycle facts and must never be collapsed in the console.
func (c serviceControl) taskAssignment(ctx context.Context, id string) (t3.ServiceWorkerAssignment, bool, error) {
	assignment, err := c.service.WorkerAssignment(ctx, id)
	if errors.Is(err, t3.ErrServiceWorkerAssignmentNotFound) || errors.Is(err, t3.ErrServiceWorkerAssignmentUnavailable) {
		return t3.ServiceWorkerAssignment{}, false, nil
	}
	if err != nil {
		return t3.ServiceWorkerAssignment{}, false, err
	}
	return assignment, true, nil
}

func (c serviceControl) taskMigration(ctx context.Context, id string) (*t3.ServiceMigration, error) {
	migration, err := c.service.ServiceMigration(ctx, id)
	if errors.Is(err, t3.ErrServiceMigrationNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &migration, nil
}

// Preserve the display text of copied inputs without projecting the parent
// task's live queue into the child. The same rule applies to remote workspaces.
func (c serviceControl) branchMessages(ctx context.Context, summary serviceTaskSummary, own []t3.ServiceOperatorMessage) ([]t3.ServiceOperatorMessage, bool) {
	if summary.BranchSourceTaskID == "" {
		return own, false
	}
	inherited, err := c.service.ForkOperatorMessages(ctx, summary.Thread, summary.BranchSourceTaskID, summary.BranchBoundaryEntry)
	if err != nil {
		return own, true
	}
	return append(own, inherited...), false
}

func (c serviceControl) taskDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	operatorMessages, operatorMessagesErr := c.service.OperatorMessagesForTask(r.Context(), id)
	if operatorMessagesErr != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read operator messages: %w", operatorMessagesErr))
		return
	}
	migration, migrationErr := c.taskMigration(r.Context(), id)
	if migrationErr != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read checkout migration: %w", migrationErr))
		return
	}
	branchSnapshots, branchSnapshotsErr := c.service.TurnSnapshotsForTask(r.Context(), id, 10000)
	if branchSnapshotsErr != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read branch snapshots: %w", branchSnapshotsErr))
		return
	}
	assignment, hasAssignment, assignmentErr := c.taskAssignment(r.Context(), id)
	if assignmentErr != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read worker assignment: %w", assignmentErr))
		return
	}
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
			return
		}
		remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id)
		if remoteErr != nil {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("discover remote task: %w", remoteErr))
			return
		}
		if !ok {
			if !hasAssignment {
				writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
				return
			}
			c.writeTaskDetail(w, r, serviceTaskDetailResponse{
				serviceTaskSummary: withServiceAssignment(summarizeServiceAssignmentTask(assignment), assignment, true),
				RemoteLimitation:   "only the durable assignment lifecycle row remains visible on this control plane; local task metadata and remote checkout files are unavailable, so reinstatement requires a worker domain that still scans the same task identity",
				Migration:          migration,
				OperatorMessages:   operatorMessages,
			})
			return
		}
		summary := withServiceAssignment(summarizeRemoteServiceTask(remote, c.service.RemoteWorkspaceRegistered(id), time.Now().UTC()), assignment, hasAssignment)
		messages, unavailable := c.branchMessages(r.Context(), summary, operatorMessages)
		c.writeTaskDetail(w, r, serviceTaskDetailResponse{
			serviceTaskSummary:          summary,
			RemoteLimitation:            "remote workspace checkout files and checkpoint restore remain unavailable on this control plane; transcript, approvals, cancellation, revision and replicated review artifacts use the shared durable SQL state",
			Artifacts:                   c.readRemoteServiceArtifactSummary(r.Context(), id),
			Migration:                   migration,
			OperatorMessages:            messages,
			InheritedPromptsUnavailable: unavailable,
			BranchSnapshots:             branchSnapshots,
			LatestRunID:                 c.service.LatestRunID(r.Context(), summary.Thread),
		})
		return
	}
	history, historyErr := workspace.ReadRestoreAudit(c.state, id)
	historyError := ""
	if historyErr != nil {
		historyError = historyErr.Error()
	}
	summary := withServiceAssignment(c.summarizeLocalServiceTask(r.Context(), item, c.service.WorkspaceRegistered(id)), assignment, hasAssignment)
	messages, unavailable := c.branchMessages(r.Context(), summary, operatorMessages)
	approvalModeBlock := approvalModeControlBlock(item, assignment, hasAssignment, migration, c.service.ExecutionPlacement())
	approvalModeControl := approvalModeBlock == nil && item.ApprovalMode != ""
	approvalModeReason := ""
	if approvalModeBlock != nil {
		approvalModeReason = approvalModeBlock.Error()
	} else if item.ApprovalMode == "" {
		approvalModeReason = "task has no recorded approval mode"
	}
	artifacts := readServiceArtifactSummary(c.state, id)
	artifacts.Patch.FileSizes = serviceWorkspaceFileSizes(item, artifacts.Patch.FileNames)
	artifacts.Patch.FileValidations = serviceWorkspaceFileValidations(item, artifacts.Patch.FileNames)
	c.writeTaskDetail(w, r, serviceTaskDetailResponse{
		serviceTaskSummary:          summary,
		Artifacts:                   artifacts,
		InputFiles:                  item.InputFiles,
		InputReview:                 serviceInputReview(item),
		BaseCommit:                  item.Base,
		RestoreHistory:              history,
		RestoreHistoryError:         historyError,
		Migration:                   migration,
		OperatorMessages:            messages,
		InheritedPromptsUnavailable: unavailable,
		ApprovalModeControl:         approvalModeControl,
		ApprovalModeControlReason:   approvalModeReason,
		BranchSnapshots:             branchSnapshots,
		LatestRunID:                 c.service.LatestRunID(r.Context(), summary.Thread),
	})
}

// summarizeServiceArtifactParts converts the small metadata artifacts into the
// console summary once patch presence/size and a bounded reader have been
// supplied by either the local filesystem or the remote SQL transport. Keeping
// the parsing backend-independent is important for provenance: a remote
// replica must produce exactly the same counts as the artifact file that the
// execution domain wrote, rather than a subtly different console projection.
func summarizeServiceArtifactParts(patchAvailable bool, patchSize int64, readArtifact func(string) ([]byte, error)) serviceArtifactsSummary {
	var out serviceArtifactsSummary
	if patchAvailable {
		out.Patch.Available = true
		out.Patch.SizeBytes = patchSize
	}
	if raw, err := readArtifact("patch.json"); err == nil {
		var patch workspace.PatchArtifact
		if json.Unmarshal(raw, &patch) == nil {
			out.Patch.Empty = patch.Empty
			out.Patch.GeneratedAt = patch.GeneratedAt
			out.Patch.Files = len(patch.Files)
			out.Patch.ExcludedFiles = len(patch.ExcludedFiles)
			const maxSummaryFileNames = 100
			names := patch.Files
			if len(names) > maxSummaryFileNames {
				names = names[:maxSummaryFileNames]
			}
			out.Patch.FileNames = append([]string(nil), names...)
		}
	}
	if raw, err := readArtifact("evidence.json"); err == nil {
		var evidence issueEvidenceArtifact
		if json.Unmarshal(raw, &evidence) == nil && validateIssueEvidenceArtifact(evidence) == nil {
			out.Evidence = serviceEvidenceSummary{
				Available:          true,
				GeneratedAt:        evidence.GeneratedAt,
				AttemptedCommands:  len(evidence.AttemptedCommands),
				SuccessfulCommands: len(evidence.SuccessfulCommands),
				PendingCommands:    len(evidence.PendingCommands),
				Claims:             len(evidence.Claims),
				FalseClaims:        evidence.FalseClaims,
			}
		}
	}
	if raw, err := readArtifact("artifact-errors.jsonl"); err == nil {
		lines := strings.Split(string(raw), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			out.ArtifactErrors++
			var diagnostic serviceArtifactError
			text := line
			if json.Unmarshal([]byte(line), &diagnostic) == nil && diagnostic.Error != "" {
				text = diagnostic.Time.Format(time.RFC3339) + " " + diagnostic.Kind + ": " + diagnostic.Error
			}
			out.ArtifactErrorDetails = append(out.ArtifactErrorDetails, truncateRunes(text, 500))
		}
		// The console needs the newest actionable diagnostics, not an unbounded
		// copy of a long-lived append-only log. Keep the total count exact while
		// bounding detail text in every detail refresh.
		if len(out.ArtifactErrorDetails) > 5 {
			out.ArtifactErrorDetails = append([]string(nil), out.ArtifactErrorDetails[len(out.ArtifactErrorDetails)-5:]...)
		}
	}
	return out
}

// readServiceArtifactSummary is metadata-only by design. The console can then
// fetch one artifact explicitly; list/detail responses stay small even when a
// patch is large, and corrupt artifact JSON never makes the task itself
// disappear from the operational view.
// serviceArtifactFileNames reads only the delivered-file list for the
// list-level search index. It deliberately shares the os.Root-constrained
// artifact directory access of the detail reader: search indexing must never
// become a second path-resolution implementation with its own traversal
// exposure. Missing or corrupt metadata simply yields no names — search
// absence is the honest projection of "no recorded delivery".
func serviceArtifactFileNames(state, id string, limit int, inputs []string) []string {
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return nil
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return nil
	}
	defer root.Close()
	file, err := root.Open("patch.json")
	if err != nil {
		return nil
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 4<<20))
	if err != nil {
		return nil
	}
	var patch workspace.PatchArtifact
	if json.Unmarshal(raw, &patch) != nil {
		return nil
	}
	// The patch includes staged attachments. Keep the session list focused
	// on new paths without hiding same-name edits from the full patch view.
	names := slices.DeleteFunc(patch.Files, func(name string) bool {
		return slices.Contains(inputs, name)
	})
	if len(names) > limit {
		names = names[:limit]
	}
	return append([]string(nil), names...)
}

// serviceFileValidation is the type-aware integrity verdict for one
// delivered file. "Valid" means the bytes satisfy the format's structural
// contract — a CSV parses with consistent column counts, JSON parses, a PNG
// carries its magic header. It deliberately says nothing about semantic
// correctness of the content itself, which remains the evidence artifact's
// job; conflating the two would overclaim verification.
type serviceFileValidation struct {
	Type      string `json:"type"`
	Valid     bool   `json:"valid"`
	Unchecked bool   `json:"unchecked,omitempty"`
	Rows      int    `json:"rows,omitempty"`
	Columns   int    `json:"columns,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// A workspace-relative path must retain its identity across the manifest,
// file list and download. Do not normalize traversal to a different file.
func serviceFilePath(name string) bool {
	if name == "" || name == "." || strings.HasPrefix(name, "/") || path.Clean(name) != name {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// serviceWorkspaceFileValidations parses delivered files in-process according
// to their extension-implied format. Confinement matches the file endpoint:
// os.Root inside the worktree, corrupt metadata paths simply yield no row.
// Files larger than the validation cap are reported as unchecked rather than
// silently skipped — honesty about coverage matters more than a green badge,
// and executing the file (py_compile et al.) is never validation, so no
// interpreter ever runs here.
func serviceWorkspaceFileValidations(item workspace.Workspace, names []string) map[string]serviceFileValidation {
	if len(names) == 0 || item.Path == "" {
		return nil
	}
	root, err := os.OpenRoot(item.Path)
	if err != nil {
		return nil
	}
	defer root.Close()
	out := map[string]serviceFileValidation{}
	for _, name := range names {
		if !serviceFilePath(name) {
			continue
		}
		validation, checked := validateServiceWorkspaceFile(root, name)
		if checked {
			out[name] = validation
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const serviceFileValidationCap = 4 << 20

func validateServiceWorkspaceFile(root *os.Root, rel string) (serviceFileValidation, bool) {
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return serviceFileValidation{}, false
	}
	kind := serviceFileValidationType(rel)
	if kind == "" {
		return serviceFileValidation{}, false
	}
	if info.Size() > serviceFileValidationCap {
		return serviceFileValidation{Type: kind, Unchecked: true, Detail: "unchecked: file exceeds the 4 MiB validation cap"}, true
	}
	file, err := root.Open(rel)
	if err != nil {
		return serviceFileValidation{}, false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, serviceFileValidationCap+1))
	if err != nil {
		return serviceFileValidation{Type: kind, Unchecked: true, Detail: "unreadable: " + err.Error()}, true
	}
	return validateServiceFileBytes(kind, data), true
}

// serviceFileValidationType maps a delivered file name to its validation
// contract. Code files intentionally have no entry: their honest check is
// execution, which the evidence artifact already records — a syntax-only
// parse would add a second, weaker verdict that contradicts nothing and
// teaches reviewers to trust the wrong signal.
func serviceFileValidationType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".csv":
		return "csv"
	case ".tsv":
		return "tsv"
	case ".json":
		return "json"
	case ".jsonl", ".ndjson":
		return "jsonl"
	case ".md", ".markdown":
		return "markdown"
	case ".txt", ".text":
		return "text"
	case ".png":
		return "png"
	case ".jpg", ".jpeg":
		return "jpeg"
	case ".gif":
		return "gif"
	case ".pdf":
		return "pdf"
	case ".zip":
		return "zip"
	}
	return ""
}

func validateServiceFileBytes(kind string, data []byte) serviceFileValidation {
	if len(data) > serviceFileValidationCap {
		return serviceFileValidation{Type: kind, Unchecked: true, Detail: "unchecked: file exceeds the 4 MiB validation cap"}
	}
	switch kind {
	case "csv", "tsv":
		return validateServiceSeparatedValues(kind, data)
	case "jsonl":
		if !utf8.Valid(data) {
			return serviceFileValidation{Type: kind, Detail: "not valid UTF-8 text"}
		}
		rows := 0
		for line := range bytes.Lines(data) {
			rows++
			if !json.Valid(line) {
				return serviceFileValidation{Type: kind, Detail: "invalid JSON at line " + strconv.Itoa(rows)}
			}
		}
		if rows == 0 {
			return serviceFileValidation{Type: kind, Detail: "no rows"}
		}
		return serviceFileValidation{Type: kind, Valid: true, Rows: rows, Detail: strconv.Itoa(rows) + " JSON records"}
	case "json":
		if !utf8.Valid(data) || !json.Valid(data) {
			return serviceFileValidation{Type: kind, Valid: false, Detail: "invalid JSON"}
		}
		return serviceFileValidation{Type: kind, Valid: true, Detail: "parses as JSON"}
	case "markdown", "text":
		if !utf8.Valid(data) {
			return serviceFileValidation{Type: kind, Valid: false, Detail: "not valid UTF-8 text"}
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return serviceFileValidation{Type: kind, Valid: false, Detail: "file is empty"}
		}
		return serviceFileValidation{Type: kind, Valid: true, Detail: "readable UTF-8 text"}
	case "png":
		return validateServiceMagic(kind, data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	case "jpeg":
		return validateServiceMagic(kind, data, []byte{0xff, 0xd8, 0xff})
	case "gif":
		return validateServiceMagic(kind, data, []byte("GIF8"))
	case "pdf":
		return validateServiceMagic(kind, data, []byte("%PDF-"))
	case "zip":
		return validateServiceMagic(kind, data, []byte{'P', 'K', 0x03, 0x04})
	}
	return serviceFileValidation{Type: kind, Valid: false, Detail: "no validator for this type"}
}

func validateServiceMagic(kind string, data, magic []byte) serviceFileValidation {
	if len(data) < len(magic) || !bytes.Equal(data[:len(magic)], magic) {
		return serviceFileValidation{Type: kind, Valid: false, Detail: "missing " + kind + " magic header"}
	}
	return serviceFileValidation{Type: kind, Valid: true, Detail: "valid " + kind + " header"}
}

// validateServiceSeparatedValues enforces the contract a downstream
// spreadsheet user actually depends on: every row parses and carries the same
// column count as the header. Row and column counts ride in the detail string
// because "valid CSV" alone does not distinguish a one-line stub from the
// promised weekly report.
func validateServiceSeparatedValues(kind string, data []byte) serviceFileValidation {
	if !utf8.Valid(data) {
		return serviceFileValidation{Type: kind, Valid: false, Detail: "not valid UTF-8 text"}
	}
	reader := csv.NewReader(bytes.NewReader(data))
	if kind == "tsv" {
		reader.Comma = '\t'
	}
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true
	rows, width := 0, 0
	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return serviceFileValidation{Type: kind, Detail: "parse error: " + err.Error()}
		}
		rows++
		if rows == 1 {
			width = len(row)
		} else if len(row) != width {
			return serviceFileValidation{Type: kind, Detail: "row " + strconv.Itoa(rows) + " has " + strconv.Itoa(len(row)) + " columns, expected " + strconv.Itoa(width)}
		}
	}
	if rows == 0 {
		return serviceFileValidation{Type: kind, Detail: "no rows"}
	}
	return serviceFileValidation{Type: kind, Valid: true, Rows: rows, Columns: width, Detail: strconv.Itoa(rows) + " rows × " + strconv.Itoa(width) + " columns, consistent"}
}

// serviceWorkspaceFileSizes stats the delivered files inside the task
// worktree. Confinement matches the file-serving endpoint exactly: os.Root
// resolves within the worktree, so a malicious or corrupt patch metadata
// entry (../, absolute spelling, .git) simply yields no size rather than
// reading outside the workspace. Missing or unreadable files are absent from
// the map — the console renders those rows without a byte count instead of
// inventing one.
func serviceWorkspaceFileSizes(item workspace.Workspace, names []string) map[string]int64 {
	if len(names) == 0 || item.Path == "" {
		return nil
	}
	root, err := os.OpenRoot(item.Path)
	if err != nil {
		return nil
	}
	defer root.Close()
	out := map[string]int64{}
	for _, name := range names {
		if !serviceFilePath(name) {
			continue
		}
		info, err := root.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out[name] = info.Size()
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func readServiceArtifactSummary(state, id string) serviceArtifactsSummary {
	var out serviceArtifactsSummary
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return out
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return out
	}
	defer root.Close()
	// Metadata JSON and diagnostic JSONL are small by construction, but the
	// state directory is still operator input to this process. Cap summary
	// reads so one corrupt oversized artifact cannot make every detail refresh
	// allocate unbounded memory; patch.diff itself is only statted here because
	// legitimate patches may be much larger than these metadata files.
	const maxSummaryArtifactBytes = 16 << 20
	readArtifact := func(name string) ([]byte, error) {
		file, err := root.Open(name)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("artifact is not a regular file")
		}
		raw, err := io.ReadAll(io.LimitReader(file, maxSummaryArtifactBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxSummaryArtifactBytes {
			return nil, errors.New("artifact exceeds summary size limit")
		}
		return raw, nil
	}
	patchAvailable := false
	patchSize := int64(0)
	if info, err := root.Lstat("patch.diff"); err == nil && info.Mode().IsRegular() {
		patchAvailable = true
		patchSize = info.Size()
	}
	return summarizeServiceArtifactParts(patchAvailable, patchSize, readArtifact)
}

// readRemoteServiceArtifactSummary projects the verified SQL replica with the
// same parser used for local files. patch.diff remains metadata-only; the three
// small JSON/diagnostic artifacts are already digest-verified by Read and are
// capped again here so a valid but unexpectedly large transport object cannot
// make task-detail polling expensive.
func (c serviceControl) readRemoteServiceArtifactSummary(ctx context.Context, id string) serviceArtifactsSummary {
	patchAvailable := false
	patchSize := int64(0)
	if meta, err := c.service.ServiceArtifactMetadata(ctx, id, "patch.diff"); err == nil {
		patchAvailable = true
		patchSize = meta.Bytes
	}
	const maxSummaryArtifactBytes = 16 << 20
	readArtifact := func(name string) ([]byte, error) {
		artifact, err := c.service.ReadServiceArtifact(ctx, id, name)
		if err != nil {
			return nil, err
		}
		if len(artifact.Data) > maxSummaryArtifactBytes {
			return nil, errors.New("remote artifact exceeds summary size limit")
		}
		return artifact.Data, nil
	}
	return summarizeServiceArtifactParts(patchAvailable, patchSize, readArtifact)
}

func serviceArtifactContentType(name string) (string, bool) {
	switch name {
	case "patch.diff":
		return "text/plain; charset=utf-8", true
	case "patch.json", "evidence.json":
		return "application/json; charset=utf-8", true
	default:
		return "", false
	}
}

// fileSnapshot resolves a completed turn in its original task and thread.
// Neither a file nor an archive endpoint accepts a Git revision from a client.
func (c serviceControl) fileSnapshot(ctx context.Context, item workspace.Workspace, turn string) (string, time.Time, error) {
	snapshot, err := c.service.TurnSnapshot(ctx, item.ID, turn)
	if err != nil || snapshot.Task != item.ID || snapshot.Thread != item.Thread || snapshot.Error != "" {
		return "", time.Time{}, errors.New("no matching task snapshot")
	}
	ref, _, _, err := t3.CheckpointRefs(snapshot.Checkpoint)
	if err != nil {
		return "", time.Time{}, errors.New("no usable task snapshot")
	}
	return ref, snapshot.CreatedAt, nil
}

// taskWorkspaceFile serves one regular file from inside the task workspace so
// the operator can take away the actual deliverable — the CSV, document or
// script — rather than reconstructing it from a patch (C08). It is deliberately
// narrower than a filesystem API: the path is confined by os.Root (which
// refuses traversal and symlink escapes enforcement-locally), git metadata is
// never deliverable content, and every response is served as an attachment
// with nosniff so workspace HTML cannot execute in the console's origin.
// Remote tasks have no local worktree; they fail honestly instead of guessing.
func (c serviceControl) taskWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	taskWorkspace, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, ok, remoteErr := c.remoteWorkspace(r.Context(), id); remoteErr == nil && ok {
				writeServiceError(w, http.StatusConflict, errors.New("workspace files of remotely executed tasks are not available from this service"))
				return
			}
		}
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	rel := r.PathValue("path")
	if !serviceFilePath(rel) {
		writeServiceError(w, http.StatusNotFound, errors.New("no such workspace file"))
		return
	}
	// Only accept a boundary belonging to this exact task. Never accept a
	// Git ref from the client or fall back to live bytes for a missing version.
	if r.URL.Query().Has("turn") {
		boundary := r.URL.Query().Get("turn")
		if boundary == "" || len(boundary) > 512 || len(r.URL.Query()["turn"]) != 1 || taskWorkspace.InPlace {
			writeServiceError(w, http.StatusBadRequest, errors.New("invalid file version"))
			return
		}
		ref, createdAt, err := c.fileSnapshot(r.Context(), taskWorkspace, boundary)
		if err != nil {
			writeServiceError(w, http.StatusNotFound, err)
			return
		}
		data, err := workspace.SnapshotFile(r.Context(), taskWorkspace.Path, ref, rel)
		if err != nil {
			writeServiceError(w, http.StatusNotFound, errors.New("file unavailable at this turn or larger than 8 MiB"))
			return
		}
		name := path.Base(rel)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
		serveWorkspaceContent(w, r, name, createdAt, int64(len(data)), strings.NewReader(data))
		return
	}
	root, err := os.OpenRoot(taskWorkspace.Path)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	defer root.Close()
	file, err := root.Open(rel)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("workspace file unavailable: %w", err))
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	if !info.Mode().IsRegular() {
		writeServiceError(w, http.StatusForbidden, errors.New("workspace path is not a regular file"))
		return
	}
	name := path.Base(rel)
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		// Platform mime databases are inconsistent for source and data files
		// (.py is unregistered on stock macOS), yet the preview surface only
		// needs the text/binary distinction. Everything stays an attachment
		// with nosniff either way, so a text type here cannot become script
		// execution in the console origin.
		switch strings.ToLower(path.Ext(name)) {
		case ".py", ".js", ".ts", ".go", ".rs", ".java", ".c", ".h", ".cpp", ".rb", ".sh", ".txt", ".md", ".log", ".json", ".yaml", ".yml", ".toml", ".xml", ".sql", ".diff", ".patch":
			contentType = "text/plain; charset=utf-8"
		case ".csv":
			contentType = "text/csv; charset=utf-8"
		case ".html", ".htm":
			contentType = "text/plain; charset=utf-8"
		case ".svg":
			contentType = "text/plain; charset=utf-8"
		default:
			contentType = "application/octet-stream"
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	serveWorkspaceContent(w, r, name, info.ModTime(), info.Size(), file)
}

// serveWorkspaceContent keeps the usual streaming download path. For an
// inspected file validate one bounded read and serve that very buffer, so a
// writer cannot make a preview display a verdict for a different revision.
func serveWorkspaceContent(w http.ResponseWriter, r *http.Request, name string, modified time.Time, size int64, reader io.ReadSeeker) {
	if kind := serviceFileValidationType(name); kind != "" && r.URL.Query().Get("inspect") == "1" {
		check := serviceFileValidation{Type: kind, Unchecked: true, Detail: "unchecked: file exceeds the 4 MiB validation cap"}
		if size <= serviceFileValidationCap {
			data, err := io.ReadAll(io.LimitReader(reader, serviceFileValidationCap+1))
			if err != nil || len(data) > serviceFileValidationCap {
				writeServiceError(w, http.StatusConflict, errors.New("cannot read a bounded copy of this file"))
				return
			}
			check = validateServiceFileBytes(kind, data)
			reader = bytes.NewReader(data)
		}
		// Clients use structured counts and localized labels. Keep the
		// response header ASCII and avoid repeating a human-readable success.
		if check.Valid {
			check.Detail = ""
		}
		raw, _ := json.Marshal(check)
		w.Header().Set("X-Coder-File-Check", string(raw))
	}
	http.ServeContent(w, r, name, modified, reader)
}

// taskArtifact serves exactly the three review artifacts the console knows how
// to present. It is intentionally not a general file endpoint: workspace and
// state-directory traversal would turn an operator-only review feature into a
// local file disclosure primitive.
func (c serviceControl) taskArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	name := r.PathValue("name")
	if _, err := workspace.Open(r.Context(), c.state, id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id); remoteErr == nil && ok && remote.Name != "" {
				contentType, valid := serviceArtifactContentType(name)
				if !valid {
					writeServiceError(w, http.StatusNotFound, errors.New("unknown artifact"))
					return
				}
				artifact, readErr := c.service.ReadServiceArtifact(r.Context(), id, name)
				if errors.Is(readErr, t3.ErrServiceArtifactNotFound) {
					writeServiceError(w, http.StatusNotFound, errors.New("remote artifact replica is unavailable"))
					return
				}
				if readErr != nil {
					writeServiceError(w, http.StatusConflict, fmt.Errorf("remote artifact replica is corrupt or unavailable: %w", readErr))
					return
				}
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("Cache-Control", "no-store")
				http.ServeContent(w, r, name, artifact.Meta.UpdatedAt, bytes.NewReader(artifact.Data))
				return
			}
		}
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	contentType, valid := serviceArtifactContentType(name)
	if !valid {
		writeServiceError(w, http.StatusNotFound, errors.New("unknown artifact"))
		return
	}
	task, err := workspace.TaskDir(c.state, id)
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}
	// Open through a filesystem root rather than concatenating and trusting a
	// path checked before use. Artifact names are fixed literals today, but the
	// root keeps that invariant enforcement-local if a future artifact name is
	// added incorrectly or a state-directory entry is replaced by a symlink.
	root, err := os.OpenRoot(task)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("artifact unavailable: %w", err))
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	if !info.Mode().IsRegular() {
		writeServiceError(w, http.StatusForbidden, errors.New("artifact is not a regular file"))
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	// ServeContent streams large patches and handles range requests instead of
	// copying a potentially large review artifact into memory merely to render
	// the first console view.
	http.ServeContent(w, r, name, info.ModTime(), file)
}

// taskRestoreArtifact serves one immutable artifact copy only when that copy
// is explicitly indexed by the durable restore audit. Re-reading the audit on
// every request keeps the endpoint from becoming a general file lookup under
// restore-artifacts/: the operator can name an audit row and one fixed
// artifact key, but cannot use path-shaped input to reach unrelated task data.
// The recorded byte count and SHA-256 are verified before rendering so local
// corruption cannot masquerade as the evidence captured at rollback time.
func (c serviceControl) taskRestoreArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := workspace.Open(r.Context(), c.state, id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id); remoteErr == nil && ok && remote.Name != "" {
				writeServiceError(w, http.StatusConflict, errors.New("remote restore artifacts are not transported to this control plane"))
				return
			}
		}
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		writeServiceError(w, http.StatusNotFound, errors.New("unknown restore artifact"))
		return
	}
	key := r.PathValue("side") + "/" + r.PathValue("name")
	_, artifactName, validKey := workspace.ValidateRestoreArtifactKey(key)
	if !validKey {
		writeServiceError(w, http.StatusNotFound, errors.New("unknown restore artifact"))
		return
	}
	history, err := workspace.ReadRestoreAudit(c.state, id)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read restore audit: %w", err))
		return
	}
	if index >= len(history) {
		writeServiceError(w, http.StatusNotFound, errors.New("unknown restore artifact"))
		return
	}
	entry := history[index]
	artifact, ok := entry.Artifacts[key]
	if !ok {
		writeServiceError(w, http.StatusNotFound, errors.New("restore artifact unavailable"))
		return
	}
	file, err := workspace.OpenRestoreArtifact(c.state, id, entry.SafetyCheckpoint, key)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("restore artifact unavailable: %w", err))
		return
	}
	defer file.Close()
	// Hash and copy in one pass, then serve the verified temporary copy rather
	// than rereading the original path. A local file can otherwise be replaced
	// or shortened between verification and ServeContent, making the digest
	// check evidence about bytes different from the bytes the browser received.
	verified, err := os.CreateTemp("", "coder-restore-artifact-*")
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	verifiedPath := verified.Name()
	defer func() {
		_ = verified.Close()
		_ = os.Remove(verifiedPath)
	}()
	digest := sha256.New()
	copied, err := io.Copy(io.MultiWriter(verified, digest), file)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("verify restore artifact: %w", err))
		return
	}
	if copied != artifact.Bytes || hex.EncodeToString(digest.Sum(nil)) != artifact.SHA256 {
		writeServiceError(w, http.StatusConflict, errors.New("restore artifact bytes no longer match the audit digest"))
		return
	}
	if _, err := verified.Seek(0, io.SeekStart); err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	info, err := verified.Stat()
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	contentType := "text/plain; charset=utf-8"
	if artifactName == "patch.json" || artifactName == "evidence.json" {
		contentType = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, artifactName, info.ModTime(), verified)
}

// taskWritePreview reads a bounded local file and computes the proposed result.
// An exported checkout retained here may be stale. Only the service with the
// active workspace can speak for the live file, including over an SSH tunnel.
func (c serviceControl) taskWritePreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Thread string          `json:"thread_id"`
		Tool   string          `json:"tool"`
		Args   json.RawMessage `json:"args"`
	}
	if !decodeServiceJSON(w, r, &req) {
		return
	}
	id := r.PathValue("id")
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, errors.New("task workspace unavailable"))
		return
	}
	_, remote, err := c.service.AssignedRemoteWorkspaceRoutingThread(r.Context(), id)
	if err != nil || remote || req.Thread == "" || req.Thread != item.Thread {
		writeServiceError(w, http.StatusConflict, errors.New("open the current task on its workspace service"))
		return
	}
	preview, err := t3.PreviewWrite(item.Path, item.Policy, req.Tool, req.Args)
	if err != nil {
		writeServiceError(w, http.StatusUnprocessableEntity, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, preview)
}

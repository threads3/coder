package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/threads3/coder/internal/workspace"
)

// consoleAssets contains only static presentation code. It is intentionally
// served without the bearer credential: no task data is embedded in it, and
// browsers cannot attach an Authorization header to an ordinary top-level
// navigation. Every data endpoint behind the UI still requires the operator
// token explicitly.
//
//go:embed console.html console.js console.css
var consoleAssets embed.FS

const consoleCSP = "default-src 'self'; connect-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

type serviceTaskSummary struct {
	TaskID          string    `json:"task_id"`
	Agent           string    `json:"agent"`
	Thread          string    `json:"thread_id,omitempty"`
	Repository      string    `json:"repository"`
	Workspace       string    `json:"workspace"`
	InPlace         bool      `json:"in_place"`
	Model           string    `json:"model,omitempty"`
	ApprovalMode    string    `json:"approval_mode,omitempty"`
	SessionBackend  string    `json:"session_backend,omitempty"`
	IssueURL        string    `json:"issue_url,omitempty"`
	IssueRepository string    `json:"issue_repository,omitempty"`
	IssueNumber     int       `json:"issue_number,omitempty"`
	IssueTitle      string    `json:"issue_title,omitempty"`
	PublishedURL    string    `json:"published_url,omitempty"`
	Checkpoint      string    `json:"checkpoint_id,omitempty"`
	Registered      bool      `json:"registered"`
	PublishedAt     time.Time `json:"published_at,omitempty"`
}

type serviceTasksResponse struct {
	Tasks    []serviceTaskSummary `json:"tasks"`
	Warnings []string             `json:"warnings,omitempty"`
}

type servicePatchSummary struct {
	Available     bool      `json:"available"`
	Empty         bool      `json:"empty"`
	GeneratedAt   time.Time `json:"generated_at,omitempty"`
	Files         int       `json:"files"`
	ExcludedFiles int       `json:"excluded_files"`
	SizeBytes     int64     `json:"size_bytes"`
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
}

type serviceTaskDetailResponse struct {
	serviceTaskSummary
	Artifacts           serviceArtifactsSummary       `json:"artifacts"`
	RestoreHistory      []workspace.RestoreAuditEntry `json:"restore_history,omitempty"`
	RestoreHistoryError string                        `json:"restore_history_error,omitempty"`
}

// installConsole registers the human console and its product read APIs. The
// console deliberately uses HTTP APIs rather than opening the SQL store or
// task internals in the browser; this keeps the browser surface aligned with
// the same authentication and approval boundaries a remote console would use.
func (c serviceControl) installConsole(mux *http.ServeMux, token string) {
	mux.HandleFunc("GET /coder/console", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/coder/console/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /coder/console/", serveConsoleAsset)
	mux.Handle("GET /coder/v1/tasks", operatorAuth(token, http.HandlerFunc(c.tasks)))
	mux.Handle("GET /coder/v1/tasks/{id}", operatorAuth(token, http.HandlerFunc(c.taskDetail)))
	mux.Handle("GET /coder/v1/tasks/{id}/artifacts/{name}", operatorAuth(token, http.HandlerFunc(c.taskArtifact)))
	mux.Handle("GET /coder/v1/tasks/{id}/restore-artifacts/{index}/{side}/{name}", operatorAuth(token, http.HandlerFunc(c.taskRestoreArtifact)))
}

func serveConsoleAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/coder/console/")
	if name == "" {
		name = "console.html"
	}
	var contentType string
	switch name {
	case "console.html":
		contentType = "text/html; charset=utf-8"
	case "console.js":
		contentType = "text/javascript; charset=utf-8"
	case "console.css":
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
	w.Header().Set("Content-Security-Policy", consoleCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func summarizeServiceTask(w workspace.Workspace, registered bool) serviceTaskSummary {
	return serviceTaskSummary{
		TaskID:          w.ID,
		Agent:           w.ID,
		Thread:          w.Thread,
		Repository:      w.Repository,
		Workspace:       w.Path,
		InPlace:         w.InPlace,
		Model:           w.Model,
		ApprovalMode:    w.ApprovalMode,
		SessionBackend:  w.SessionBackend,
		IssueURL:        w.IssueURL,
		IssueRepository: w.IssueRepository,
		IssueNumber:     w.IssueNumber,
		IssueTitle:      w.IssueTitle,
		PublishedURL:    w.PublishedURL,
		Checkpoint:      w.Checkpoint,
		Registered:      registered,
		PublishedAt:     w.PublishedAt,
	}
}

// tasks lists durable task records without validating each live Git checkout.
// Console rendering must remain useful while one worktree is temporarily moved
// or broken; the detail endpoint performs the stricter workspace.Open check.
func (c serviceControl) tasks(w http.ResponseWriter, r *http.Request) {
	items, warnings := workspace.ListPartial(c.state)
	out := serviceTasksResponse{Tasks: make([]serviceTaskSummary, 0, len(items))}
	for _, item := range items {
		out.Tasks = append(out.Tasks, summarizeServiceTask(item, c.service.WorkspaceRegistered(item.ID)))
	}
	for _, warning := range warnings {
		out.Warnings = append(out.Warnings, warning.Error())
	}
	writeServiceJSON(w, http.StatusOK, out)
}

func (c serviceControl) taskDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	history, historyErr := workspace.ReadRestoreAudit(c.state, id)
	historyError := ""
	if historyErr != nil {
		historyError = historyErr.Error()
	}
	writeServiceJSON(w, http.StatusOK, serviceTaskDetailResponse{
		serviceTaskSummary:  summarizeServiceTask(item, c.service.WorkspaceRegistered(id)),
		Artifacts:           readServiceArtifactSummary(c.state, id),
		RestoreHistory:      history,
		RestoreHistoryError: historyError,
	})
}

// readServiceArtifactSummary is metadata-only by design. The console can then
// fetch one artifact explicitly; list/detail responses stay small even when a
// patch is large, and corrupt artifact JSON never makes the task itself
// disappear from the operational view.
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
	if info, err := root.Lstat("patch.diff"); err == nil && info.Mode().IsRegular() {
		out.Patch.Available = true
		out.Patch.SizeBytes = info.Size()
	}
	if raw, err := readArtifact("patch.json"); err == nil {
		var patch workspace.PatchArtifact
		if json.Unmarshal(raw, &patch) == nil {
			out.Patch.Empty = patch.Empty
			out.Patch.GeneratedAt = patch.GeneratedAt
			out.Patch.Files = len(patch.Files)
			out.Patch.ExcludedFiles = len(patch.ExcludedFiles)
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
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) != "" {
				out.ArtifactErrors++
			}
		}
	}
	return out
}

// taskArtifact serves exactly the three review artifacts the console knows how
// to present. It is intentionally not a general file endpoint: workspace and
// state-directory traversal would turn an operator-only review feature into a
// local file disclosure primitive.
func (c serviceControl) taskArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	name := r.PathValue("name")
	if _, err := workspace.Open(r.Context(), c.state, id); err != nil {
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	var contentType string
	switch name {
	case "patch.diff":
		contentType = "text/plain; charset=utf-8"
	case "patch.json", "evidence.json":
		contentType = "application/json; charset=utf-8"
	default:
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

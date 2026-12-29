package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

// An intake key must identify one workspace before any worktree side effects.
// The reservation is NOT proof of delivery. Only the durable opening message
// in the selected service's store can turn this into an accepted submission.
type intakeReservation struct {
	Task    string    `json:"task"`
	Digest  string    `json:"digest"`
	Created time.Time `json:"created"`
	Failed  bool      `json:"failed,omitempty"`
	Cloning bool      `json:"cloning,omitempty"`
}

// A full Git transfer can take longer than an ordinary folder check.
// Use the same bound for preparation and receipt recovery across restarts.
func intakeTimeout(cloning bool) time.Duration {
	if cloning {
		return 10 * time.Minute
	}
	return 2 * time.Minute
}

func intakeDigest(req serviceIntakeRequest) string {
	var record any = req
	if file := req.handoff; file != nil {
		// The verified content digest in Origin binds the exact bytes without
		// serializing the attachment a second time.
		record = []any{req, file.Origin, file.Destination}
	}
	if p := req.continuation; p != nil {
		record = []any{req, p.Note, p.Snapshot.Files.Digest()}
	}
	if project := req.project; project != nil {
		record = []any{req, project.Origin, project.Destination}
		if project.Context != nil {
			record = []any{record, project.Context}
		}
	}
	data, _ := json.Marshal(record)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Browser request IDs are selected by untrusted clients. Scope both the
// on-disk receipt and its lock without changing the public idempotency key.
func intakeStorageKey(owner, key string) string {
	if owner == "" {
		return key
	}
	hash := sha256.Sum256([]byte(owner + ":" + key))
	return hex.EncodeToString(hash[:])
}

func (c serviceControl) intakePath(key string) string {
	return filepath.Join(c.state, "threads3", "sessions", "service", "intake-receipts", key+".json")
}

func (c serviceControl) intakeReceipt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"request_id"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 256) {
		return
	}
	if !validRevisionKey(req.Key, "intake") {
		writeServiceError(w, 400, errors.New("invalid intake request key"))
		return
	}
	if !c.readIntake(w, r, req.Key, "") {
		writeServiceFieldError(w, 404, "request_id", "not_recorded", "intake not recorded yet")
	}
}

func (c serviceControl) existingIntake(w http.ResponseWriter, r *http.Request, req serviceIntakeRequest) bool {
	return c.readIntake(w, r, req.RequestID, intakeDigest(req))
}

func (c serviceControl) readIntake(w http.ResponseWriter, r *http.Request, key, digest string) bool {
	me, ok := team.Actor(r.Context())
	if c.team != nil && !ok {
		writeServiceError(w, 403, errors.New("team identity required"))
		return true
	}
	raw, err := os.ReadFile(c.intakePath(intakeStorageKey(teamReceiptOwner(r, me), key)))
	if os.IsNotExist(err) {
		return false
	}
	var entry intakeReservation
	if err != nil || json.Unmarshal(raw, &entry) != nil || entry.Task == "" {
		writeServiceError(w, 500, errors.New("cannot verify intake reservation"))
		return true
	}
	if digest != "" && digest != entry.Digest {
		writeServiceFieldError(w, 409, "request_id", "intake_conflict", "request key already used with different inputs")
		return true
	}
	if entry.Failed {
		writeServiceFieldError(w, 409, "request_id", "intake_failed", "task preparation failed before admission")
		return true
	}
	row, err := c.service.RevisionReceipt(r.Context(), entry.Task, key)
	if errors.Is(err, t3.ErrServiceOperatorMessageNotFound) {
		stage := "preparing"
		if time.Since(entry.Created) > intakeTimeout(entry.Cloning)+time.Minute {
			stage = "unknown"
		}
		writeServiceJSON(w, 202, map[string]string{"status": stage, "request_id": key})
		return true
	}
	if err != nil {
		writeServiceError(w, 500, errors.New("cannot verify opening message"))
		return true
	}
	response := serviceIntakeResponse{
		TaskID: row.Task, Agent: row.Task, Thread: row.Thread, RunID: row.RunID, Status: row.State,
		OperatorMessageID: row.ID, OperatorMessageState: row.State, OperatorMessageError: row.Error,
	}
	if item, err := workspace.Open(r.Context(), c.state, row.Task); err == nil {
		response.Model = item.Model
		response.ApprovalMode = item.ApprovalMode
		response.Workspace = item.Path
	}
	writeServiceJSON(w, http.StatusOK, response)
	return true
}

// Keep the lock only for the check-and-reserve step (including across service
// processes). A retransmission never starts a second checkout or prompt.
func (c serviceControl) reserveIntake(w http.ResponseWriter, r *http.Request, req serviceIntakeRequest, task string) bool {
	key := intakeStorageKey(req.teamOwner, req.RequestID)
	unlock, err := workspace.LockProvisioningCache(r.Context(), c.state, "intake"+key)
	if err != nil {
		if workspace.LockInUse(err) {
			writeServiceJSON(w, 202, map[string]string{"status": "preparing", "request_id": req.RequestID})
			return false
		}
		writeServiceError(w, 500, errors.New("cannot lock intake"))
		return false
	}
	defer func() { _ = unlock() }()
	if c.existingIntake(w, r, req) {
		return false
	}
	if c.team != nil {
		me, ok := team.Actor(r.Context())
		ids := make([]string, 0, len(req.Uploads))
		for _, file := range req.Uploads {
			ids = append(ids, file.ID)
		}
		if !ok || teamReceiptOwner(r, me) != req.teamOwner || c.team.Reserve(r.Context(), me, task, ids) != nil {
			writeServiceFieldError(w, 403, "file", "team_admission_denied", "verify your account and upload attachments again")
			return false
		}
	}
	path := c.intakePath(key)
	entry := intakeReservation{Task: task, Created: time.Now().UTC(), Digest: intakeDigest(req), Cloning: req.CloneURL != ""}
	data, _ := json.Marshal(entry)
	if os.MkdirAll(filepath.Dir(path), 0700) != nil || workspace.WriteFileAtomic(path, data) != nil {
		writeServiceError(w, 500, errors.New("cannot reserve intake"))
		return false
	}
	return true
}

func (c serviceControl) failIntake(req serviceIntakeRequest, task string) {
	data, _ := json.Marshal(intakeReservation{Task: task, Created: time.Now().UTC(), Digest: intakeDigest(req), Failed: true})
	// If recording failure fails, keep the reservation uncertain. Never advise
	// resubmission based on an unavailable or unverified record.
	_ = workspace.WriteFileAtomic(c.intakePath(intakeStorageKey(req.teamOwner, req.RequestID)), data)
}

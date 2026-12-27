package main

// The local controller owns the checkout and both review decisions. The
// paired API can only receive a fresh snapshot or export a saved change set
// to its original sender. It cannot name, read or write a local checkout.
import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/threads3/coder/internal/agentlink"
	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

const (
	projectPrefix    = "/coder/v1/git-handoffs/"
	projectReceive   = projectPrefix + "receive"
	projectRead      = projectPrefix + "read"
	projectWireLimit = 112 << 20 // 64 MiB base64 plus the bounded manifest.
)

var (
	errProjectBusy    = errors.New("project is not at a completed, idle turn")
	errProjectMissing = errors.New("this device has no matching project record")
	errProjectUnknown = errors.New("verify the local working tree before trying again")
)

type projectProof struct {
	Key     string `json:"key"`
	Expires int64  `json:"expires"`
	Ticket  string `json:"ticket"`
}

func (p projectProof) sign(secret []byte, scope ...any) string {
	mac := hmac.New(sha256.New, secret)
	body, err := json.Marshal([]any{p.Key, p.Expires, scope})
	if err != nil {
		return ""
	}
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func (p projectProof) valid(secret []byte, scope ...any) bool {
	return validRevisionKey(p.Key, "git") && time.Now().Unix() < p.Expires && handoffID(p.Ticket) && hmac.Equal([]byte(p.Ticket), []byte(p.sign(secret, scope...)))
}

func newProjectKey() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (c serviceControl) installProjectHandoff(register func(string, http.HandlerFunc)) {
	secret := make([]byte, 32)
	rand.Read(secret)
	for _, route := range []string{"prepare", "send", "review", "merge", "patch", "resume-preview", "resume"} {
		register("POST "+projectPrefix+route, func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
			defer cancel()
			r = r.WithContext(ctx)
			if route == "prepare" || route == "send" {
				c.projectSend(w, r, secret, route == "send")
			} else if route == "resume-preview" || route == "resume" {
				c.projectResume(w, r, secret, route == "resume")
			} else {
				c.projectReturn(w, r, secret, route)
			}
		})
	}
	register("POST "+projectReceive, c.receiveProject)
	register("POST "+projectRead, c.exportProject)
}

func projectError(w http.ResponseWriter, err error) {
	code := "git_changed"
	switch {
	case errors.Is(err, gitproject.ErrRepo):
		code = "git_repo"
	case errors.Is(err, gitproject.ErrLimit):
		code = "git_limit"
	case errors.Is(err, gitproject.ErrPath):
		code = "git_path"
	case errors.Is(err, gitproject.ErrConflict):
		code = "git_conflict"
	case errors.Is(err, errProjectBusy), workspace.LockInUse(err):
		code = "git_busy"
	case errors.Is(err, errProjectMissing):
		code = "git_origin"
	case errors.Is(err, errProjectUnknown):
		code = "git_verify"
	case errors.Is(err, agentlink.ErrUnknown), errors.Is(err, agentlink.ErrMismatch), errors.Is(err, agentlink.ErrDenied), errors.Is(err, agentlink.ErrUnavailable):
		writeLinkError(w, err)
		return
	}
	writeServiceFieldError(w, 409, "repo", code, "cannot verify the selected project or revision")
}

// Source is either a local Git root or a completed turn of a local Git
// task, never a path on the other machine.
type projectSelection struct {
	Repo        string   `json:"repo,omitempty"`
	Task        string   `json:"task_id,omitempty"`
	Turn        string   `json:"turn,omitempty"`
	Extra       []string `json:"untracked,omitempty"`
	Destination string   `json:"destination_id"`
	Model       string   `json:"model"`
	WithContext bool     `json:"with_context,omitempty"`
}

type projectRequest struct {
	projectSelection
	Omit   []string     `json:"omit,omitempty"`
	Prompt string       `json:"prompt,omitempty"`
	Proof  projectProof `json:"proof,omitempty"`
}

type projectManifest struct {
	Context   *projectContext    `json:"context,omitempty"`
	Proof     projectProof       `json:"proof"`
	Root      string             `json:"root"`
	Head      string             `json:"head"`
	Branch    string             `json:"branch"`
	Digest    string             `json:"sha256"`
	Count     int                `json:"count"`
	Size      int                `json:"size"`
	Omitted   int                `json:"omitted"`
	Changes   []gitproject.Entry `json:"changes"`
	Files     []string           `json:"files"`
	Untracked []string           `json:"untracked"`
}

// savedProject holds the execution lock across the queue, durable effect,
// process and checkpoint checks. Never transfer an early or unsaved result.
func (c serviceControl) savedProject(ctx context.Context, id, turn string, read func(workspace.Workspace, string, time.Time) error) error {
	if !handoffRef(id, turn) {
		return errProjectBusy
	}
	unlock, err := workspace.Lock(ctx, c.state, id)
	if err != nil {
		return errProjectBusy
	}
	defer func() { _ = unlock() }()
	item, err := workspace.Open(ctx, c.state, id)
	if err != nil || item.EmptyWorkspace || item.InPlace {
		return errProjectBusy
	}
	assignment, has, err := c.taskAssignment(ctx, id)
	if err != nil {
		return errProjectBusy
	}
	migration, err := c.taskMigration(ctx, id)
	if err != nil || branchControlBlock(item, assignment, has, migration, c.service.ExecutionPlacement()) != nil {
		return errProjectBusy
	}
	cfg, err := taskConfig(c.state, item)
	if err != nil || c.service.CheckProjectIdle(ctx, cfg, item.Thread) != nil {
		return errProjectBusy
	}
	messages, err := c.service.OperatorMessagesForTask(ctx, id)
	if err != nil {
		return errProjectBusy
	}
	for _, m := range messages {
		switch m.State {
		case t3.ServiceOperatorMessageAdmitted, t3.ServiceOperatorMessageFailed, t3.ServiceOperatorMessageCancelled:
		default:
			return errProjectBusy
		}
	}
	runs, err := c.service.RunsForAgent(ctx, id)
	if err != nil {
		return errProjectBusy
	}
	latest := c.service.LatestRunID(ctx, item.Thread)
	for _, run := range runs {
		switch run.Status {
		case "done":
		case "cancelled", "failed", "paused", "outcome_unknown":
			if run.ID == latest {
				return errProjectBusy
			}
		default:
			return errProjectBusy
		}
	}
	snapshots, err := c.service.TurnSnapshotsForTask(ctx, id, 1)
	if err != nil || len(snapshots) != 1 || snapshots[0].BoundaryEntry != turn {
		return errProjectBusy
	}
	ref, saved, err := c.fileSnapshot(ctx, item, turn)
	if err != nil {
		return errProjectBusy
	}
	return read(item, ref, saved)
}

func outsideState(state, root string) bool {
	canonical, err := workspace.CanonicalStateDir(state)
	if err != nil {
		return false
	}
	for _, pair := range [][2]string{{canonical, root}, {root, canonical}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err != nil || filepath.IsLocal(rel) {
			return false
		}
	}
	return true
}

func (c serviceControl) captureProject(ctx context.Context, s projectSelection, note *projectContext) (gitproject.Capture, string, error) {
	var snapshot gitproject.Capture
	var base string
	if s.Task == "" {
		if s.Turn != "" || strings.TrimSpace(s.Repo) == "" {
			return snapshot, "", gitproject.ErrRepo
		}
		co, err := gitproject.Inspect(ctx, s.Repo)
		if err != nil {
			return snapshot, "", err
		}
		if !outsideState(c.state, co.Root) {
			return snapshot, "", gitproject.ErrRepo
		}
		snapshot, err = gitproject.Working(ctx, co, s.Extra, t3.AutomaticFileRead(co.Root, c.launch.Policy))
		return snapshot, co.Head, err
	}
	if s.Repo != "" || len(s.Extra) != 0 {
		return snapshot, "", gitproject.ErrRepo
	}
	err := c.savedProject(ctx, s.Task, s.Turn, func(item workspace.Workspace, ref string, _ time.Time) error {
		if item.ProjectOrigin != nil || !outsideState(c.state, item.Repository) {
			return gitproject.ErrRepo
		}
		co, err := gitproject.Inspect(ctx, item.Repository)
		if err != nil {
			return err
		}
		taskRead, localRead := t3.AutomaticFileRead(item.Path, item.Policy), t3.AutomaticFileRead(co.Root, c.launch.Policy)
		allow := func(n string) bool { return taskRead(n) && localRead(n) }
		base = item.Base
		var tree string
		if sync := item.ProjectSync; sync != nil {
			if sync.Branch != co.Branch || sync.Tree == "" {
				return gitproject.ErrChanged
			}
			base, tree = sync.Head, sync.Tree
		}
		snapshot, err = gitproject.Saved(ctx, co, item.Path, base, tree, ref, allow)
		if err != nil {
			return err
		}
		if item.ProjectSync != nil && item.ProjectSync.Digest != snapshot.Base.Digest() {
			return gitproject.ErrChanged
		}
		if err = gitproject.CheckFiles(ctx, item.Path, snapshot.Files, allow); err != nil {
			return err
		}
		if s.WithContext {
			*note, err = c.handoffContext(ctx, item, s.Turn)
		}
		return err
	})
	return snapshot, base, err
}

func (c serviceControl) projectSend(w http.ResponseWriter, r *http.Request, secret []byte, send bool) {
	var req projectRequest
	if !decodeServiceJSONLimit(w, r, &req, 4<<20) {
		return
	}
	ctx := r.Context()
	id, err := c.links.LocalID(ctx)
	if err != nil || !handoffID(id) || !handoffID(req.Destination) || id == req.Destination {
		writeLinkError(w, agentlink.ErrMismatch)
		return
	}
	if strings.TrimSpace(req.Model) == "" || len(req.Model) > 512 || send && (strings.TrimSpace(req.Prompt) == "" || t3.ValidateServiceOperatorPrompt(req.Prompt) != nil) {
		writeServiceFieldError(w, 400, "prompt", "git_input", "check the model and instructions")
		return
	}
	var note projectContext
	capture, base, err := c.captureProject(ctx, req.projectSelection, &note)
	if err != nil {
		projectError(w, err)
		return
	}
	if len(capture.Files) == 0 {
		projectError(w, gitproject.ErrRepo)
		return
	}
	co := capture.Checkout
	delta := gitproject.Diff(capture.Base, capture.Files)
	digest := capture.Files.Digest()
	scope := []any{"send", id, req.projectSelection, co, base, capture.BaseTree, capture.Base.Digest(), capture.Index, digest}
	var selected *projectContext
	if req.WithContext {
		note.files(capture.Base, delta)
		scope = append(scope, note)
		selected, err = note.selectSections(req.Omit)
		if err != nil || !selected.valid() {
			projectError(w, gitproject.ErrChanged)
			return
		}
	}
	if !send {
		proof := projectProof{Key: newProjectKey(), Expires: time.Now().Add(10 * time.Minute).Unix()}
		proof.Ticket = proof.sign(secret, scope...)
		plan := projectManifest{Context: selected, Proof: proof, Root: co.Root, Head: base, Branch: co.Branch, Digest: digest, Count: len(capture.Files), Size: capture.Files.Size(),
			Omitted: capture.Omitted, Untracked: capture.Untracked, Files: capture.Files.Names()}
		for _, name := range delta.Names() {
			plan.Changes = append(plan.Changes, gitproject.Describe(name, capture.Base[name], delta[name]))
		}
		writeServiceJSON(w, 200, plan)
		return
	}
	if !req.Proof.valid(secret, scope...) {
		projectError(w, gitproject.ErrChanged)
		return
	}
	origin := workspace.ProjectOrigin{Key: req.Proof.Key, Service: id, Digest: digest, Task: req.Task, Turn: req.Turn}
	delivery := projectDelivery{Context: selected, Origin: origin, Destination: req.Destination, Model: req.Model, Prompt: req.Prompt, Files: capture.Files}
	// Reserve the local return address BEFORE network I/O. If the connection
	// drops after admission, the normal intake receipt still finds this task.
	record := projectRecord{Origin: origin, Destination: req.Destination, Checkout: co, Base: base, BaseTree: capture.BaseTree, BaseDigest: capture.Base.Digest(), BaseNames: capture.Base.Names(),
		Start: delta, Submission: projectHash(req.Model, req.Prompt)}
	if selected != nil {
		data, _ := json.Marshal(selected)
		record.Submission = projectHash(req.Model, req.Prompt, string(data))
	}
	if err = c.reserveProject(ctx, record); err != nil {
		projectError(w, err)
		return
	}
	status, raw, err := c.pairedPost(ctx, req.Destination, projectReceive, delivery, projectWireLimit, 128<<10)
	if err != nil {
		projectError(w, err)
		return
	}
	switch status {
	case 200, 201:
		var result serviceIntakeResponse
		if json.Unmarshal(raw, &result) == nil && handoffRef(result.TaskID, result.OperatorMessageID) {
			writeServiceJSON(w, status, serviceIntakeResponse{TaskID: result.TaskID, OperatorMessageID: result.OperatorMessageID, Status: result.Status})
			return
		}
	case 202:
		writeServiceJSON(w, 202, map[string]string{"status": "preparing"})
		return
	case 400, 409:
		var field struct{ Code string }
		_ = json.Unmarshal(raw, &field)
		switch field.Code {
		case "agent_intake_paused", "intake_conflict", "intake_failed", "model_configuration", "git_seed_failed", "handoff_model_changed", "git_input":
			writeServiceFieldError(w, status, "repo", field.Code, "the host could not accept the project")
			return
		}
	}
	writeServiceFieldError(w, 502, "repo", "git_unknown", "check the destination receipt before retrying")
}

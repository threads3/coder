package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// Continuation is a separate local decision, made after integration. Neither
// an incoming message nor a merge can start a model run. No peer connection
// is needed to read the receipt or resume from it.
type projectResumeRequest struct {
	projectResultRequest
	Destination string       `json:"destination_id"`
	Separate    bool         `json:"separate,omitempty"`
	Prompt      string       `json:"prompt,omitempty"`
	Proof       projectProof `json:"proof,omitempty"`
	Omit        []string     `json:"omit,omitempty"`
}

type projectResumePreview struct {
	Proof    projectProof       `json:"proof"`
	Target   string             `json:"target,omitempty"`
	Model    string             `json:"model"`
	Approval string             `json:"approval_mode"`
	Root     string             `json:"root"`
	Branch   string             `json:"branch"`
	Head     string             `json:"head"`
	Count    int                `json:"count"`
	Changes  []gitproject.Entry `json:"changes,omitempty"`
	Diff     string             `json:"diff,omitempty"`
	Note     projectNote        `json:"note"`
}

// Only c.projectResume constructs this input. An ordinary intake cannot
// request WIP from arbitrary files or impersonate a project handoff.
type projectContinuation struct {
	Note     *projectNote
	Snapshot gitproject.Capture
}

type projectAttempt struct {
	Key        string
	Target     string
	After      string
	Submission string
}

func (c serviceControl) resumeReceipt(w http.ResponseWriter, r *http.Request, a *projectAttempt) bool {
	if a == nil {
		return false
	}
	if a.Target == "" {
		return c.readIntake(w, r, a.Key, "")
	}
	row, err := c.service.RevisionReceipt(r.Context(), a.Target, a.Key)
	if errors.Is(err, t3.ErrServiceOperatorMessageNotFound) {
		return false
	}
	if err != nil {
		projectError(w, errProjectUnknown)
		return true
	}
	writeServiceJSON(w, 200, serviceIntakeResponse{TaskID: row.Task, Thread: row.Thread, OperatorMessageID: row.ID, Status: row.State})
	return true
}

// This route only operates on the local sender's durable receipt. The target
// task, branch, model, worktree and context are never taken from the browser.
func (c serviceControl) projectResume(w http.ResponseWriter, r *http.Request, secret []byte, send bool) {
	var req projectResumeRequest
	if !decodeServiceJSONLimit(w, r, &req, 1<<20) {
		return
	}
	ctx := r.Context()
	id, err := c.links.LocalID(ctx)
	if err != nil || !handoffID(id) || !validRevisionKey(req.Key, "git") || !handoffRef(req.Task, req.Turn) || r.Context().Value(pairedDeviceKey{}) == true {
		projectError(w, errProjectMissing)
		return
	}
	release, err := workspace.LockProvisioningCache(ctx, c.state, "git"+req.Key)
	if err != nil {
		projectError(w, errProjectBusy)
		return
	}
	defer func() { _ = release() }()
	record, err := c.loadProject(req.Key)
	last := record.Last
	if err != nil || record.Origin.Service != id || record.Destination != req.Destination || last == nil || last.Context == nil || last.Task != req.Task || last.Turn != req.Turn || record.Pending != nil || !outsideState(c.state, record.Checkout.Root) {
		projectError(w, errProjectMissing)
		return
	}
	// A failed reservation is proof that admission was never attempted.
	// Only a new, read-only preview may clear it. Unknown results and
	// missing receipts retain their key so retries cannot duplicate work.
	if a := last.Resume; !send && a != nil && a.Target == "" {
		var entry intakeReservation
		data, readErr := os.ReadFile(c.intakePath(a.Key))
		if readErr == nil && json.Unmarshal(data, &entry) == nil && entry.Failed && entry.Task != "" {
			last.Resume = nil
			if err := c.storeProject(record); err != nil {
				projectError(w, errProjectUnknown)
				return
			}
		}
	}
	if c.resumeReceipt(w, r, last.Resume) {
		return
	}
	target := record.Origin.Task
	if req.Separate {
		target = ""
	}
	if last.Resume != nil && last.Resume.Target != target {
		projectError(w, errProjectUnknown)
		return
	}
	lock, err := workspace.LockProvisioningCache(ctx, c.state, "merge"+projectHash(record.Checkout.Root))
	if err != nil {
		projectError(w, errProjectBusy)
		return
	}
	defer func() { _ = lock() }()
	co, err := gitproject.Current(ctx, record.Checkout)
	if err != nil {
		projectError(w, err)
		return
	}
	// A selected untracked file can still be untracked after multiple
	// cloud turns. Preserve it and returned additions, never discover
	// unrelated untracked files for the local model.
	paths := map[string]bool{}
	if record.BaseTree != "" {
		// A file accepted in a previous round can still be untracked and
		// unchanged since that sync. It does not appear in this round's diff.
		for _, name := range record.BaseNames {
			paths[name] = true
		}
	}
	for name, f := range record.Start {
		paths[name] = f != nil
	}
	for name, f := range last.Delta {
		if f != nil {
			paths[name] = true
		}
	}
	snapshot, err := gitproject.Continuing(ctx, co, paths, t3.AutomaticFileRead(co.Root, c.launch.Policy))
	if err != nil {
		projectError(w, err)
		return
	}
	note := projectNote{From: "cloud", Context: *last.Context, Kept: last.Kept, Combined: last.Combined}
	preview := projectResumePreview{Root: co.Root, Branch: co.Branch, Head: co.Head, Count: len(snapshot.Files), Note: note, Target: target}
	var plan gitproject.Plan
	var brief t3.TaskBrief
	finish := func(item workspace.Workspace) error {
		scope := []any{"resume", id, req.projectResultRequest, record.Destination, record.Origin, last.Digest, note, co, snapshot.Index, snapshot.Files.Digest(), target, item.Thread, preview.Model, preview.Approval, brief, plan.Checkout, plan.Index, plan.Before.Digest(), plan.After.Digest()}
		if !send {
			preview.Proof = projectProof{Key: req.Key, Expires: time.Now().Add(10 * time.Minute).Unix()}
			preview.Proof.Ticket = preview.Proof.sign(secret, scope...)
			writeServiceJSON(w, 200, preview)
			return nil
		}
		if req.Proof.Key != req.Key || !req.Proof.valid(secret, scope...) {
			return gitproject.ErrChanged
		}
		selected, err := note.Context.selectSections(req.Omit)
		if err != nil {
			return err
		}
		prompt := t3.ProjectOnlyPreamble + req.Prompt
		var attached *projectNote
		if selected != nil {
			note.Context = *selected
			attached = &note
			prompt = projectPrompt(note, req.Prompt)
		}
		if strings.TrimSpace(req.Prompt) == "" || t3.ValidateServiceOperatorPrompt(prompt) != nil {
			writeServiceFieldError(w, 400, "prompt", "git_input", "check the continuation request")
			return nil
		}
		if !c.beginDetachedWork() {
			return errProjectBusy
		}
		defer c.endDetachedWork()
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		key := newProjectKey()
		if last.Resume != nil {
			key = last.Resume.Key
		}
		a := &projectAttempt{Key: key, Target: target, After: snapshot.Files.Digest(), Submission: projectHash(prompt, preview.Model, preview.Approval)}
		if last.Resume != nil && *last.Resume != *a {
			return gitproject.ErrChanged
		}
		previous := last.Resume
		last.Resume = a
		if err = c.storeProject(record); err != nil {
			return err
		}
		if target == "" {
			c.acceptIntake(w, r.WithContext(work), serviceIntakeRequest{RequestID: key, Repo: co.Root, BaseCommit: co.Head, Prompt: req.Prompt, Model: preview.Model, ApprovalMode: "ask", continuation: &projectContinuation{Note: attached, Snapshot: snapshot}})
			return nil
		}
		// The execution lock stays held through durable admission. If the tab
		// disappears, an identical request reads the existing operator row.
		if len(plan.Entries) != 0 {
			if err = plan.Apply(work); err != nil {
				// ErrChanged is guaranteed to precede a write. Never pin a
				// failed preflight to a stale local snapshot or prompt.
				if previous == nil && (errors.Is(err, gitproject.ErrChanged) || errors.Is(err, gitproject.ErrPath)) {
					last.Resume = nil
					if c.storeProject(record) == nil {
						return err
					}
				}
				return errProjectUnknown
			}
		}
		checkpoint, err := t3.CreateCheckpoint(work, item.Path)
		if err != nil {
			return errProjectUnknown
		}
		sync, err := projectSyncPoint(work, item, checkpoint, snapshot)
		if err != nil {
			return errProjectUnknown
		}
		if _, err = workspace.Update(work, c.state, target, func(current *workspace.Workspace) error {
			if current.Thread != item.Thread || current.Path != item.Path || current.Model != item.Model || current.ApprovalMode != item.ApprovalMode {
				return gitproject.ErrChanged
			}
			current.ProjectSync = sync
			return nil
		}); err != nil {
			return errProjectUnknown
		}
		message, err := c.service.QueueCheckedRevision(work, target, item.Thread, prompt, req.Prompt, t3.ServiceOperatorMessageKindInput, key, &brief.Revision)
		if err != nil {
			return errProjectUnknown
		}
		writeServiceJSON(w, 202, serviceIntakeResponse{TaskID: target, Thread: item.Thread, OperatorMessageID: message.ID, Status: message.State})
		return nil
	}
	if target == "" {
		preview.Approval = "ask"
		spec, err := c.modelForNewTask("")
		if err == nil {
			preview.Model, err = t3.ResolveModelWithConfig(filepath.Join(c.state, "threads3"), spec)
		}
		// Like ordinary local intake, this may be serviced by a separate
		// local worker process when the HTTP server has no inline workers.
		if err != nil {
			writeServiceFieldError(w, 409, "model", "model_configuration", "configure a local model first")
			return
		}
		delta := gitproject.Diff(snapshot.Base, snapshot.Files)
		for _, name := range delta.Names() {
			preview.Changes = append(preview.Changes, gitproject.Describe(name, snapshot.Base[name], delta[name]))
		}
		if err = finish(workspace.Workspace{}); err != nil {
			projectError(w, err)
		}
		return
	}
	entered := false
	err = c.savedProject(ctx, target, record.Origin.Turn, func(item workspace.Workspace, ref string, _ time.Time) error {
		if item.ProjectOrigin != nil || item.Repository != co.Root {
			return gitproject.ErrChanged
		}
		base, tree := item.Base, ""
		if point := item.ProjectSync; point != nil {
			base, tree = point.Head, point.Tree
		}
		if base != record.Base || tree != record.BaseTree {
			// A previous attempt may have durably saved its sync point
			// before the operator message was committed.
			if last.Resume == nil || item.ProjectSync == nil || item.ProjectSync.Digest != last.Resume.After {
				return gitproject.ErrChanged
			}
		}
		if err := c.service.ValidatePromptAdmission(ctx, target); err != nil {
			return errProjectBusy
		}
		preview.Model, preview.Approval = item.Model, t3.CanonicalApprovalMode(item.ApprovalMode)
		brief, err = c.service.TaskBrief(ctx, item.ID, item.Thread)
		if err != nil {
			return err
		}
		if brief.Text != "" {
			local := note.Context.excerpt(brief.Text, 2000, item.Path, item.Repository, c.state)
			if local != note.Context.Brief {
				note.Context.LocalBrief = local
			}
			preview.Note = note
		}
		access := t3.AutomaticFileRead(item.Path, item.Policy)
		saved, _, err := gitproject.ReadTree(ctx, item.Path, ref, access)
		if err != nil || saved.Digest() != record.Origin.Digest {
			return gitproject.ErrChanged
		}
		// A later local reply or manual worktree edit must never be reset to
		// the sent snapshot. After an interrupted apply, also recognize the
		// exact approved after-image and do not apply it a second time.
		if err = gitproject.CheckFiles(ctx, item.Path, saved, access); err != nil {
			if last.Resume == nil || last.Resume.After != snapshot.Files.Digest() || gitproject.CheckFiles(ctx, item.Path, snapshot.Files, access) != nil {
				return gitproject.ErrChanged
			}
			saved = snapshot.Files
		}
		plan, err = continuationPlan(ctx, item, saved, snapshot.Files)
		if err != nil || plan.Truncated {
			return gitproject.ErrChanged
		}
		preview.Changes = plan.Entries
		preview.Diff = plan.Preview
		entered = true
		return finish(item)
	})
	if err != nil {
		if !entered {
			writeServiceFieldError(w, 409, "task", "git_source_changed", "the original workspace cannot be safely updated")
			return
		}
		projectError(w, err)
	}
}

// Keep the local, combined working tree as the next three-way base. The
// original task creation commit (and the operator's Git index) stay intact.
// A checkpoint can have a per-worktree ref, so persist only its immutable
// tree ID, validated against the reviewed file set, never a peer-supplied ref.
func projectSyncPoint(ctx context.Context, item workspace.Workspace, checkpoint string, snapshot gitproject.Capture) (*workspace.ProjectSync, error) {
	ref, _, _, err := t3.CheckpointRefs(checkpoint)
	if err != nil {
		return nil, err
	}
	tree, err := gitproject.CheckpointTree(ctx, item.Path, ref)
	if err != nil {
		return nil, err
	}
	files, _, err := gitproject.ReadTree(ctx, item.Path, tree, t3.AutomaticFileRead(item.Path, item.Policy))
	if err != nil || files.Digest() != snapshot.Files.Digest() {
		return nil, gitproject.ErrChanged
	}
	return &workspace.ProjectSync{Branch: snapshot.Checkout.Branch, Head: snapshot.Checkout.Head, Tree: tree, Digest: files.Digest()}, nil
}

func continuationPlan(ctx context.Context, item workspace.Workspace, before, desired gitproject.Tree) (gitproject.Plan, error) {
	co, err := gitproject.Inspect(ctx, item.Path)
	if err != nil {
		return gitproject.Plan{}, err
	}
	plan, err := gitproject.Review(ctx, co, before, desired, t3.ProjectFileAccess(item.Path, item.Policy))
	if err != nil || plan.Conflicts != 0 {
		return gitproject.Plan{}, gitproject.ErrChanged
	}
	return plan, nil
}

func (c serviceControl) discardContinuation(ctx context.Context, item workspace.Workspace) {
	dir, err := workspace.TaskDir(c.state, item.ID)
	if err != nil || item.InPlace || item.Path != filepath.Join(dir, "worktree") || item.Path == item.Repository {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if workspace.RemoveWorktreeRegistration(cleanup, item.Repository, item.Path) == nil {
		_ = os.RemoveAll(dir)
	}
}

func (p *projectContinuation) install(ctx context.Context, item workspace.Workspace, policy json.RawMessage) error {
	item.Policy = policy
	read := t3.AutomaticFileRead(item.Path, policy)
	base, _, err := gitproject.ReadTree(ctx, item.Path, item.Base, read)
	if err != nil || base.Digest() != p.Snapshot.Base.Digest() {
		return gitproject.ErrChanged
	}
	plan, err := continuationPlan(ctx, item, base, p.Snapshot.Files)
	if err != nil {
		return err
	}
	if len(plan.Entries) > 0 {
		if err = plan.Apply(ctx); err != nil {
			return err
		}
	}
	return gitproject.CheckFiles(ctx, item.Path, p.Snapshot.Files, read)
}

// A small local pointer lets the operator reopen the latest return from
// the source conversation (or home for an editor project), even offline.
// Never inflate a stored project to paint the sidebar or poll task detail.
type projectReminder struct {
	Key         string          `json:"key"`
	Task        string          `json:"task_id"`
	Turn        string          `json:"turn"`
	Destination string          `json:"destination_id"`
	Project     string          `json:"project"`
	Attempt     *projectAttempt `json:"attempt,omitempty"`
}

func (c serviceControl) reminderPath(task string) string {
	return filepath.Join(c.state, "threads3", "sessions", "service", "git-handoffs", "return-"+projectHash(task)+".json")
}

func (c serviceControl) rememberProject(r projectRecord) {
	if r.Last == nil || r.Last.Context == nil || r.Pending != nil {
		return
	}
	value := projectReminder{Key: r.Origin.Key, Task: r.Last.Task, Turn: r.Last.Turn, Destination: r.Destination, Project: filepath.Base(r.Checkout.Root), Attempt: r.Last.Resume}
	// This affordance is best effort. The authoritative receipt remains
	// available by opening the corresponding result in the cloud session.
	if data, err := json.Marshal(value); err == nil {
		_ = workspace.WriteFileAtomic(c.reminderPath(r.Origin.Task), data)
	}
}

func (c serviceControl) projectReminder(r *http.Request, task string) *projectReminder {
	if r.Context().Value(pairedDeviceKey{}) == true {
		return nil
	}
	path := c.reminderPath(task)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return nil
	}
	raw, err := os.ReadFile(path)
	var ref projectReminder
	if err != nil || json.Unmarshal(raw, &ref) != nil || !validRevisionKey(ref.Key, "git") || !handoffRef(ref.Task, ref.Turn) || !handoffID(ref.Destination) {
		return nil
	}
	if a := ref.Attempt; a != nil {
		if !validRevisionKey(a.Key, "resume") {
			return nil
		}
		target := a.Target
		if target == "" {
			var entry intakeReservation
			data, err := os.ReadFile(c.intakePath(a.Key))
			if err == nil && json.Unmarshal(data, &entry) == nil {
				target = entry.Task
			}
		}
		if target != "" {
			if _, err := c.service.RevisionReceipt(r.Context(), target, a.Key); err == nil {
				return nil
			}
		}
		ref.Attempt = nil
	}
	return &ref
}

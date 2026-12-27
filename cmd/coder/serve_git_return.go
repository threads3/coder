package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

type projectReturnRequest struct {
	projectResultRequest
	Destination string            `json:"destination_id"`
	Proof       projectProof      `json:"proof,omitempty"`
	Choices     map[string]string `json:"choices,omitempty"`
}

type projectReview struct {
	Context   *projectContext    `json:"context,omitempty"`
	Proof     projectProof       `json:"proof"`
	Root      string             `json:"root"`
	Branch    string             `json:"branch"`
	Head      string             `json:"head"`
	FromTask  bool               `json:"from_task"`
	Saved     time.Time          `json:"saved_at"`
	Entries   []gitproject.Entry `json:"changes"`
	Conflicts int                `json:"conflicts"`
	Kept      []string           `json:"kept"`
	Preview   string             `json:"diff"`
	Truncated bool               `json:"truncated"`
}

func (c serviceControl) fetchProject(ctx context.Context, record projectRecord, req projectResultRequest) (projectResult, error) {
	var result projectResult
	status, data, err := c.pairedPost(ctx, record.Destination, projectRead, req, 4096, projectWireLimit)
	if err != nil {
		return result, err
	}
	if status != 200 {
		var field struct{ Code string }
		_ = json.Unmarshal(data, &field)
		switch field.Code {
		case "git_busy":
			return result, errProjectBusy
		case "git_limit":
			return result, gitproject.ErrLimit
		case "git_path":
			return result, gitproject.ErrPath
		case "git_origin":
			return result, errProjectMissing
		}
		return result, gitproject.ErrChanged
	}
	if json.Unmarshal(data, &result) != nil || result.Origin != record.Origin || result.Task != req.Task || result.Turn != req.Turn ||
		!handoffID(result.Digest) || result.Saved.IsZero() || !result.Context.validPeer() || (result.Context != nil) != req.WithContext {
		return result, gitproject.ErrChanged
	}
	return result, nil
}

func (c serviceControl) planProject(ctx context.Context, record projectRecord, result projectResult) (gitproject.Plan, error) {
	var empty gitproject.Plan
	root := record.Checkout.Root
	read := t3.AutomaticFileRead(root, c.launch.Policy)
	paths := make(map[string]bool, len(record.BaseNames))
	for _, n := range record.BaseNames {
		paths[n] = true
	}
	ref := record.Base
	if record.BaseTree != "" {
		ref = record.BaseTree
	}
	base, _, err := gitproject.ReadTree(ctx, root, ref, func(n string) bool { return paths[n] && read(n) })
	if err != nil || base.Digest() != record.BaseDigest {
		return empty, gitproject.ErrChanged
	}
	seed, err := base.Overlay(record.Start)
	if err != nil || seed.Digest() != record.Origin.Digest {
		return empty, gitproject.ErrChanged
	}
	incoming, err := seed.Overlay(result.Delta)
	if err != nil {
		return empty, err
	}
	if incoming.Digest() != result.Digest {
		return empty, gitproject.ErrChanged
	}
	// A task's own changes live in its isolated worktree and have not yet
	// reached the local checkout. Direct transfers already include local WIP.
	against := seed
	if record.Origin.Task != "" {
		against = base
	}
	if last := record.Last; last != nil {
		against, err = seed.Overlay(last.Delta)
		if err != nil || against.Digest() != last.Digest {
			return empty, gitproject.ErrChanged
		}
	}
	return gitproject.Review(ctx, record.Checkout, against, incoming, t3.ProjectFileAccess(root, c.launch.Policy))
}

func mergedProject(w http.ResponseWriter, record projectRecord) {
	writeServiceJSON(w, 200, map[string]any{"status": "merged", "root": record.Checkout.Root, "branch": record.Checkout.Branch,
		"context": record.Last.Context, "source_task": record.Origin.Task, "combined": record.Last.Combined,
		"count": record.Last.Count, "kept_count": record.Last.Kept, "merged_at": record.Last.At, "turn": record.Last.Turn, "task_id": record.Last.Task})
}

func (c serviceControl) projectReturn(w http.ResponseWriter, r *http.Request, secret []byte, action string) {
	var req projectReturnRequest
	if !decodeServiceJSONLimit(w, r, &req, 8<<20) {
		return
	}
	ctx := r.Context()
	id, err := c.links.LocalID(ctx)
	if err != nil || !handoffID(id) || !handoffID(req.Destination) || !validRevisionKey(req.Key, "git") || !handoffRef(req.Task, req.Turn) {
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
	if err != nil || record.Origin.Service != id || record.Destination != req.Destination || !outsideState(c.state, record.Checkout.Root) {
		projectError(w, errProjectMissing)
		return
	}
	lock, err := workspace.LockProvisioningCache(ctx, c.state, "merge"+projectHash(record.Checkout.Root))
	if err != nil {
		projectError(w, errProjectBusy)
		return
	}
	defer func() { _ = lock() }()
	if err = c.reconcileProject(ctx, &record); err != nil {
		projectError(w, err)
		return
	}
	if last := record.Last; last != nil {
		if last.Task != req.Task {
			projectError(w, errProjectMissing)
			return
		}
		if last.Turn == req.Turn {
			mergedProject(w, record)
			return
		}
	}
	result, err := c.fetchProject(ctx, record, req.projectResultRequest)
	if err != nil {
		projectError(w, err)
		return
	}
	plan, err := c.planProject(ctx, record, result)
	if err != nil {
		projectError(w, err)
		return
	}
	scope := []any{"merge", id, req.projectResultRequest, req.Destination, plan.Checkout, plan.Index,
		result.Digest, result.Saved, result.Context, plan.Before.Digest(), plan.After.Digest(), plan.Conflicts}
	// Resolving a conflict is a second read-only review. Bind its choices
	// to the first preview, then require a fresh proof for the final write.
	if len(req.Choices) != 0 {
		if action == "review" && (req.Proof.Key != req.Key || !req.Proof.valid(secret, scope...)) {
			projectError(w, gitproject.ErrChanged)
			return
		}
		plan, err = plan.Resolve(ctx, req.Choices)
		if err != nil {
			projectError(w, err)
			return
		}
		scope = append(scope, "resolved", req.Choices, plan.Before.Digest(), plan.After.Digest())
	}
	if action == "review" {
		proof := projectProof{Key: req.Key, Expires: time.Now().Add(10 * time.Minute).Unix()}
		proof.Ticket = proof.sign(secret, scope...)
		writeServiceJSON(w, 200, projectReview{Context: result.Context, Proof: proof, Root: plan.Checkout.Root, Branch: plan.Checkout.Branch, Head: plan.Checkout.Head,
			FromTask: record.Origin.Task != "" && record.Last == nil, Saved: result.Saved, Entries: plan.Entries, Conflicts: plan.Conflicts, Kept: plan.Kept,
			Preview: plan.Preview, Truncated: plan.Truncated})
		return
	}
	if req.Proof.Key != req.Key || !req.Proof.valid(secret, scope...) || (len(plan.Entries) == 0 && len(plan.Kept) == 0 && result.Context == nil) {
		projectError(w, gitproject.ErrChanged)
		return
	}
	if action == "patch" && len(plan.Patch) != 0 {
		writeServiceJSON(w, 200, map[string]string{"patch": base64.StdEncoding.EncodeToString(plan.Patch)})
		return
	}
	if plan.Conflicts != 0 || plan.Truncated {
		projectError(w, gitproject.ErrConflict)
		return
	}
	if action != "merge" || !c.beginDetachedWork() {
		projectError(w, errProjectBusy)
		return
	}
	defer c.endDetachedWork()
	// Persist the intended transition before the first write. Losing the tab
	// does not interrupt git apply. Reopen the same turn to check the receipt.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	next := projectMerge{Task: req.Task, Turn: req.Turn, Digest: result.Digest, Delta: result.Delta, Count: len(plan.Entries), Kept: len(plan.Kept), At: time.Now().UTC()}
	next.Context = result.Context
	for _, e := range plan.Entries {
		if e.Merged {
			next.Combined++
		}
	}
	if len(plan.Entries) == 0 { // Context only, or all conflicts explicitly kept local.
		record.Last = &next
		if err = c.storeProject(record); err != nil {
			projectError(w, err)
			return
		}
		mergedProject(w, record)
		return
	}
	record.Pending = &projectIntent{Checkout: plan.Checkout, Index: plan.Index, Names: plan.Before.Names(), Before: plan.Before.Digest(), After: plan.After.Digest(), Next: next}
	if err = c.storeProject(record); err != nil {
		projectError(w, err)
		return
	}
	applyErr := plan.Apply(ctx)
	if errors.Is(applyErr, gitproject.ErrChanged) || errors.Is(applyErr, gitproject.ErrPath) {
		// A preflight failure cannot have changed any file. Do not lock a
		// later review behind an indeterminate receipt for an unstarted write.
		record.Pending = nil
		if c.storeProject(record) != nil {
			projectError(w, errProjectUnknown)
			return
		}
		projectError(w, applyErr)
		return
	}
	if err = c.reconcileProject(ctx, &record); err != nil {
		projectError(w, err)
		return
	}
	if record.Last != nil && record.Last.Turn == req.Turn {
		mergedProject(w, record)
		return
	}
	projectError(w, gitproject.ErrConflict)
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

type projectDelivery struct {
	Context     *projectContext         `json:"context,omitempty"`
	Origin      workspace.ProjectOrigin `json:"origin"`
	Destination string                  `json:"destination_id"`
	Model       string                  `json:"model"`
	Prompt      string                  `json:"prompt"`
	Files       gitproject.Tree         `json:"files"`
}

func (d *projectDelivery) seed(ctx context.Context, dir string) error {
	return gitproject.Seed(ctx, dir, d.Files)
}

func (d *projectDelivery) verify(ctx context.Context, item workspace.Workspace) error {
	if item.InPlace || item.EmptyWorkspace {
		return gitproject.ErrRepo
	}
	return gitproject.CheckFiles(ctx, item.Path, d.Files, nil)
}

func (c serviceControl) projectPeer(r *http.Request) (sender, receiver string, ok bool) {
	if r.Context().Value(pairedDeviceKey{}) != true || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
		return "", "", false
	}
	sum := sha256.Sum256(r.TLS.PeerCertificates[0].Raw)
	id, err := c.links.LocalID(r.Context())
	return hex.EncodeToString(sum[:]), id, err == nil && handoffID(id)
}

func (c serviceControl) receiveProject(w http.ResponseWriter, r *http.Request) {
	sender, id, ok := c.projectPeer(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	var d projectDelivery
	if !decodeServiceJSONLimit(w, r, &d, projectWireLimit) {
		return
	}
	o := d.Origin
	if !d.Context.validPeer() || c.controlOnly || d.Destination != id || o.Service != sender || !validRevisionKey(o.Key, "git") ||
		((o.Task != "" || o.Turn != "") && !handoffRef(o.Task, o.Turn)) ||
		strings.TrimSpace(d.Prompt) == "" || t3.ValidateServiceOperatorPrompt(d.Prompt) != nil || strings.TrimSpace(d.Model) == "" ||
		len(d.Files) == 0 || d.Files.Validate() != nil || d.Files.Digest() != o.Digest {
		writeServiceFieldError(w, 400, "repo", "git_input", "invalid project delivery")
		return
	}
	c.acceptIntake(w, r, serviceIntakeRequest{RequestID: o.Key, Model: d.Model, ApprovalMode: "ask", Prompt: d.Prompt, project: &d})
}

type projectResultRequest struct {
	WithContext bool   `json:"with_context,omitempty"`
	Key         string `json:"key"`
	Task        string `json:"task_id"`
	Turn        string `json:"turn"`
}

type projectResult struct {
	Context *projectContext         `json:"context,omitempty"`
	Origin  workspace.ProjectOrigin `json:"origin"`
	Task    string                  `json:"task_id"`
	Turn    string                  `json:"turn"`
	Saved   time.Time               `json:"saved_at"`
	Digest  string                  `json:"sha256"`
	Delta   gitproject.Tree         `json:"delta"`
}

// Only export the delta from a verified receiving task, not arbitrary files
// in an existing host repository or the agent's mutable scratch directory.
func (c serviceControl) exportProject(w http.ResponseWriter, r *http.Request) {
	sender, _, ok := c.projectPeer(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	var req projectResultRequest
	if !decodeServiceJSONLimit(w, r, &req, 4096) {
		return
	}
	ctx := r.Context()
	var result projectResult
	err := c.savedProject(ctx, req.Task, req.Turn, func(item workspace.Workspace, ref string, saved time.Time) error {
		o := item.ProjectOrigin
		if o == nil || o.Key != req.Key || o.Service != sender || !validRevisionKey(o.Key, "git") {
			return errProjectMissing
		}
		allow := t3.AutomaticFileRead(item.Path, item.Policy)
		base, hidden, err := gitproject.ReadTree(ctx, item.Path, item.Base, allow)
		if err != nil {
			return err
		}
		if hidden != 0 || base.Digest() != o.Digest {
			return gitproject.ErrChanged
		}
		files, hidden, err := gitproject.ReadTree(ctx, item.Path, ref, allow)
		if err != nil {
			return err
		}
		if hidden != 0 {
			return gitproject.ErrPath
		}
		if err = gitproject.CheckFiles(ctx, item.Path, files, allow); err != nil {
			return err
		}
		result = projectResult{Origin: *o, Task: item.ID, Turn: req.Turn, Saved: saved, Digest: files.Digest(), Delta: gitproject.Diff(base, files)}
		if req.WithContext {
			note, err := c.handoffContext(ctx, item, req.Turn)
			if err != nil {
				return err
			}
			note.files(base, result.Delta)
			result.Context = &note
		}
		return nil
	})
	if err != nil {
		projectError(w, err)
		return
	}
	writeServiceJSON(w, 200, result)
}

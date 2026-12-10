package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// serviceControl exposes coder's product-level task operations beside the
// framework-native x/serve REST API. These endpoints are deliberately small
// and explicit: they do not implement a web console, automatic issue polling,
// or multi-tenant identity. They let a local operator register work created
// after startup and submit one reviewed intake request without restarting the
// worker process.
type serviceControl struct {
	state   string
	service *t3.Service
	launch  taskLaunchSettings
}

type serviceIntakeRequest struct {
	Repo         string `json:"repo"`
	Prompt       string `json:"prompt,omitempty"`
	IssueURL     string `json:"issue_url,omitempty"`
	Model        string `json:"model,omitempty"`
	ApprovalMode string `json:"approval_mode,omitempty"`
	InPlace      bool   `json:"in_place,omitempty"`
}

type serviceIntakeResponse struct {
	TaskID            string `json:"task_id"`
	Agent             string `json:"agent"`
	Thread            string `json:"thread"`
	RunID             string `json:"run_id"`
	Workspace         string `json:"workspace"`
	Model             string `json:"model"`
	ApprovalMode      string `json:"approval_mode"`
	Status            string `json:"status"`
	CheckpointWarning string `json:"checkpoint_warning,omitempty"`
}

type serviceScanResponse struct {
	Scanned    int      `json:"scanned"`
	Registered int      `json:"registered"`
	Warnings   []string `json:"warnings,omitempty"`
}

// handler installs the control plane under /coder/ and leaves every other
// path to the framework service. The product endpoints share the same bearer
// credential as x/serve but authenticate independently because the outer mux
// cannot rely on the inner adapter routing accidentally matching first.
func (c serviceControl) handler(token string, framework http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/coder/v1/tasks/intake", operatorAuth(token, http.HandlerFunc(c.intake)))
	mux.Handle("/coder/v1/tasks/scan", operatorAuth(token, http.HandlerFunc(c.scan)))
	mux.Handle("/", framework)
	return mux
}

func operatorAuth(token string, next http.Handler) http.Handler {
	expected := "Bearer " + token
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if len(got) != len(expected) || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="coder"`)
			writeServiceError(w, http.StatusUnauthorized, errors.New("missing or invalid operator bearer token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeServiceError(w http.ResponseWriter, status int, err error) {
	writeServiceJSON(w, status, map[string]string{"error": err.Error()})
}

func writeServiceJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeServiceJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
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

// scan is the explicit dynamic-registration boundary for tasks created by a
// separate CLI process while the service is running. Registration itself is
// cheap and idempotent; invalid task records remain warnings rather than
// disabling unrelated workspaces.
func (c serviceControl) scan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("scan requires POST"))
		return
	}
	registered, scanned, warnings := scanServiceWorkspaces(r.Context(), c.state, c.service)
	out := serviceScanResponse{Scanned: scanned, Registered: registered}
	for _, warning := range warnings {
		out.Warnings = append(out.Warnings, warning.Error())
	}
	writeServiceJSON(w, http.StatusOK, out)
}

// intake creates one task workspace, persists the same launch snapshot used
// by the CLI, registers its workspace agent dynamically, and queues the first
// durable run. The request is synchronous only through queue admission: model
// execution remains asynchronous and recoverable through the service run API.
func (c serviceControl) intake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("intake requires POST"))
		return
	}
	var request serviceIntakeRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	repo := strings.TrimSpace(request.Repo)
	prompt := request.Prompt
	issueURL := strings.TrimSpace(request.IssueURL)
	switch {
	case repo == "":
		writeServiceError(w, http.StatusBadRequest, errors.New("repo is required"))
		return
	case !filepath.IsAbs(repo):
		writeServiceError(w, http.StatusBadRequest, errors.New("repo must be an absolute path"))
		return
	case strings.TrimSpace(prompt) == "" && issueURL == "":
		writeServiceError(w, http.StatusBadRequest, errors.New("prompt or issue_url is required"))
		return
	case strings.TrimSpace(prompt) != "" && issueURL != "":
		writeServiceError(w, http.StatusBadRequest, errors.New("pass either prompt or issue_url, not both"))
		return
	}

	launch := c.launch
	modelSpec := strings.TrimSpace(request.Model)
	if modelSpec == "" {
		modelSpec = launch.Model
	}
	resolvedModel, err := t3.ResolveModel(modelSpec)
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("model: %w", err))
		return
	}
	launch.Model = resolvedModel
	if strings.TrimSpace(request.ApprovalMode) != "" {
		launch.ApprovalMode = strings.TrimSpace(request.ApprovalMode)
	}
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

	taskWorkspace, err := workspace.Prepare(r.Context(), repo, c.state, request.InPlace)
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, fmt.Errorf("prepare workspace: %w", err))
		return
	}
	taskWorkspace.SessionBackend = workspace.SessionBackendSharedSQL
	checkpointErr := launch.apply(r.Context(), &taskWorkspace)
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
	exported, err := serviceWorkspaceFor(r.Context(), c.state, taskWorkspace.ID)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("build workspace agent: %w", err))
		return
	}
	// Intake itself only records metadata and admits queue work; it must not
	// take the checkout execution lock. In particular, an in-place intake can
	// safely queue behind another active task in the same checkout because the
	// service worker acquires and retries that lock when execution actually
	// starts. Rejecting here would turn durable queueing back into a local
	// startup race.
	if err := c.service.RegisterWorkspace(exported); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, t3.ErrServiceWorkspaceExists) {
			status = http.StatusConflict
		}
		writeServiceError(w, status, fmt.Errorf("register workspace agent: %w", err))
		return
	}
	runID, err := c.service.EnqueuePrompt(r.Context(), taskWorkspace.ID, taskWorkspace.Thread, prompt)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("queue intake run for task %s: %w", taskWorkspace.ID, err))
		return
	}
	response := serviceIntakeResponse{
		TaskID:       taskWorkspace.ID,
		Agent:        taskWorkspace.ID,
		Thread:       taskWorkspace.Thread,
		RunID:        runID,
		Workspace:    taskWorkspace.Path,
		Model:        launch.Model,
		ApprovalMode: launch.ApprovalMode,
		Status:       "queued",
	}
	if checkpointErr != nil {
		response.CheckpointWarning = checkpointErr.Error()
	}
	writeServiceJSON(w, http.StatusCreated, response)
}

// serviceWorkspaceFor builds one exported workspace with the same lock and
// reload closures used by startup scanning. The ID is copied into a local
// variable before either closure is created so later loop iteration cannot
// mutate the target of a registered service agent.
func serviceWorkspaceFor(ctx context.Context, state, id string) (t3.ServiceWorkspace, error) {
	cfg, err := serviceWorkspaceConfig(ctx, state, id)
	if err != nil {
		return t3.ServiceWorkspace{}, err
	}
	return t3.ServiceWorkspace{
		Name:   id,
		Config: cfg,
		Lock: func(ctx context.Context) (func() error, error) {
			return workspace.Lock(ctx, state, id)
		},
		Reload: func(ctx context.Context) (t3.Config, error) {
			return serviceWorkspaceConfig(ctx, state, id)
		},
	}, nil
}

// scanServiceWorkspaces reports every candidate record as scanned, including
// records later skipped as invalid. Operators need that denominator to tell
// "nothing new on disk" apart from "records exist but could not be exported".
func scanServiceWorkspaces(ctx context.Context, state string, service *t3.Service) (registered, scanned int, warnings []error) {
	items, err := workspace.List(state)
	if err != nil {
		return 0, 0, []error{err}
	}
	scanned = len(items)
	for _, item := range items {
		exported, err := serviceWorkspaceFor(ctx, state, item.ID)
		if err != nil {
			warnings = append(warnings, fmt.Errorf("skip %s: %w", item.ID, err))
			continue
		}
		if err := service.RegisterWorkspace(exported); err != nil {
			if errors.Is(err, t3.ErrServiceWorkspaceExists) {
				continue
			}
			warnings = append(warnings, fmt.Errorf("register %s: %w", item.ID, err))
			continue
		}
		registered++
	}
	return registered, scanned, warnings
}

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

const serviceIssuePollLimit = 500

// cloneServiceProvisionSpec copies the small slices embedded in a durable
// watch template before filling issue-specific input. Sharing slice memory with
// the decoded row would make later mutation behavior depend on JSON decoder
// reuse rather than on explicit operator input.
func cloneServiceProvisionSpec(spec t3.ServiceProvisionSpec) t3.ServiceProvisionSpec {
	out := spec
	out.FallbackModels = append([]string(nil), spec.FallbackModels...)
	out.SandboxReadRoots = append([]string(nil), spec.SandboxReadRoots...)
	out.Policy = append([]byte(nil), spec.Policy...)
	return out
}

// processServiceIssueWatches performs one bounded polling round. It is hosted
// intake automation, not a GitHub write path: the control plane only reads
// open issues and atomically admits durable provisioning rows. Clone execution
// remains on the target worker, while duplicate GitHub results converge on the
// issue-intake key inside shared SQL.
func processServiceIssueWatches(ctx context.Context, service *t3.Service, client codergithub.Client) error {
	watches, err := service.ListServiceIssueWatches(ctx)
	if err != nil {
		return fmt.Errorf("list service issue watches: %w", err)
	}
	var failures []error
	for _, watch := range watches {
		if watch.State != t3.ServiceIssueWatchEnabled {
			continue
		}
		pollErr := processServiceIssueWatch(ctx, service, client, watch)
		if err := service.RecordServiceIssueWatchPoll(ctx, watch.ID, pollErr); err != nil && ctx.Err() == nil && !errors.Is(err, t3.ErrServiceIssueWatchNotFound) {
			failures = append(failures, fmt.Errorf("record issue watch %s poll: %w", watch.ID, err))
		}
		if pollErr != nil {
			failures = append(failures, fmt.Errorf("poll issue watch %s: %w", watch.ID, pollErr))
		}
	}
	return errors.Join(failures...)
}

func processServiceIssueWatch(ctx context.Context, service *t3.Service, client codergithub.Client, watch t3.ServiceIssueWatch) error {
	summaries, err := client.ListOpenIssues(ctx, watch.Owner, watch.Repo, watch.Label, serviceIssuePollLimit)
	if err != nil {
		return fmt.Errorf("list open issues for %s/%s: %w", watch.Owner, watch.Repo, err)
	}
	var failures []error
	for _, summary := range summaries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		exists, err := service.ServiceIssueIntakeExists(ctx, watch.Owner, watch.Repo, summary.Reference.Number)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		issue, err := client.FetchIssue(ctx, summary.Reference)
		if err != nil {
			// One malformed or disappearing issue must not starve later entries
			// in the same poll. The watch error records the first failure while
			// the next round retries because no dedupe row was committed.
			failures = append(failures, fmt.Errorf("fetch issue %d: %w", summary.Reference.Number, err))
			continue
		}
		if issue.State != "open" {
			continue
		}
		// The list page is only discovery evidence. Recheck label membership on
		// the freshly fetched issue before admission so removing the automation
		// label between the two reads cannot still authorize execution of the
		// issue author's untrusted text.
		labelPresent := false
		for _, label := range issue.Labels {
			if strings.EqualFold(label, watch.Label) {
				labelPresent = true
				break
			}
		}
		if !labelPresent {
			continue
		}
		if err := admitServiceIssue(ctx, service, watch, issue); err != nil {
			failures = append(failures, fmt.Errorf("admit issue %d: %w", issue.Reference.Number, err))
		}
	}
	return errors.Join(failures...)
}

// admitServiceIssue fills the exact immutable issue snapshot into the watch's
// launch template. The prompt is untrusted task data, but it is still durable
// input once admitted; polling therefore never edits an existing row when an
// issue changes. Operators use the existing explicit revise boundary instead.
func admitServiceIssue(ctx context.Context, service *t3.Service, watch t3.ServiceIssueWatch, issue codergithub.Issue) error {
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		return fmt.Errorf("allocate issue task ID: %w", err)
	}
	spec := cloneServiceProvisionSpec(watch.Template)
	spec.Prompt = codergithub.IssuePrompt(issue)
	issueURL := issue.HTMLURL
	if issueURL == "" {
		issueURL = fmt.Sprintf("https://github.com/%s/%s/issues/%d", issue.Reference.Owner, issue.Reference.Repo, issue.Reference.Number)
	}
	spec.IssueURL = issueURL
	spec.IssueRepository = issue.Reference.Repository()
	spec.IssueNumber = issue.Reference.Number
	spec.IssueTitle = issue.Title
	intake := t3.ServiceIssueIntake{
		Key:           t3.ServiceIssueIntakeKey(issue.Reference.Owner, issue.Reference.Repo, issue.Reference.Number),
		Owner:         issue.Reference.Owner,
		Repo:          issue.Reference.Repo,
		Number:        issue.Reference.Number,
		WatchID:       watch.ID,
		WatchRevision: watch.Revision,
		Task:          taskID,
		IssueURL:      issueURL,
		IssueTitle:    issue.Title,
	}
	_, created, err := service.StartRemoteServiceProvisionForIssue(ctx, taskID, watch.TargetPlacement, spec, intake)
	if err != nil {
		return err
	}
	if !created {
		// A concurrent poller won the atomic dedupe transaction. This is normal
		// at-least-once polling behavior rather than an automation failure.
		return nil
	}
	return nil
}

// validateServiceIssueWatchRequest centralizes API validation so tests can
// exercise exactly the same fail-closed shape as the HTTP handler. The target
// placement is mandatory in v0: untrusted GitHub input must not silently begin
// executing on the control-plane machine merely because that process also has
// embedded workers.
func validateServiceIssueWatchRequest(request serviceIssueWatchRequest, launch taskLaunchSettings) (t3.ServiceIssueWatch, error) {
	owner, repo, err := codergithub.ParseRepositoryPath(request.Repo)
	if err != nil {
		return t3.ServiceIssueWatch{}, err
	}
	label := strings.TrimSpace(request.Label)
	if label == "" {
		label = "coder"
	}
	if len(label) > 191 || !utf8.ValidString(label) || strings.IndexFunc(label, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return t3.ServiceIssueWatch{}, errors.New("issue label must be bounded printable UTF-8")
	}
	placement := strings.TrimSpace(request.Placement)
	if placement == "" {
		return t3.ServiceIssueWatch{}, errors.New("target placement is required for hosted issue intake")
	}
	cloneURL := strings.TrimSpace(request.CloneURL)
	if cloneURL == "" {
		cloneURL = "https://github.com/" + owner + "/" + repo + ".git"
	}
	if err := validateProvisionCloneSource(cloneURL); err != nil {
		return t3.ServiceIssueWatch{}, err
	}
	modelSpec := strings.TrimSpace(request.Model)
	if modelSpec == "" {
		modelSpec = launch.Model
	}
	if modelSpec == "" {
		return t3.ServiceIssueWatch{}, errors.New("model is required for hosted issue intake; pass one in the watch or start serve with --model")
	}
	approvalMode := strings.TrimSpace(request.ApprovalMode)
	if approvalMode == "" {
		approvalMode = launch.ApprovalMode
	}
	if err := t3.ValidateApprovalMode(approvalMode); err != nil {
		return t3.ServiceIssueWatch{}, err
	}
	id, err := workspace.GenerateTaskID()
	if err != nil {
		return t3.ServiceIssueWatch{}, fmt.Errorf("allocate issue watch ID: %w", err)
	}
	id = "watch-" + strings.TrimPrefix(id, "task-")
	return t3.ServiceIssueWatch{
		ID:              id,
		State:           t3.ServiceIssueWatchEnabled,
		Owner:           owner,
		Repo:            repo,
		Label:           label,
		TargetPlacement: placement,
		Template: t3.ServiceProvisionSpec{
			Version:          1,
			SourceKind:       t3.ServiceProvisionSourceClone,
			Source:           cloneURL,
			Model:            modelSpec,
			ApprovalMode:     approvalMode,
			Budget:           launch.Budget,
			FallbackModels:   append([]string(nil), launch.FallbackModels...),
			SandboxNetwork:   launch.SandboxNetwork,
			SandboxReadRoots: append([]string(nil), launch.SandboxReadRoots...),
			Policy:           append([]byte(nil), launch.Policy...),
		},
	}, nil
}

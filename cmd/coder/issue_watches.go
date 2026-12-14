package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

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

// serviceIssueWatchPoller carries only an in-memory incremental-scan
// optimization. It is never correctness authority: process restart forgets the
// high-water mark and performs a full scan again, while SQL dedupe remains the
// exactly-once admission boundary for overlapping or repeated GitHub results.
type serviceIssueWatchScanState struct {
	highWater time.Time
	lastFull  time.Time
}

type serviceIssueWatchPoller struct {
	scans map[string]serviceIssueWatchScanState
	// webhookScans is a per-repository rate limiter for externally triggered
	// work. It is intentionally process-local optimization state rather than
	// correctness authority: dropped or forgotten triggers are recovered by the
	// mandatory periodic polling backstop, while the limiter prevents webhook
	// bursts from converting repository activity into unbounded GitHub API
	// spend. The service-wide lastWebhookScan cap matters because GitHub API
	// quota is shared across repositories. Exact issue hints still cost one
	// authoritative fetch per accepted trigger, so five seconds is a
	// conservative lower bound rather than a latency SLO.
	webhookScans    map[string]time.Time
	lastWebhookScan time.Time
}

const serviceIssueWebhookMinScanInterval = 5 * time.Second

func newServiceIssueWatchPoller() *serviceIssueWatchPoller {
	return &serviceIssueWatchPoller{scans: make(map[string]serviceIssueWatchScanState), webhookScans: make(map[string]time.Time)}
}

// processServiceIssueWatches performs one polling round. It is hosted intake
// automation, not a GitHub write path: the control plane only reads open
// issues and atomically admits durable provisioning rows. Clone execution
// remains on the target worker, while duplicate GitHub results converge on the
// immutable issue-intake key inside shared SQL.
func processServiceIssueWatches(ctx context.Context, service *t3.Service, client codergithub.Client) error {
	return newServiceIssueWatchPoller().process(ctx, service, client)
}

func (p *serviceIssueWatchPoller) process(ctx context.Context, service *t3.Service, client codergithub.Client) error {
	watches, err := service.ListServiceIssueWatches(ctx)
	if err != nil {
		return fmt.Errorf("list service issue watches: %w", err)
	}
	var failures []error
	for _, watch := range watches {
		if watch.State != t3.ServiceIssueWatchEnabled {
			continue
		}
		since, forceFull := p.scanWindow(watch)
		if err := p.processWatch(ctx, service, client, watch, since, forceFull); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *serviceIssueWatchPoller) scanWindow(watch t3.ServiceIssueWatch) (time.Time, bool) {
	scan := p.scans[watch.ID]
	// Incremental since queries are only a rate optimization over a mutable
	// dataset. Even after one succeeds, periodic full scans bound the damage
	// from a row shifted past a page boundary while that earlier scan was in
	// flight; without this backstop a never-updated issue could be missed
	// forever after the high-water mark moved beyond it.
	forceFull := scan.lastFull.IsZero() || time.Since(scan.lastFull) >= time.Hour
	since := scan.highWater
	if forceFull {
		since = time.Time{}
	}
	return since, forceFull
}

// processRepository handles one webhook scheduling hint. The event's issue
// number is only a lookup hint: when present, the poller performs one
// authoritative FetchIssue and still rechecks state/label before admission;
// when absent or malformed it falls back to the normal incremental/full list
// scan. Exact hints deliberately do not advance the list high-water mark,
// because one freshly fetched object says nothing about other rows in the
// mutable issue list. Returning nil for an unwatched repository is
// intentional; a correctly signed webhook for a repository the operator did
// not configure is valid GitHub traffic but not coder automation intent.
func (p *serviceIssueWatchPoller) processRepository(ctx context.Context, service *t3.Service, client codergithub.Client, owner, repo string, issueNumber int) error {
	watches, err := service.ListServiceIssueWatches(ctx)
	if err != nil {
		return fmt.Errorf("list service issue watches: %w", err)
	}
	matching := make([]t3.ServiceIssueWatch, 0, len(watches))
	for _, watch := range watches {
		if watch.State == t3.ServiceIssueWatchEnabled && watch.Owner == owner && watch.Repo == repo {
			matching = append(matching, watch)
		}
	}
	if len(matching) == 0 {
		return nil
	}
	rateKey := owner + "/" + repo
	if last, ok := p.webhookScans[rateKey]; ok && time.Since(last) < serviceIssueWebhookMinScanInterval {
		return nil
	}
	if !p.lastWebhookScan.IsZero() && time.Since(p.lastWebhookScan) < serviceIssueWebhookMinScanInterval {
		return nil
	}
	now := time.Now()
	p.webhookScans[rateKey] = now
	p.lastWebhookScan = now
	if issueNumber > 0 {
		return p.processIssueHint(ctx, service, client, matching, codergithub.Reference{Owner: owner, Repo: repo, Number: issueNumber})
	}
	var failures []error
	for _, watch := range matching {
		since, forceFull := p.scanWindow(watch)
		if err := p.processWatch(ctx, service, client, watch, since, forceFull); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *serviceIssueWatchPoller) processIssueHint(ctx context.Context, service *t3.Service, client codergithub.Client, watches []t3.ServiceIssueWatch, reference codergithub.Reference) error {
	issue, err := client.FetchIssue(ctx, reference)
	if err != nil {
		err = fmt.Errorf("fetch webhook issue hint %d: %w", reference.Number, err)
		var failures []error
		for _, watch := range watches {
			if recordErr := service.RecordServiceIssueWatchPoll(ctx, watch.ID, err); recordErr != nil && ctx.Err() == nil && !errors.Is(recordErr, t3.ErrServiceIssueWatchNotFound) {
				failures = append(failures, fmt.Errorf("record issue watch %s poll: %w", watch.ID, recordErr))
			}
		}
		return errors.Join(append(failures, err)...)
	}
	var failures []error
	for _, watch := range watches {
		admitErr := admitServiceIssueIfEligible(ctx, service, watch, issue)
		if err := service.RecordServiceIssueWatchPoll(ctx, watch.ID, admitErr); err != nil && ctx.Err() == nil && !errors.Is(err, t3.ErrServiceIssueWatchNotFound) {
			failures = append(failures, fmt.Errorf("record issue watch %s poll: %w", watch.ID, err))
		}
		if admitErr != nil {
			failures = append(failures, fmt.Errorf("admit webhook issue %d for watch %s: %w", issue.Reference.Number, watch.ID, admitErr))
		}
	}
	return errors.Join(failures...)
}

func (p *serviceIssueWatchPoller) processWatch(ctx context.Context, service *t3.Service, client codergithub.Client, watch t3.ServiceIssueWatch, since time.Time, forceFull bool) error {
	scan := p.scans[watch.ID]
	maxUpdated, pollErr := processServiceIssueWatch(ctx, service, client, watch, since)
	if pollErr == nil {
		if forceFull {
			scan.lastFull = time.Now()
		}
		if !maxUpdated.IsZero() {
			// GitHub timestamps have second precision and list output is a moving
			// snapshot. Rewinding slightly makes the next inclusive `since` query
			// overlap known rows; dedupe absorbs those repeats, while a missed row
			// would be permanent starvation.
			scan.highWater = maxUpdated.Add(-2 * time.Second)
		}
		p.scans[watch.ID] = scan
	}
	var failures []error
	if err := service.RecordServiceIssueWatchPoll(ctx, watch.ID, pollErr); err != nil && ctx.Err() == nil && !errors.Is(err, t3.ErrServiceIssueWatchNotFound) {
		failures = append(failures, fmt.Errorf("record issue watch %s poll: %w", watch.ID, err))
	}
	if pollErr != nil {
		failures = append(failures, fmt.Errorf("poll issue watch %s: %w", watch.ID, pollErr))
	}
	return errors.Join(failures...)
}

func processServiceIssueWatch(ctx context.Context, service *t3.Service, client codergithub.Client, watch t3.ServiceIssueWatch, since time.Time) (time.Time, error) {
	summaries, err := client.ListOpenIssues(ctx, watch.Owner, watch.Repo, watch.Label, since)
	if err != nil {
		return time.Time{}, fmt.Errorf("list open issues for %s/%s: %w", watch.Owner, watch.Repo, err)
	}
	var maxUpdated time.Time
	var failures []error
	for _, summary := range summaries {
		if summary.UpdatedAt.After(maxUpdated) {
			maxUpdated = summary.UpdatedAt
		}
		if ctx.Err() != nil {
			return maxUpdated, ctx.Err()
		}
		exists, err := service.ServiceIssueIntakeExists(ctx, summary.ID)
		if err != nil {
			return maxUpdated, err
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
		if err := admitServiceIssueIfEligible(ctx, service, watch, issue); err != nil {
			failures = append(failures, fmt.Errorf("admit issue %d: %w", issue.Reference.Number, err))
		}
	}
	return maxUpdated, errors.Join(failures...)
}

// admitServiceIssueIfEligible is the shared authorization gate for list-based
// polling and exact webhook hints. Discovery evidence never authorizes intake:
// the freshly fetched issue itself must still be open and carry the watch's
// automation label before its untrusted text can become durable prompt input.
func admitServiceIssueIfEligible(ctx context.Context, service *t3.Service, watch t3.ServiceIssueWatch, issue codergithub.Issue) error {
	if issue.State != "open" {
		return nil
	}
	labelPresent := false
	for _, label := range issue.Labels {
		if strings.EqualFold(label, watch.Label) {
			labelPresent = true
			break
		}
	}
	if !labelPresent {
		return nil
	}
	return admitServiceIssue(ctx, service, watch, issue)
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
		Key:           t3.ServiceIssueIntakeKey(issue.ID),
		Owner:         issue.Reference.Owner,
		Repo:          issue.Reference.Repo,
		Number:        issue.Reference.Number,
		IssueID:       issue.ID,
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
	approvalMode = t3.CanonicalApprovalMode(approvalMode)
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

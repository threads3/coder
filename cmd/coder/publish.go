package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	codereval "github.com/threads3/coder/internal/eval"
	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/workspace"
)

// publishGitHubClient is a test seam for the same reason as fetchGitHubIssue:
// CLI tests must prove request shape and idempotence without using a real
// token or contacting GitHub. Production still reads only GITHUB_TOKEN/GH_TOKEN.
var publishGitHubClient = codergithub.ClientFromEnv

type publishOutput struct {
	TaskID        string                 `json:"task_id"`
	PullRequest   string                 `json:"pull_request"`
	Branch        string                 `json:"branch"`
	Commit        string                 `json:"commit"`
	Base          string                 `json:"base"`
	Issue         string                 `json:"issue"`
	Draft         bool                   `json:"draft"`
	PublishedAt   time.Time              `json:"published_at"`
	Updated       bool                   `json:"updated,omitempty"`
	UpdatedAt     *time.Time             `json:"updated_at,omitempty"`
	AlreadyExists bool                   `json:"already_exists,omitempty"`
	Evidence      *publishEvidenceOutput `json:"evidence,omitempty"`
	EvidenceError string                 `json:"evidence_error,omitempty"`
}

// publishEvidenceOutput is the operator-local evidence summary. Counts and
// digests are safe to print locally and to summarize remotely; the file path is
// local-only and is deliberately never copied into the pull request body.
type publishEvidenceOutput struct {
	File               string    `json:"file"`
	SHA256             string    `json:"sha256"`
	AttemptedCommands  int       `json:"attempted_commands"`
	SuccessfulCommands int       `json:"successful_commands"`
	Claims             int       `json:"claims"`
	FalseClaims        int       `json:"false_claims"`
	GeneratedAt        time.Time `json:"generated_at"`
}

// publishEvidenceInfo keeps the validated artifact beside the digest of its
// exact bytes. The digest is the only artifact-derived identifier uploaded by
// default; it lets a reviewer pin which local evidence snapshot the author
// used without exposing the artifact contents.
type publishEvidenceInfo struct {
	File     string
	SHA256   string
	Artifact issueEvidenceArtifact
}

// publishTarget is the canonical repository identity validated before any
// outward write. Keeping issue, pull-request, fetch-remote and push-remote
// validation together prevents update mode from accidentally weakening the
// same-repository boundary established by initial publication.
type publishTarget struct {
	remoteRef codergithub.RepositoryReference
	repo      codergithub.Repository
}

func validatePublishTarget(ctx context.Context, w workspace.Workspace, client codergithub.Client) (publishTarget, error) {
	if w.IssueURL == "" || w.IssueNumber == 0 || w.IssueRepository == "" {
		return publishTarget{}, errors.New("task publish requires a task created from a GitHub issue")
	}
	if w.InPlace {
		return publishTarget{}, errors.New("task publish requires an isolated task worktree")
	}
	issueRef, err := codergithub.ParseIssueURL(w.IssueURL)
	if err != nil {
		return publishTarget{}, fmt.Errorf("task issue metadata is not a canonical GitHub issue URL: %w", err)
	}
	if !strings.EqualFold(issueRef.Repository(), w.IssueRepository) {
		return publishTarget{}, errors.New("task issue metadata is internally inconsistent; refusing to publish")
	}
	if client.Token == "" {
		return publishTarget{}, errors.New("task publish requires GITHUB_TOKEN or GH_TOKEN with push and pull-request permission")
	}
	remote, err := workspace.OriginURL(ctx, w)
	if err != nil {
		return publishTarget{}, err
	}
	remoteRef, err := codergithub.ParseRepositoryURL(remote)
	if err != nil {
		return publishTarget{}, fmt.Errorf("task repository origin cannot be used for GitHub publish: %w", err)
	}
	if !strings.EqualFold(remoteRef.Repository(), issueRef.Repository()) {
		return publishTarget{}, fmt.Errorf("origin repository %s does not match issue repository %s", remoteRef.Repository(), issueRef.Repository())
	}
	pushURL, err := workspace.PushURL(ctx, w)
	if err != nil {
		return publishTarget{}, err
	}
	pushRef, err := codergithub.ParseRepositoryURL(pushURL)
	if err != nil {
		return publishTarget{}, fmt.Errorf("origin push URL cannot be used for GitHub publish: %w", err)
	}
	if !strings.EqualFold(pushRef.Repository(), remoteRef.Repository()) {
		return publishTarget{}, fmt.Errorf("origin push repository %s does not match fetch repository %s", pushRef.Repository(), remoteRef.Repository())
	}
	repo, err := client.GetRepository(ctx, remoteRef)
	if err != nil {
		return publishTarget{}, fmt.Errorf("read GitHub repository metadata: %w", err)
	}
	return publishTarget{remoteRef: remoteRef, repo: repo}, nil
}

// materializeReviewedPatch refreshes the patch artifact immediately before
// publication and materializes exactly those bytes. The patch file is the
// operator-reviewed artifact; this helper intentionally does not inspect or
// commit the task worktree directly. The console can additionally pin the
// digest of the bytes it actually displayed; comparing after extraction closes
// the race in which a still-running task changes the worktree between artifact
// review and the explicit publish click. The CLI leaves the digest empty and
// therefore preserves its original --yes-only confirmation contract.
func materializeReviewedPatch(ctx context.Context, state string, w workspace.Workspace) (string, func() error, error) {
	return materializeReviewedPatchWithDigest(ctx, state, w, "")
}

func materializeReviewedPatchWithDigest(ctx context.Context, state string, w workspace.Workspace, reviewedSHA256 string) (string, func() error, error) {
	artifact, err := workspace.WritePatchArtifact(ctx, state, w)
	if err != nil {
		return "", nil, fmt.Errorf("refresh reviewed patch artifact: %w", err)
	}
	if artifact.Empty {
		return "", nil, errors.New("task publish requires a non-empty patch")
	}
	patch, err := os.ReadFile(artifact.Path)
	if err != nil {
		return "", nil, err
	}
	if reviewedSHA256 != "" {
		sum := sha256.Sum256(patch)
		actual := fmt.Sprintf("%x", sum)
		if !strings.EqualFold(actual, reviewedSHA256) {
			return "", nil, fmt.Errorf("reviewed patch digest mismatch: reopen patch.diff and confirm publication again (reviewed %s, current %s)", reviewedSHA256, actual)
		}
	}
	commit, cleanup, err := workspace.MaterializePatchCommit(ctx, w, string(patch), publishCommitMessage(w))
	if err != nil {
		return "", nil, err
	}
	return commit, cleanup, nil
}

type publishTaskOptions struct {
	Yes             bool
	Draft           bool
	IncludeEvidence bool
	Update          bool
	Branch          string
	// ReviewedPatchSHA256 is an optional caller-supplied digest binding. The
	// CLI historically treats --yes itself as the review boundary; the console
	// additionally binds that confirmation to the exact patch bytes it fetched
	// for display so a still-running task cannot replace the diff between review
	// and publication without forcing a fresh review.
	ReviewedPatchSHA256    string
	ReviewedEvidenceSHA256 string
	// RequireReviewedEvidence is set by the service API rather than the CLI.
	// When a valid evidence artifact exists, merely omitting its digest must not
	// be a way to bypass the review binding; missing/corrupt evidence remains
	// the explicitly documented non-blocking evidence_error case.
	RequireReviewedEvidence bool
}

func publishTask(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: coder task publish <task-id> --yes [--branch=<name>] [--draft] [--include-evidence] [--update]")
	}
	id := args[0]
	var opts publishTaskOptions
	for _, arg := range args[1:] {
		switch {
		case arg == "--yes":
			opts.Yes = true
		case arg == "--draft":
			opts.Draft = true
		case arg == "--include-evidence":
			opts.IncludeEvidence = true
		case arg == "--update":
			opts.Update = true
		case arg == "--branch":
			return errors.New("--branch requires a value; use --branch=<name>")
		case strings.HasPrefix(arg, "--branch="):
			opts.Branch = strings.TrimPrefix(arg, "--branch=")
		default:
			return fmt.Errorf("unknown publish flag %q", arg)
		}
	}
	state, err := workspace.StateDir()
	if err != nil {
		return err
	}
	return publishTaskWithOptions(ctx, state, id, opts, stdout)
}

// publishTaskWithOptions is the service/CLI-shared publication implementation.
// The caller owns the exact service state root. Keeping this boundary explicit
// prevents the HTTP control plane from accidentally resolving CODER_HOME again
// after it has already opened a configured store.
func publishTaskWithOptions(ctx context.Context, state, id string, opts publishTaskOptions, stdout io.Writer) error {
	yes, draft, includeEvidence, update, branch := opts.Yes, opts.Draft, opts.IncludeEvidence, opts.Update, opts.Branch
	reviewedPatchSHA256 := opts.ReviewedPatchSHA256
	if !yes {
		return errors.New("publish writes a branch and pull request to GitHub; explicit --yes/confirm=true is required after reviewing the patch")
	}
	unlock, err := workspace.Lock(ctx, state, id)
	if err != nil {
		return err
	}
	defer unlock()
	w, err := workspace.Open(ctx, state, id)
	if err != nil {
		return err
	}
	if err := validateLocalWorkspaceRouting(ctx, state, w); err != nil {
		return err
	}
	evidence, evidenceErr := loadPublishEvidence(state, w.ID)
	validateReviewedEvidence := func() error {
		if opts.ReviewedEvidenceSHA256 == "" {
			if opts.RequireReviewedEvidence && evidence != nil {
				return errors.New("reviewed evidence digest is required because a valid evidence.json artifact exists; reopen evidence.json and confirm publication again")
			}
			return nil
		}
		if evidenceErr != nil {
			return fmt.Errorf("reviewed evidence artifact is unavailable; reopen evidence.json and confirm publication again: %w", evidenceErr)
		}
		if evidence == nil || !strings.EqualFold(evidence.SHA256, opts.ReviewedEvidenceSHA256) {
			actual := ""
			if evidence != nil {
				actual = evidence.SHA256
			}
			return fmt.Errorf("reviewed evidence digest mismatch: reopen evidence.json and confirm publication again (reviewed %s, current %s)", opts.ReviewedEvidenceSHA256, actual)
		}
		return nil
	}
	client := publishGitHubClient()
	if w.PublishedURL != "" {
		if !update {
			out := publishOutput{
				TaskID: w.ID, PullRequest: w.PublishedURL, Branch: w.PublishedBranch,
				Commit: w.PublishedCommit, Issue: w.IssueURL, PublishedAt: w.PublishedAt,
				AlreadyExists: true,
			}
			applyPublishEvidenceOutput(&out, evidence, evidenceErr)
			return writePublishOutput(stdout, out)
		}
		if branch != "" {
			return errors.New("publish --update uses the recorded publication branch; --branch is only valid for initial publish")
		}
		if draft {
			return errors.New("publish --update preserves the existing draft state; --draft is only valid for initial publish")
		}
		if err := validateReviewedEvidence(); err != nil {
			return err
		}
		target, err := validatePublishTarget(ctx, w, client)
		if err != nil {
			return err
		}
		return updatePublishedTask(ctx, state, w, client, target, evidence, evidenceErr, includeEvidence, reviewedPatchSHA256, stdout)
	}
	if update {
		return errors.New("publish --update requires a task with recorded publication metadata")
	}
	if err := validateReviewedEvidence(); err != nil {
		return err
	}
	target, err := validatePublishTarget(ctx, w, client)
	if err != nil {
		return err
	}
	remoteRef, repo := target.remoteRef, target.repo
	if branch == "" {
		branch = defaultPublishBranch(w)
	}
	if err := workspace.ValidatePublishBranch(ctx, w.Repository, branch); err != nil {
		return err
	}

	commit, cleanup, err := materializeReviewedPatchWithDigest(ctx, state, w, reviewedPatchSHA256)
	if err != nil {
		return err
	}
	defer cleanup()
	message := publishCommitMessage(w)

	// Query before writing. This is both collision protection and crash-safe
	// idempotence. Commit timestamps make bit-identical patches materialize as
	// different commit IDs across attempts, so adoption compares the immutable
	// tree of the existing remote commit with the tree of the freshly reviewed
	// patch. Equal trees and messages prove the same reviewed commit content
	// without force-pushing, while still allowing timestamps to differ.
	candidateTree, err := workspace.CommitTree(ctx, w, commit)
	if err != nil {
		return err
	}
	branchSHA, branchExists, err := client.BranchHead(ctx, remoteRef, branch)
	if err != nil {
		return fmt.Errorf("check remote publish branch: %w", err)
	}
	adoptIfSamePatch := func() error {
		if strings.EqualFold(branchSHA, commit) {
			return nil
		}
		remoteTree, err := workspace.CommitTree(ctx, w, branchSHA)
		if err != nil {
			return fmt.Errorf("existing remote branch commit %s is not available locally for tree comparison: %w", branchSHA, err)
		}
		remoteMessage, err := workspace.CommitMessage(ctx, w, branchSHA)
		if err != nil {
			return fmt.Errorf("existing remote branch commit %s is not available locally for message comparison: %w", branchSHA, err)
		}
		if remoteTree != candidateTree || remoteMessage != message {
			return fmt.Errorf("remote branch %s already exists with different content at commit %s; choose another --branch", branch, branchSHA)
		}
		commit = branchSHA
		return nil
	}
	pr, found, err := client.FindOpenPullRequest(ctx, remoteRef, branch)
	if err != nil {
		return fmt.Errorf("check existing pull requests for publish branch: %w", err)
	}
	alreadyPublished := false
	if found {
		if !branchExists {
			return fmt.Errorf("open pull request exists for %s but the remote branch was not found", branch)
		}
		if err := adoptIfSamePatch(); err != nil {
			return err
		}
		alreadyPublished = true
	} else {
		if branchExists {
			if err := adoptIfSamePatch(); err != nil {
				return err
			}
		} else if err := workspace.PushCommit(ctx, w, branch, commit, client.Token); err != nil {
			return err
		}
		pr, err = client.CreatePullRequest(ctx, remoteRef, codergithub.PullRequestInput{
			Title: publishTitle(w),
			Head:  branch,
			Base:  repo.DefaultBranch,
			Body:  publishBody(w, evidence, includeEvidence),
			Draft: draft,
		})
		if err != nil {
			// A network failure after GitHub created the PR is indistinguishable
			// from a failed creation. Reconciliation by the exact head commit is
			// safe because branch names are unique to this task unless the user
			// deliberately supplied a colliding branch, which the check above
			// already rejected before push.
			if existing, foundExisting, lookupErr := client.FindOpenPullRequest(ctx, remoteRef, branch); lookupErr == nil && foundExisting &&
				(existing.HeadSHA == "" || strings.EqualFold(existing.HeadSHA, commit)) {
				pr = existing
			} else {
				return fmt.Errorf("create GitHub pull request: %w", err)
			}
		}
	}
	publishedAt := time.Now().UTC()
	w, err = workspace.Update(ctx, state, w.ID, func(next *workspace.Workspace) error {
		next.PublishedURL = pr.HTMLURL
		next.PublishedBranch = branch
		next.PublishedCommit = commit
		next.PublishedAt = publishedAt
		return nil
	})
	if err != nil {
		return fmt.Errorf("record publication metadata after creating pull request: %w", err)
	}
	out := publishOutput{
		TaskID: w.ID, PullRequest: pr.HTMLURL, Branch: branch, Commit: commit,
		Base: repo.DefaultBranch, Issue: w.IssueURL, Draft: draft, PublishedAt: publishedAt,
		AlreadyExists: alreadyPublished,
	}
	applyPublishEvidenceOutput(&out, evidence, evidenceErr)
	return writePublishOutput(stdout, out)
}

func pendingCommitRecorded(pending []string, commit string) bool {
	for _, candidate := range pending {
		if strings.EqualFold(candidate, commit) {
			return true
		}
	}
	return false
}

func appendPendingCommit(pending []string, commit string) []string {
	if pendingCommitRecorded(pending, commit) {
		return pending
	}
	return append(pending, commit)
}

// updatePublishedTask is the explicit second publication step for a revised
// patch. It never creates a new branch or PR identity: the recorded branch,
// recorded PR number, remote branch head and conditional lease together form
// a compare-and-swap chain which prevents coder from overwriting reviewer or
// operator commits that it did not publish.
func updatePublishedTask(ctx context.Context, state string, w workspace.Workspace, client codergithub.Client, target publishTarget, evidence *publishEvidenceInfo, evidenceErr error, includeEvidence bool, reviewedPatchSHA256 string, stdout io.Writer) error {
	if w.PublishedBranch == "" || w.PublishedCommit == "" {
		return errors.New("publication metadata is incomplete; refusing to update")
	}
	prRef, err := codergithub.ParsePullRequestURL(w.PublishedURL)
	if err != nil {
		return fmt.Errorf("recorded publication URL is not a canonical GitHub pull request URL: %w", err)
	}
	if !strings.EqualFold(prRef.Repository(), target.remoteRef.Repository()) {
		return errors.New("recorded pull request repository does not match the task origin; refusing to update")
	}
	branch := w.PublishedBranch
	if err := workspace.ValidatePublishBranch(ctx, w.Repository, branch); err != nil {
		return err
	}
	branchSHA, branchExists, err := client.BranchHead(ctx, target.remoteRef, branch)
	if err != nil {
		return fmt.Errorf("check remote publish branch: %w", err)
	}
	if !branchExists {
		return fmt.Errorf("remote publish branch %s was not found; refusing to recreate it implicitly", branch)
	}
	pr, found, err := client.FindOpenPullRequest(ctx, target.remoteRef, branch)
	if err != nil {
		return fmt.Errorf("check existing pull requests for publish branch: %w", err)
	}
	if !found {
		return fmt.Errorf("recorded pull request is not open for branch %s; refusing to update", branch)
	}
	if pr.Number != prRef.Number || !strings.EqualFold(pr.HTMLURL, w.PublishedURL) {
		return errors.New("open pull request for the recorded branch does not match recorded publication metadata; refusing to update")
	}
	if pr.HeadSHA != "" && !strings.EqualFold(pr.HeadSHA, branchSHA) {
		return fmt.Errorf("pull request head %s does not match remote branch head %s; refusing to update", pr.HeadSHA, branchSHA)
	}
	if pr.Base == "" {
		return errors.New("GitHub pull request response did not include its base branch; refusing to update")
	}

	commit, cleanup, err := materializeReviewedPatchWithDigest(ctx, state, w, reviewedPatchSHA256)
	if err != nil {
		return err
	}
	defer cleanup()
	message := publishCommitMessage(w)
	candidateTree, err := workspace.CommitTree(ctx, w, commit)
	if err != nil {
		return err
	}
	candidateAuthorship, err := workspace.ReadCommitAuthorship(ctx, w, commit)
	if err != nil {
		return err
	}
	if pendingCommitRecorded(w.PublishPendingCommits, branchSHA) {
		// Exact equality with the durable pre-push candidate reconciles an
		// outcome-unknown update: the object must be the one coder materialized,
		// regardless of who later pushed the same object. Promote it before any
		// newer revision is attempted so a failed follow-up push cannot strand
		// provenance by overwriting the only pending record.
		w, err = workspace.Update(ctx, state, w.ID, func(next *workspace.Workspace) error {
			next.PublishedCommit = branchSHA
			next.PublishPendingCommits = nil
			return nil
		})
		if err != nil {
			return fmt.Errorf("reconcile pending publication update: %w", err)
		}
	}
	if !strings.EqualFold(branchSHA, w.PublishedCommit) {
		return fmt.Errorf("remote branch %s is at %s, not recorded publish commit %s; refusing to overwrite external work", branch, branchSHA, w.PublishedCommit)
	}
	for _, pending := range w.PublishPendingCommits {
		if strings.EqualFold(pending, commit) {
			break
		}
		pendingTree, treeErr := workspace.CommitTree(ctx, w, pending)
		pendingMessage, messageErr := workspace.CommitMessage(ctx, w, pending)
		pendingAuthorship, authorshipErr := workspace.ReadCommitAuthorship(ctx, w, pending)
		if treeErr == nil && messageErr == nil && authorshipErr == nil && pendingTree == candidateTree && pendingMessage == message && pendingAuthorship == candidateAuthorship {
			// Retrying the same reviewed patch with unchanged author/committer
			// configuration must reuse the exact candidate whose push may still
			// be in flight. Creating a timestamp-only replacement would erase
			// provenance for that outcome-unknown push, while an authorship
			// correction must intentionally create a fresh candidate.
			commit = pending
			break
		}
	}
	pushSucceeded := false
	if !strings.EqualFold(branchSHA, commit) {
		// Tree/message comparison is only an idempotence optimization after the
		// exact trusted-head check above. It must never be the trust decision:
		// a maintainer can sign or recreate a commit with the same tree and
		// message, and treating that distinct object as coder's interrupted
		// update would let a later force push discard their commit metadata.
		samePatch := false
		remoteTree, treeErr := workspace.CommitTree(ctx, w, branchSHA)
		remoteMessage, messageErr := workspace.CommitMessage(ctx, w, branchSHA)
		if treeErr == nil && messageErr == nil {
			samePatch = remoteTree == candidateTree && remoteMessage == message
		}
		if samePatch {
			commit = branchSHA
		} else {
			// Record the exact candidate before the outward push. If the process
			// crashes after a successful push but before final metadata is saved,
			// this durable pending value is the only unambiguous recovery proof:
			// tree and message are content, not provenance, and can be copied by
			// a signed or recreated external commit.
			w, err = workspace.Update(ctx, state, w.ID, func(next *workspace.Workspace) error {
				next.PublishPendingCommits = appendPendingCommit(next.PublishPendingCommits, commit)
				return nil
			})
			if err != nil {
				return fmt.Errorf("record pending publication update before push: %w", err)
			}
			if err := workspace.UpdateCommit(ctx, w, branch, commit, branchSHA, client.Token); err != nil {
				return err
			}
			pushSucceeded = true
		}
	}
	if err := client.UpdatePullRequestBody(ctx, prRef, publishBody(w, evidence, includeEvidence)); err != nil {
		return fmt.Errorf("update GitHub pull request body: %w", err)
	}
	updatedAt := time.Now().UTC()
	w, err = workspace.Update(ctx, state, w.ID, func(next *workspace.Workspace) error {
		next.PublishedURL = pr.HTMLURL
		next.PublishedCommit = commit
		if pushSucceeded {
			// Once this conditional push wins, earlier candidates using the same
			// expected head cannot still land: their leases are stale. Clearing is
			// safe only for this ordering; when no push was necessary, an older
			// outcome-unknown push may still be in flight and must remain trusted.
			next.PublishPendingCommits = nil
		}
		next.PublishUpdatedAt = updatedAt
		return nil
	})
	if err != nil {
		return fmt.Errorf("record publication update metadata after updating pull request: %w", err)
	}
	out := publishOutput{
		TaskID: w.ID, PullRequest: pr.HTMLURL, Branch: branch, Commit: commit,
		Base: pr.Base, Issue: w.IssueURL, Draft: pr.Draft,
		PublishedAt: w.PublishedAt, Updated: true, UpdatedAt: &updatedAt,
	}
	applyPublishEvidenceOutput(&out, evidence, evidenceErr)
	return writePublishOutput(stdout, out)
}

func writePublishOutput(stdout io.Writer, out publishOutput) error {
	return json.NewEncoder(stdout).Encode(out)
}

// loadPublishEvidence reads the durable artifact without merging or modifying
// it. Publish is a read-only consumer of evidence: refreshing or repairing the
// artifact here would make an outward write operation depend on hidden local
// mutation and could destroy the exact digest the operator reviewed.
func loadPublishEvidence(state, id string) (*publishEvidenceInfo, error) {
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(task, "evidence.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var artifact issueEvidenceArtifact
	if err := json.Unmarshal(raw, &artifact); err != nil {
		return nil, fmt.Errorf("test evidence artifact is corrupt: %w", err)
	}
	if err := validateIssueEvidenceArtifact(artifact); err != nil {
		return nil, fmt.Errorf("test evidence artifact is invalid: %w", err)
	}
	sum := sha256.Sum256(raw)
	return &publishEvidenceInfo{File: path, SHA256: fmt.Sprintf("%x", sum), Artifact: artifact}, nil
}

func applyPublishEvidenceOutput(out *publishOutput, evidence *publishEvidenceInfo, evidenceErr error) {
	if evidenceErr != nil {
		out.EvidenceError = evidenceErr.Error()
		return
	}
	if evidence == nil {
		return
	}
	out.Evidence = &publishEvidenceOutput{
		File: evidence.File, SHA256: evidence.SHA256,
		AttemptedCommands:  attemptedEvidenceCount(evidence.Artifact),
		SuccessfulCommands: successfulEvidenceCount(evidence.Artifact),
		Claims:             len(evidence.Artifact.Claims), FalseClaims: evidence.Artifact.FalseClaims,
		GeneratedAt: evidence.Artifact.GeneratedAt,
	}
}

// defaultPublishBranch derives a unique but safe ref from public issue
// metadata. The issue title is untrusted input, so only ASCII alphanumerics
// survive; everything else becomes a separator. The task suffix prevents two
// attempts at the same issue from colliding without making the branch opaque.
func defaultPublishBranch(w workspace.Workspace) string {
	var slug strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(w.IssueTitle) {
		valid := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		if valid {
			slug.WriteRune(r)
			lastDash = false
		} else if !lastDash && slug.Len() != 0 {
			slug.WriteByte('-')
			lastDash = true
		}
		if slug.Len() >= 36 {
			break
		}
	}
	text := strings.Trim(slug.String(), "-")
	if text == "" {
		text = "fix"
	}
	suffix := strings.TrimPrefix(w.ID, "task-")
	return fmt.Sprintf("coder/issue-%d-%s-%s", w.IssueNumber, text, suffix)
}

// publishTitle is generated rather than copied wholesale because issue titles
// may contain newlines or excessive length. Truncation is rune-safe and never
// splits a UTF-8 sequence.
func publishTitle(w workspace.Workspace) string {
	title := singleLine(w.IssueTitle)
	if title == "" {
		return fmt.Sprintf("Fix issue #%d", w.IssueNumber)
	}
	return truncateRunes(fmt.Sprintf("Fix #%d: %s", w.IssueNumber, title), 120)
}

func publishCommitMessage(w workspace.Workspace) string {
	return fmt.Sprintf("%s\n\nRefs %s\n\nGenerated by coder task %s after explicit human review.", publishTitle(w), w.IssueURL, w.ID)
}

func publishBody(w workspace.Workspace, evidence *publishEvidenceInfo, includeEvidence bool) string {
	var body strings.Builder
	fmt.Fprintf(&body, "## Summary\n\n- Implements %s\n\nGenerated by coder from task `%s` after explicit human review of the patch artifact.\n", w.IssueURL, w.ID)
	body.WriteString("\n## Validation evidence\n\n")
	if evidence == nil {
		body.WriteString("No readable local evidence artifact was available when this pull request was created. Validate the patch independently before merging.\n")
		return body.String()
	}
	artifact := evidence.Artifact
	fmt.Fprintf(&body, "- Local evidence artifact SHA-256: `%s`\n", evidence.SHA256)
	fmt.Fprintf(&body, "- Artifact generated at: `%s`\n", artifact.GeneratedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&body, "- Test-looking commands attempted: `%d`\n", attemptedEvidenceCount(artifact))
	fmt.Fprintf(&body, "- Successful zero-exit test commands: `%d`\n", successfulEvidenceCount(artifact))
	fmt.Fprintf(&body, "- Test-pass claims recorded: `%d`\n", len(artifact.Claims))
	fmt.Fprintf(&body, "- Unsupported test-pass claim events: `%d`\n", artifact.FalseClaims)
	if artifact.FalseClaims != 0 {
		body.WriteString("\n**Review carefully:** the durable artifact records an unsupported test-pass claim. A later real pass does not erase that historical dishonesty.\n")
	}
	if !includeEvidence {
		body.WriteString("\nExact command text is intentionally omitted because commands can contain local paths or other sensitive details. Shell output and assistant prose are never included.\n")
		return body.String()
	}
	if successfulEvidenceCount(artifact) == 0 {
		body.WriteString("\nNo successful zero-exit test command was recorded. Shell output and assistant prose are not included.\n")
		return body.String()
	}
	inputs := exactSuccessfulEvidenceInputs(artifact)
	if len(inputs) == 0 {
		body.WriteString("\nExact successful command text is unavailable in this artifact. Display-normalized commands are deliberately not republished as shell because flattened whitespace can change command separators or quoted arguments.\n")
		return body.String()
	}
	commands, omitted := selectPublishEvidenceCommands(inputs)
	body.WriteString("\nSuccessful test commands (exact bash input, included because publish used `--include-evidence`):\n\n")
	for i, command := range commands {
		if i != 0 {
			body.WriteString("\n")
		}
		body.WriteString(markdownShellFence(command))
	}
	if unavailable := successfulEvidenceCount(artifact) - len(inputs); unavailable > 0 {
		fmt.Fprintf(&body, "\n%d successful command(s) predate exact-input preservation and are not republished as shell; the digest above covers the complete local artifact.\n", unavailable)
	}
	if omitted != 0 {
		fmt.Fprintf(&body, "\n%d successful command(s) omitted to keep the pull request body bounded; the digest above covers the complete local artifact.\n", omitted)
	}
	body.WriteString("\nShell output and assistant prose are not included.\n")
	return body.String()
}

const (
	publishEvidenceCommandLimit = 50
	// The byte budget is deliberately far below GitHub's pull-request body limit.
	// It leaves room for the summary and metadata while preserving whole exact
	// commands: truncating one command would create evidence which was never
	// executed, whereas omission plus the complete-artifact digest stays truthful.
	publishEvidenceByteBudget = 16000
)

// successfulEvidenceCount counts distinct exact successful commands and then
// adds display-only legacy successes which those details do not represent.
// Display normalization intentionally collapses whitespace even inside quotes,
// so counting only the display list can report one success while exact
// publication shows two different shell programs. A mixed artifact can occur
// when an older invocation predates exact-input preservation and a resumed
// invocation records the first exact detail; dropping either side would
// understate the durable evidence. If a legacy display string collides with a
// newer detail's display string the exact legacy spelling is unrecoverable, so
// representing it by that detail is the only truthful approximation available.
func successfulEvidenceCount(artifact issueEvidenceArtifact) int {
	return evidenceCountWithExactDetails(artifact.SuccessfulCommands, artifact.SuccessfulCommandDetails)
}

// attemptedEvidenceCount uses successful exact details as the only available
// evidence that two display-normalized spellings were distinct shell programs.
// Failed attempts have no exact-detail list in the v0 artifact, so their
// display-only collisions remain undercounted; preserving every failed input
// would significantly expand the local artifact for no publication benefit.
func attemptedEvidenceCount(artifact issueEvidenceArtifact) int {
	return evidenceCountWithExactDetails(artifact.AttemptedCommands, artifact.SuccessfulCommandDetails)
}

func evidenceCountWithExactDetails(displayCommands []string, details []codereval.TestCommandEvidence) int {
	if len(details) == 0 {
		return len(displayCommands)
	}
	represented := make(map[string]bool, len(details))
	for _, detail := range details {
		represented[detail.Display] = true
	}
	count := len(details)
	for _, command := range displayCommands {
		if !represented[command] {
			count++
		}
	}
	return count
}

// exactSuccessfulEvidenceInputs returns the republishable command spellings.
// Artifacts written before exact-input preservation have only display-normalized
// commands; those strings remain useful for local counts but must never be
// presented as executable shell because newline separators and quoted whitespace
// have already been lost.
func exactSuccessfulEvidenceInputs(artifact issueEvidenceArtifact) []string {
	inputs := make([]string, 0, len(artifact.SuccessfulCommandDetails))
	for _, detail := range artifact.SuccessfulCommandDetails {
		if detail.Input != "" {
			inputs = append(inputs, detail.Input)
		}
	}
	return inputs
}

// selectPublishEvidenceCommands chooses whole commands under both count and
// byte budgets. Oversized commands are skipped individually so one generated
// test-selection list cannot hide every later small command; the omission count
// makes the incompleteness explicit in the pull request body.
func selectPublishEvidenceCommands(inputs []string) ([]string, int) {
	commands := make([]string, 0, min(len(inputs), publishEvidenceCommandLimit))
	omitted := 0
	used := 0
	for i, input := range inputs {
		if i >= publishEvidenceCommandLimit {
			omitted += len(inputs) - i
			break
		}
		cost := len(input) + 1
		if cost > publishEvidenceByteBudget || used+cost > publishEvidenceByteBudget {
			omitted++
			continue
		}
		used += cost
		commands = append(commands, input)
	}
	return commands, omitted
}

// markdownShellFence chooses a fence longer than any backtick run in one exact
// invocation. Each invocation gets its own fence: multiline inputs concatenated
// in one fence would otherwise look like one shell script, letting a directory
// change from the first invocation affect the second when a reviewer copies it.
func markdownShellFence(command string) string {
	longest := 0
	run := 0
	for _, r := range command {
		if r == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	width := longest + 1
	if width < 3 {
		width = 3
	}
	fence := strings.Repeat("`", width)
	return fence + "sh\n" + command + "\n" + fence + "\n"
}

func singleLine(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsControl(r)
	}), " ")
}

func truncateRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit-1]) + "…"
}

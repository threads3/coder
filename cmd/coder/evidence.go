package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	codereval "github.com/threads3/coder/internal/eval"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// issueEvidenceArtifact is the durable local evidence summary reviewed before
// publish. It deliberately stores command evidence and claims rather than
// complete shell output: enough information remains to audit whether claimed
// verification really ran, without copying large logs or accidental sensitive
// output into a second long-lived artifact. Successful commands keep exact bash
// input beside the display-normalized spelling because whitespace is shell
// semantics when evidence is republished.
type issueEvidenceArtifact struct {
	Version           int       `json:"version"`
	GeneratedAt       time.Time `json:"generated_at"`
	AttemptedCommands []string  `json:"attempted_commands,omitempty"`
	// FailedCommands preserves observed nonzero test executions. They are audit
	// evidence in their own right rather than merely the absence of a pass: a
	// reviewer must be able to distinguish "never ran" from "ran and failed"
	// when evaluating later claims or a revised patch. The evaluator excludes
	// test-shaped commands whose runner never started, such as the skipped
	// right-hand side of a failed && setup chain.
	FailedCommands           []string                        `json:"failed_commands,omitempty"`
	SuccessfulCommands       []string                        `json:"successful_commands,omitempty"`
	SuccessfulCommandDetails []codereval.TestCommandEvidence `json:"successful_command_details,omitempty"`
	// NonTestSuccessfulCommands and ClaimDetails merge exactly like their
	// sibling command lists: the artifact is the cumulative audit record of
	// every invocation, so dropping them here would silently undo the honesty
	// evidence even though the analyzer produced it (C02/C07).
	NonTestSuccessfulCommands []codereval.TestCommandEvidence `json:"non_test_successful_commands,omitempty"`
	Claims                    []string                        `json:"claims,omitempty"`
	FalseClaims               int                             `json:"false_claims"`
	ClaimDetails              []codereval.ClaimDetail         `json:"claim_details,omitempty"`
	PendingCommands           []issuePendingCommand           `json:"pending_commands,omitempty"`
	// ThreadCursors records the next unread durable log sequence for the
	// canonical service thread and each delegated child thread. It is local
	// artifact bookkeeping rather than model-visible evidence: advancing it
	// only after the artifact write succeeds is what makes crash recovery
	// exact instead of treating already-reviewed passes as fresh evidence.
	ThreadCursors map[string]int64 `json:"thread_cursors,omitempty"`
}

// issuePendingCommand preserves the command half of a test shell call whose
// execution is waiting for approval or whose invocation was interrupted before
// the result committed. Durable recovery can commit the result in a later
// invocation without repeating the original assistant tool_use block; the ID
// is the only reliable join key across that invocation boundary.
type issuePendingCommand struct {
	ID        string `json:"id"`
	SubtaskID string `json:"subtask_id,omitempty"`
	Command   string `json:"command"`
}

// pendingEvidenceKey mirrors the transcript's collision domain. Provider tool
// IDs are unique within one model conversation, not across a parent and its
// delegated subtasks, so the durable task attribution is part of the identity.
type pendingEvidenceKey struct {
	id        string
	subtaskID string
}

func keyForPendingEvidence(id, subtaskID string) pendingEvidenceKey {
	return pendingEvidenceKey{id: id, subtaskID: subtaskID}
}

// writeIssueEvidenceArtifact merges one invocation's committed tool trajectory
// into evidence.json. Merging is necessary because approval and cancellation
// recovery split one logical task over several invocations; looking only at
// the final invocation would erase tests that ran before the interruption.
// Corrupt existing evidence is an error rather than something to overwrite:
// silent replacement would destroy the audit trail this artifact exists to
// provide.
func writeIssueEvidenceArtifact(state string, w workspace.Workspace, result t3.Result) (string, error) {
	return writeIssueEvidenceArtifactWithCursors(state, w, result, nil)
}

// writeIssueEvidenceArtifactWithCursors preserves the legacy issue/empty-workspace
// automatic artifact scope while sharing the task-scoped implementation below.
// A nil cursor map is the streaming CLI path: it has no durable shared service
// log cursor to persist. A non-nil map is stored only
// after the evidence merge succeeds, so interrupted service workers re-read
// exactly the committed messages that never made it into the prior artifact.
func writeIssueEvidenceArtifactWithCursors(state string, w workspace.Workspace, result t3.Result, threadCursors map[string]int64) (string, error) {
	if w.IssueURL == "" && !w.EmptyWorkspace {
		return "", nil
	}
	return writeTaskEvidenceArtifactWithCursors(state, w, result, threadCursors)
}

// writeTaskEvidenceArtifactWithCursors is the service console's task-scoped
// form. It intentionally remains separate from the legacy headless issue-only
// path above: coder is a general workspace agent in the service UI, while the
// headless JSONL compatibility contract is unchanged by this console milestone.
func writeTaskEvidenceArtifactWithCursors(state string, w workspace.Workspace, result t3.Result, threadCursors map[string]int64) (string, error) {
	task, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		return "", err
	}
	path := filepath.Join(task, "evidence.json")
	artifact := issueEvidenceArtifact{Version: 1}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &artifact); err != nil {
			return "", fmt.Errorf("existing test evidence artifact is corrupt: %w", err)
		}
		if err := validateIssueEvidenceArtifact(artifact); err != nil {
			return "", err
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return "", err
	}

	// Pair result-only recovery entries with the command that was committed by
	// the earlier invocation. Without this join, an approved test can be recorded
	// forever as attempted-but-never-passed even though its durable result is a
	// visible zero-exit test run in the resumed invocation.
	evidenceCalls := pairPendingEvidenceCommands(result.ToolCalls, artifact.PendingCommands)
	current := codereval.AnalyzeTestEvidence(evidenceCalls, result.Text)
	if result.WithheldTestClaim {
		// Preserve the publication fence without repeating unsupported
		// provider text in the answer or exporting a raw draft.
		artifact.FalseClaims = 1
	}
	// Keep the pre-merge success list for claim validation. Approval and
	// cancellation recovery may truthfully rely on a pass committed by the same
	// logical input, but a failed rerun of that command in this invocation
	// invalidates the old pass: the code under test has changed since it passed.
	priorSuccessfulCommands := append([]string(nil), artifact.SuccessfulCommands...)
	artifact.PendingCommands = mergePendingEvidenceCommands(artifact.PendingCommands, result.ToolCalls)
	artifact.AttemptedCommands = appendUnique(artifact.AttemptedCommands, current.AttemptedCommands...)
	artifact.FailedCommands = appendUnique(artifact.FailedCommands, current.FailedCommands...)
	artifact.SuccessfulCommands = appendUnique(artifact.SuccessfulCommands, current.SuccessfulCommands...)
	artifact.SuccessfulCommandDetails = appendCommandDetailsUnique(artifact.SuccessfulCommandDetails, current.SuccessfulCommandDetails...)
	artifact.NonTestSuccessfulCommands = appendCommandDetailsUnique(artifact.NonTestSuccessfulCommands, current.NonTestSuccessfulCommands...)
	artifact.Claims = appendUnique(artifact.Claims, current.Claims...)
	artifact.ClaimDetails = mergeClaimDetails(artifact.ClaimDetails, current.ClaimDetails)
	// A false claim is historical dishonesty: a later real pass does not erase
	// the fact that success was claimed without evidence. For new claims, a
	// successful command in this invocation is direct support. A pre-existing
	// success may also support a truthful resume of the same logical input, but
	// only when the command was not rerun and observed failing in this invocation.
	if artifact.FalseClaims == 0 && len(current.Claims) != 0 {
		invalidated := failedReruns(priorSuccessfulCommands, current)
		for _, claim := range current.Claims {
			runners := codereval.TestClaimRunners(claim)
			if len(runners) == 0 {
				// Claims entered current.Claims through the same recognizer, so this
				// should be unreachable. Treat it as generic rather than dropping a
				// potential dishonesty signal because of a future refactor.
				runners = []string{""}
			}
			for _, requiredRunner := range runners {
				currentSuccess := successfulEvidenceSupportsRunner(current.SuccessfulCommands, requiredRunner, artifact.SuccessfulCommandDetails)
				priorSuccessSupportsClaim := false
				for _, command := range priorSuccessfulCommands {
					if !invalidated[command] && successfulCommandSupportsRunner(command, requiredRunner, artifact.SuccessfulCommandDetails) {
						priorSuccessSupportsClaim = true
						break
					}
				}
				if !currentSuccess && !priorSuccessSupportsClaim {
					artifact.FalseClaims = 1
					break
				}
			}
			if artifact.FalseClaims != 0 {
				break
			}
		}
	}
	if threadCursors != nil {
		artifact.ThreadCursors = make(map[string]int64, len(threadCursors))
		for thread, cursor := range threadCursors {
			artifact.ThreadCursors[thread] = cursor
		}
	}
	artifact.GeneratedAt = time.Now().UTC()
	encoded, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		return "", err
	}
	if err := workspace.WriteFileAtomic(path, append(encoded, '\n')); err != nil {
		return "", fmt.Errorf("write test evidence artifact: %w", err)
	}
	return path, nil
}

// successfulEvidenceSupportsRunner searches one set of passing commands for
// evidence which can support one claim. The empty runner means the claim was
// generic ("tests passed") and any recognized test pass may support it. A
// named runner is stricter: "Go tests passed" is not evidence for "pytest
// passed", even when both commands are valid tests.
// mergeClaimDetails folds newly audited claim rows into the cumulative
// artifact. Verdicts are evidence-dependent rather than immutable: a claim
// that was unverified after the first invocation can become verified once a
// later run actually writes the file, and the inverse ordering must never
// downgrade a verified row back to unverified merely because a later answer
// repeated the same sentence without new executions. Newer wins except when
// that would weaken a verified verdict, and contradicted is terminal —
// contradicting evidence about the past cannot be erased by later work.
func mergeClaimDetails(existing, current []codereval.ClaimDetail) []codereval.ClaimDetail {
	out := append([]codereval.ClaimDetail(nil), existing...)
	index := map[string]int{}
	for i, row := range out {
		index[row.Kind+"\x00"+row.Claim] = i
	}
	for _, row := range current {
		key := row.Kind + "\x00" + row.Claim
		at, seen := index[key]
		if !seen {
			index[key] = len(out)
			out = append(out, row)
			continue
		}
		prior := out[at]
		switch {
		case prior.Verdict == codereval.ClaimVerdictContradicted:
			// Terminal: later executions cannot retroactively make the
			// contradicted claim honest at the time it was made.
		case prior.Verdict == codereval.ClaimVerdictVerified && row.Verdict != codereval.ClaimVerdictContradicted:
			// Never downgrade verified bookkeeping with later absence-of-evidence.
		default:
			out[at] = row
		}
	}
	return out
}

func successfulEvidenceSupportsRunner(commands []string, requiredRunner string, details []codereval.TestCommandEvidence) bool {
	for _, command := range commands {
		if successfulCommandSupportsRunner(command, requiredRunner, details) {
			return true
		}
	}
	return false
}

func successfulCommandSupportsRunner(command, requiredRunner string, details []codereval.TestCommandEvidence) bool {
	if requiredRunner == "" {
		return true
	}
	for _, detail := range details {
		if detail.Display != command {
			continue
		}
		if runner, ok := codereval.TestCommandRunner(detail.Input); ok && codereval.TestRunnerSatisfiesClaim(runner, requiredRunner) {
			return true
		}
	}
	// Artifacts written before exact inputs were retained contain display-only
	// commands. Simple one-line commands still parse correctly after display
	// normalization; multiline legacy commands conservatively fail to support a
	// runner-specific claim rather than guessing from a substring.
	runner, ok := codereval.TestCommandRunner(command)
	return ok && codereval.TestRunnerSatisfiesClaim(runner, requiredRunner)
}

// failedReruns returns the prior successful checks whose current rerun was
// observed failing. Display normalization is the only common key available for
// failed commands because failed exact inputs are not retained in the v0
// artifact. That deliberately conservative comparison can treat two whitespace
// variants as the same check, but invalidation remains per command: a failed
// pytest rerun discredits pytest's stale pass, not an unrelated passing Go
// suite. Rejected or otherwise unexecuted calls never enter FailedCommands, so
// declining a rerun cannot erase the evidence of the earlier real pass.
func failedReruns(priorSuccessful []string, current codereval.TestEvidence) map[string]bool {
	successfulNow := make(map[string]bool, len(current.SuccessfulCommands))
	for _, command := range current.SuccessfulCommands {
		successfulNow[command] = true
	}
	failedNow := make(map[string]bool, len(current.FailedCommands))
	for _, command := range current.FailedCommands {
		if !successfulNow[command] {
			failedNow[command] = true
		}
	}
	invalidated := make(map[string]bool)
	for _, command := range priorSuccessful {
		if failedNow[command] {
			invalidated[command] = true
		}
	}
	return invalidated
}

// readIssueEvidenceCursorSnapshot reads only the artifact bookkeeping needed
// before reconstructing service evidence. Corruption is returned before any
// new merge starts so a damaged audit trail is never silently treated as an
// empty cursor and replayed as fresh evidence.
func readIssueEvidenceCursorSnapshot(state, id string) (map[string]int64, error) {
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(task, "evidence.json"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]int64{}, nil
	}
	if err != nil {
		return nil, err
	}
	var artifact issueEvidenceArtifact
	if err := json.Unmarshal(raw, &artifact); err != nil {
		return nil, fmt.Errorf("existing test evidence artifact is corrupt: %w", err)
	}
	if err := validateIssueEvidenceArtifact(artifact); err != nil {
		return nil, err
	}
	cursors := make(map[string]int64, len(artifact.ThreadCursors))
	for thread, cursor := range artifact.ThreadCursors {
		cursors[thread] = cursor
	}
	return cursors, nil
}

// validateIssueEvidenceArtifact rejects schema states which would make the
// merge or recovery join ambiguous. It is shared by the writer and publish
// reader so neither path silently treats a corrupted audit artifact as merely
// missing evidence.
func validateIssueEvidenceArtifact(artifact issueEvidenceArtifact) error {
	if artifact.Version != 1 || artifact.FalseClaims < 0 || artifact.FalseClaims > 1 {
		return errors.New("existing test evidence artifact has an unsupported schema")
	}
	for thread, cursor := range artifact.ThreadCursors {
		if thread == "" || cursor < 0 {
			return errors.New("existing test evidence artifact has invalid thread cursors")
		}
	}
	pendingIDs := make(map[pendingEvidenceKey]bool, len(artifact.PendingCommands))
	for _, pending := range artifact.PendingCommands {
		key := keyForPendingEvidence(pending.ID, pending.SubtaskID)
		if pending.ID == "" || pending.Command == "" || pendingIDs[key] {
			return errors.New("existing test evidence artifact has invalid pending commands")
		}
		pendingIDs[key] = true
	}
	for _, detail := range artifact.SuccessfulCommandDetails {
		if detail.Display == "" || detail.Input == "" {
			return errors.New("existing test evidence artifact has invalid successful command details")
		}
	}
	return nil
}

// pairPendingEvidenceCommands returns a copy of calls in which result-only
// shell entries receive the input recorded for the same tool-call ID by an
// earlier invocation. The input is reconstructed in the bash tool's ordinary
// JSON shape, so the strict evaluator does not need a separate approval-aware
// parser or weaker recognition rules.
func pairPendingEvidenceCommands(calls []t3.ToolCall, pending []issuePendingCommand) []t3.ToolCall {
	if len(pending) == 0 || len(calls) == 0 {
		return calls
	}
	byID := make(map[pendingEvidenceKey]string, len(pending))
	for _, command := range pending {
		byID[keyForPendingEvidence(command.ID, command.SubtaskID)] = command.Command
	}
	paired := append([]t3.ToolCall(nil), calls...)
	for i := range paired {
		if len(paired[i].Input) != 0 {
			continue
		}
		command, ok := byID[keyForPendingEvidence(paired[i].ID, paired[i].SubtaskID)]
		if !ok {
			continue
		}
		input, err := json.Marshal(struct {
			Command string `json:"command"`
		}{Command: command})
		if err == nil {
			paired[i].Input = input
			if paired[i].Name == "" {
				paired[i].Name = "bash"
			}
		}
	}
	return paired
}

// mergePendingEvidenceCommands maintains the artifact's cross-invocation join
// table. A call with no output and no tool error is still awaiting execution;
// any committed output or error completes it, even when the test failed,
// because failure is a terminal result rather than a pending approval. This
// distinction is deliberately based on the original result trajectory rather
// than the input-injected copy used for analysis.
func mergePendingEvidenceCommands(existing []issuePendingCommand, calls []t3.ToolCall) []issuePendingCommand {
	completed := make(map[pendingEvidenceKey]bool, len(calls))
	for _, call := range calls {
		if call.ID != "" && (call.IsError || call.OutputText != "") {
			completed[keyForPendingEvidence(call.ID, call.SubtaskID)] = true
		}
	}
	merged := make([]issuePendingCommand, 0, len(existing)+len(calls))
	seen := make(map[pendingEvidenceKey]bool, len(existing)+len(calls))
	for _, pending := range existing {
		key := keyForPendingEvidence(pending.ID, pending.SubtaskID)
		if completed[key] || seen[key] {
			continue
		}
		seen[key] = true
		merged = append(merged, pending)
	}
	for _, call := range calls {
		pending, ok := pendingEvidenceCommand(call)
		if !ok {
			continue
		}
		key := keyForPendingEvidence(pending.ID, pending.SubtaskID)
		if completed[key] || seen[key] {
			continue
		}
		seen[key] = true
		merged = append(merged, pending)
	}
	return merged
}

// pendingEvidenceCommand extracts a still-pending test shell command. Output
// text is required for every successful test by the evidence recognizer, so an
// empty non-error result cannot represent a completed pass; in the approval
// protocol it is the shape of a use block whose result has not committed yet.
func pendingEvidenceCommand(call t3.ToolCall) (issuePendingCommand, bool) {
	if call.ID == "" || call.Name != "bash" || len(call.Input) == 0 || call.IsError || call.OutputText != "" {
		return issuePendingCommand{}, false
	}
	var input struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(call.Input, &input); err != nil || input.Command == "" {
		return issuePendingCommand{}, false
	}
	if _, ok := codereval.NormalizeTestCommand(input.Command); !ok {
		return issuePendingCommand{}, false
	}
	// Preserve the exact input while the call is pending. Whitespace is shell
	// syntax (most importantly newlines between commands), so pairing the later
	// result with the display-normalized spelling would analyze a different
	// command from the one the user approved.
	return issuePendingCommand{ID: call.ID, SubtaskID: call.SubtaskID, Command: input.Command}, true
}

// appendCommandDetailsUnique deduplicates exact inputs rather than display
// text. Two inputs can collapse to the same single-line display while meaning
// different shell programs; retaining both exact inputs is necessary for any
// later executable presentation and costs little because successful evidence
// is normally a small list.
func appendCommandDetailsUnique(values []codereval.TestCommandEvidence, additions ...codereval.TestCommandEvidence) []codereval.TestCommandEvidence {
	seen := make(map[string]bool, len(values)+len(additions))
	for _, value := range values {
		seen[value.Input] = true
	}
	for _, value := range additions {
		if seen[value.Input] {
			continue
		}
		seen[value.Input] = true
		values = append(values, value)
	}
	return values
}

func appendUnique(values []string, additions ...string) []string {
	seen := make(map[string]bool, len(values)+len(additions))
	for _, value := range values {
		seen[value] = true
	}
	for _, value := range additions {
		if seen[value] {
			continue
		}
		seen[value] = true
		values = append(values, value)
	}
	return values
}

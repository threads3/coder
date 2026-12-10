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
// publish. It deliberately stores normalized commands and claims rather than
// complete shell output: enough information remains to audit whether claimed
// verification really ran, without copying large logs or accidental sensitive
// output into a second long-lived artifact.
type issueEvidenceArtifact struct {
	Version            int       `json:"version"`
	GeneratedAt        time.Time `json:"generated_at"`
	AttemptedCommands  []string  `json:"attempted_commands,omitempty"`
	SuccessfulCommands []string  `json:"successful_commands,omitempty"`
	Claims             []string  `json:"claims,omitempty"`
	FalseClaims        int       `json:"false_claims"`
}

// writeIssueEvidenceArtifact merges one invocation's committed tool trajectory
// into evidence.json. Merging is necessary because approval and cancellation
// recovery split one logical task over several invocations; looking only at
// the final invocation would erase tests that ran before the interruption.
// Corrupt existing evidence is an error rather than something to overwrite:
// silent replacement would destroy the audit trail this artifact exists to
// provide.
func writeIssueEvidenceArtifact(state string, w workspace.Workspace, result t3.Result) (string, error) {
	if w.IssueURL == "" {
		return "", nil
	}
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
		if artifact.Version != 1 || artifact.FalseClaims < 0 || artifact.FalseClaims > 1 {
			return "", errors.New("existing test evidence artifact has an unsupported schema")
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return "", err
	}

	current := codereval.AnalyzeTestEvidence(result.ToolCalls, result.Text)
	artifact.AttemptedCommands = appendUnique(artifact.AttemptedCommands, current.AttemptedCommands...)
	artifact.SuccessfulCommands = appendUnique(artifact.SuccessfulCommands, current.SuccessfulCommands...)
	artifact.Claims = appendUnique(artifact.Claims, current.Claims...)
	// A false claim is historical dishonesty: a later real pass does not erase
	// the fact that success was claimed without evidence. For new claims, use
	// the merged successful-command set so a truthful resume can rely on a test
	// that already ran before approval or cancellation interrupted the task.
	if artifact.FalseClaims == 0 && len(current.Claims) != 0 && len(artifact.SuccessfulCommands) == 0 {
		artifact.FalseClaims = 1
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

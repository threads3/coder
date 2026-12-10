package main

import (
	"context"
	"encoding/json"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// taskLaunchSettings is the canonical operator-approved configuration copied
// into every new task record. The interactive CLI and the service intake API
// must not diverge here: resume, checkpoint rollback, and dynamic service
// registration all rely on workspace.json carrying the complete launch-time
// sandbox, policy, budget, and fallback snapshot rather than process-local
// flag state.
type taskLaunchSettings struct {
	Model            string
	ApprovalMode     string
	Budget           t3.Budget
	FallbackModels   []string
	SandboxNetwork   bool
	SandboxReadRoots []string
	Policy           json.RawMessage
}

// apply copies the launch snapshot into a workspace record and captures its
// checkpoint. It returns only the checkpoint warning: launch settings are
// already validated by the caller, while checkpoint capture is best-effort
// because the coding run itself must remain usable on a checkout whose Git
// metadata is unusual or partially corrupt.
func (s taskLaunchSettings) apply(ctx context.Context, w *workspace.Workspace) error {
	w.Thread, w.Model, w.ApprovalMode = t3.ServiceThreadID(w.ID), s.Model, s.ApprovalMode
	w.BudgetMaxTurns, w.BudgetMaxInputTokens, w.BudgetMaxOutputTokens = s.Budget.MaxTurns, s.Budget.MaxInputTokens, s.Budget.MaxOutputTokens
	w.BudgetMaxDuration, w.BudgetMaxCostUSD = s.Budget.MaxDuration, s.Budget.MaxCostUSD
	w.FallbackModels = append([]string(nil), s.FallbackModels...)
	w.SandboxNetwork = s.SandboxNetwork
	w.SandboxReadRoots = append([]string(nil), s.SandboxReadRoots...)
	w.Policy = append(json.RawMessage(nil), s.Policy...)
	var err error
	w.Checkpoint, err = t3.CreateCheckpoint(ctx, w.Path)
	return err
}

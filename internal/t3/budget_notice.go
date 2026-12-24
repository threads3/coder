package t3

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/log"
)

// The notice is advisory. Only deep.Budget can force a tool-free wrap-up.
// Keep the instruction stable across near-limit calls instead of varying a
// cache-sensitive system prompt with every new token count.
const nearLimitGuidance = `
Run limit approaching. Prioritize any missing requested deliverable now. Use existing evidence and finish the essential checks with the fewest safe actions. Skip duplicate reads, optional exploration and speculative refinements. If the work is verified, give the final answer. If it is incomplete, name what is saved, what is missing and which checks remain. Keep all approval, safety and verification requirements.`

type budgetSnapshot struct {
	Reason string  `json:"reason"`
	Used   float64 `json:"used"`
	Limit  float64 `json:"limit"`
}

var budgetNotice = log.Register[budgetSnapshot]("coder.budget_notice", func(d budgetSnapshot) error {
	switch d.Reason {
	case "turns", "input_tokens", "output_tokens", "duration_seconds", "cost_usd":
	default:
		return fmt.Errorf("unknown run resource %q", d.Reason)
	}
	if !(d.Used > 0 && d.Used < d.Limit) || math.IsInf(d.Limit, 0) {
		return fmt.Errorf("invalid budget snapshot %v/%v", d.Used, d.Limit)
	}
	return nil
})

// closestLimit uses only measured pre-call usage, never a token estimate.
// A remaining turn can still use tools. The tool-free limit is separate.
func closestLimit(c Budget, u deep.BudgetUsage, now time.Time) (budgetSnapshot, bool) {
	var best budgetSnapshot
	if u.Turns == 0 {
		return best, false
	}
	resources := []budgetSnapshot{
		{"turns", float64(u.Turns), float64(c.MaxTurns)},
		{"input_tokens", float64(u.InputTokens), float64(c.MaxInputTokens)},
		{"output_tokens", float64(u.OutputTokens), float64(c.MaxOutputTokens)},
		{"cost_usd", u.CostUSD, c.MaxCostUSD},
	}
	if !u.StartedAt.IsZero() {
		resources = append(resources, budgetSnapshot{"duration_seconds", now.Sub(u.StartedAt).Seconds(), c.MaxDuration.Seconds()})
	}
	for _, s := range resources {
		if s.Limit <= 0 || s.Used <= 0 || math.IsNaN(s.Used) {
			continue
		}
		if s.Used >= s.Limit {
			return budgetSnapshot{}, false
		}
		if s.Used/s.Limit < 0.75 && !(s.Reason == "turns" && c.MaxTurns-u.Turns == 1) {
			continue
		}
		if best.Limit == 0 || s.Used/s.Limit > best.Used/best.Limit {
			best = s
		}
	}
	return best, best.Limit > 0
}

func budgetGuidance(limits Budget) agent.Middleware {
	return agent.MiddlewareFuncs("coder_budget_guidance", agent.MiddlewareOptions{
		WrapModel: func(next agent.ModelHandler) agent.ModelHandler {
			return func(ctx context.Context, req *agent.ModelRequest) (*agent.ModelResponse, error) {
				usage, ok := deep.BudgetUsageOf(ctx)
				if !ok || len(req.Tools) == 0 || req.ToolChoice == "none" {
					return next(ctx, req)
				}
				snapshot, near := closestLimit(limits, usage, time.Now())
				if !near {
					return next(ctx, req)
				}
				entry, err := budgetNotice.New(snapshot)
				if err != nil {
					return nil, err
				}
				cp := *req
				cp.System += nearLimitGuidance
				resp, err := next(ctx, &cp)
				if err != nil || resp == nil || resp.Retry {
					return resp, err
				}
				resp.Entries = append(resp.Entries, entry)
				return resp, nil
			}
		},
	})
}

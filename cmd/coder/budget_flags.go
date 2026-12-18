package main

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/threads3/coder/internal/t3"
)

// modelListFlag collects repeated --fallback-model flags. Commas are accepted
// as a convenience for scripts, but repetition remains the canonical shell-safe
// form because model aliases never contain whitespace or commas.
type modelListFlag []string

func (m *modelListFlag) String() string { return strings.Join(*m, ",") }

func (m *modelListFlag) Set(value string) error {
	for part := range strings.SplitSeq(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*m = append(*m, part)
		}
	}
	return nil
}

// budgetFlags groups the run-governance flags shared by the normal CLI and
// the eval command. Keeping parsing in one place prevents the benchmark from
// drifting away from the product semantics it is supposed to measure.
type budgetFlags struct {
	maxTurns        int
	maxInputTokens  int
	maxOutputTokens int
	maxDuration     time.Duration
	maxCostUSD      float64
	fallbackModels  modelListFlag
}

func addBudgetFlags(flags *flag.FlagSet) *budgetFlags {
	b := &budgetFlags{}
	flags.IntVar(&b.maxTurns, "max-turns", 0, "maximum model calls per user run (0: unlimited)")
	flags.IntVar(&b.maxInputTokens, "max-input-tokens", 0, "maximum cumulative input tokens per user run (0: unlimited)")
	flags.IntVar(&b.maxOutputTokens, "max-output-tokens", 0, "maximum cumulative output tokens per user run (0: unlimited)")
	flags.DurationVar(&b.maxDuration, "max-duration", 0, "maximum wall-clock duration per user run (0: unlimited)")
	flags.Float64Var(&b.maxCostUSD, "max-cost-usd", 0, "maximum catalog-estimated model cost per user run in USD (0: unlimited)")
	flags.Var(&b.fallbackModels, "fallback-model", "fallback provider:model; repeat or comma-separate to order candidates")
	return b
}

// config validates and canonicalizes the flag values. Provider resolution is
// part of canonicalization because aliases such as "openai" have a default
// model; storing the resolved form in workspace.json makes resume behavior
// explicit instead of depending on a future default-model change.
// configDir threads operator model configuration into fallback validation so
// a key-requiring provider passes here with the same credentials execution
// will actually use; entry points derive it from their state directory.
func (b *budgetFlags) config(configDir string) (t3.Budget, []string, error) {
	budget := t3.Budget{
		MaxTurns:        b.maxTurns,
		MaxInputTokens:  b.maxInputTokens,
		MaxOutputTokens: b.maxOutputTokens,
		MaxDuration:     b.maxDuration,
		MaxCostUSD:      b.maxCostUSD,
	}
	if err := t3.ValidateBudget(budget); err != nil {
		return t3.Budget{}, nil, err
	}
	fallbacks := make([]string, 0, len(b.fallbackModels))
	for _, spec := range b.fallbackModels {
		resolved, err := t3.ResolveModelWithConfig(configDir, spec)
		if err != nil {
			return t3.Budget{}, nil, fmt.Errorf("fallback model %q: %w", spec, err)
		}
		fallbacks = append(fallbacks, resolved)
	}
	return budget, fallbacks, nil
}

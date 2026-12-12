package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func printNestedApprovals(w io.Writer, indent string, options map[string]t3.ApprovalOption) {
	for _, key := range slices.Sorted(maps.Keys(options)) {
		option := options[key]
		fmt.Fprintf(w, "%s%s (%s)\n", indent, option.Tool, key)
		printNestedApprovals(w, indent+"  ", option.Nested)
	}
}

func resumeCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("coder resume", flag.ContinueOnError)
	flags.SetOutput(stderr)
	id := flags.String("task", "", "task ID")
	answers := flags.String("answers", "", "JSON object of decisions keyed by pending approval or turn-checkpoint key; omit to list pending checkpoints")
	output := flags.String("output", "text", "output format: text or jsonl")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int { return commandError(ctx, stderr, err) }
	if *id == "" || flags.NArg() > 0 || (*output != "text" && *output != "jsonl") {
		return fail(errors.New("usage: coder resume --task <id> [--answers <json>] [--output text|jsonl]"))
	}
	state, err := workspace.StateDir()
	if err != nil {
		return fail(err)
	}
	unlock, err := workspace.Lock(ctx, state, *id)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	w, err := workspace.Open(ctx, state, *id)
	if err != nil {
		return fail(err)
	}
	if w.Thread == "" || w.ApprovalMode == "" || w.Model == "" {
		return fail(errors.New("task does not have recorded session settings"))
	}
	if err := validateLocalWorkspaceRouting(ctx, state, w); err != nil {
		return fail(err)
	}
	cfg, err := taskConfig(state, w)
	if err != nil {
		return fail(err)
	}
	return runHeadless(ctx, w, cfg, state, *output == "jsonl", *answers != "", stdout, stderr, func(s t3.Session, emit func(t3.Event) error) (t3.Result, error) {
		return s.Resume(ctx, w.Thread, *answers, emit)
	})
}

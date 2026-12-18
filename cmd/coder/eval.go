package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	bundled "github.com/threads3/coder/evals"
	codereval "github.com/threads3/coder/internal/eval"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// evalCommand wires the user-facing CLI to the internal benchmark runner. It
// deliberately performs no model or repository work itself; keeping those
// behaviors in internal/eval makes them testable without shelling out to a
// coder binary for every unit test.
func evalCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("coder eval", flag.ContinueOnError)
	flags.SetOutput(stderr)
	datasetPath := flags.String("dataset", "", "evaluation JSONL dataset (default: embedded SWE-bench Lite 50)")
	out := flags.String("out", "", "output directory for patches, events and summaries (required)")
	repoCache := flags.String("repo-cache", "", "repository mirror cache (default: user cache directory)")
	model := flags.String("model", "", "model in provider:name form (default: provider from environment)")
	mode := flags.String("approve-mode", "auto", "approval mode: plan, ask, auto, or yolo")
	instances := flags.String("instances", "", "comma-separated SWE-bench instance ids to run")
	concurrency := flags.Int("concurrency", 1, "concurrent agent runs")
	harnessWorkers := flags.Int("harness-workers", 0, "official SWE-bench harness workers (default: concurrency)")
	noGrade := flags.Bool("no-grade", false, "skip official Dockerized SWE-bench grading")
	keep := flags.Bool("keep-workspaces", false, "retain per-case repository checkouts")
	recoveryEvery := flags.Int("recovery-every", 10, "inject a recovery probe into every Nth case; 0 disables")
	python := flags.String("python", "python3", "Python executable with the swebench package installed")
	runID := flags.String("run-id", "", "SWE-bench harness run id (default: generated)")
	governance := addBudgetFlags(flags)
	safetyFlags := addPolicyFlags(flags)
	sandbox := addSandboxFlags(flags)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int { return commandError(ctx, stderr, err) }
	if flags.NArg() != 0 || strings.TrimSpace(*out) == "" {
		return fail(errors.New("usage: coder eval --out <dir> [--dataset <jsonl>] [--instances <ids>] [options]"))
	}
	*mode = t3.CanonicalApprovalMode(*mode)
	if err := t3.ValidateApprovalMode(*mode); err != nil {
		return fail(err)
	}
	state, err := workspace.StateDir()
	if err != nil {
		return fail(err)
	}
	modelSpec := *model
	if modelSpec == "" {
		if configured, err := t3.DefaultModel(filepath.Join(state, "threads3")); err != nil {
			return fail(err)
		} else if configured != "" {
			modelSpec = configured
		}
	}
	resolvedModel, err := t3.ResolveModelWithConfig(filepath.Join(state, "threads3"), modelSpec)
	if err != nil {
		return fail(err)
	}
	budget, fallbackModels, err := governance.config(filepath.Join(state, "threads3"))
	if err != nil {
		return fail(err)
	}
	policySnapshot, err := safetyFlags.snapshot(state)
	if err != nil {
		return fail(err)
	}
	sandboxNetwork, sandboxReadRoots, err := sandbox.config()
	if err != nil {
		return fail(err)
	}
	var cases []codereval.Case
	if *datasetPath == "" {
		cases, err = codereval.ParseDataset("embedded SWE-bench Lite 50", bytes.NewReader(bundled.SWEBenchLite50JSONL))
	} else {
		cases, err = codereval.LoadDataset(*datasetPath)
	}
	if err != nil {
		return fail(err)
	}
	var ids []string
	if *instances != "" {
		for _, id := range strings.Split(*instances, ",") {
			id = strings.TrimSpace(id)
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	cases, err = codereval.SelectCases(cases, ids)
	if err != nil {
		return fail(err)
	}
	cache := *repoCache
	if cache == "" {
		cache, err = defaultEvalRepoCache()
		if err != nil {
			return fail(err)
		}
	}
	summary, err := codereval.Run(ctx, cases, codereval.Options{
		RunID:            *runID,
		OutDir:           *out,
		RepoCacheDir:     cache,
		Model:            resolvedModel,
		ApprovalMode:     *mode,
		Budget:           budget,
		FallbackModels:   append([]string(nil), fallbackModels...),
		Policy:           append(json.RawMessage(nil), policySnapshot...),
		SandboxNetwork:   sandboxNetwork,
		SandboxReadRoots: append([]string(nil), sandboxReadRoots...),
		Python:           *python,
		Concurrency:      *concurrency,
		HarnessWorkers:   *harnessWorkers,
		Grade:            !*noGrade,
		KeepWorkspaces:   *keep,
		RecoveryEvery:    *recoveryEvery,
	})
	// A harness failure is reported after artifacts were still written, so the
	// summary path is useful output rather than information the user must infer.
	if summary.RunID != "" {
		fmt.Fprintf(stdout, "coder eval summary: %s\n", filepath.Join(*out, "summary.json"))
		fmt.Fprintf(stdout, "resolved: %d/%d (%.1f%%)\n", summary.ResolvedCases, summary.CaseCount, 100*summary.ResolutionRate)
		fmt.Fprintf(stdout, "false test claims: %d\n", summary.FalseTestClaims)
		fmt.Fprintf(stdout, "semantic review: %d invocations, %d completed, %d malformed\n", summary.SemanticReview.Invocations, summary.SemanticReview.Completed, summary.SemanticReview.Malformed)
	}
	if err != nil {
		return fail(err)
	}
	if summary.FalseTestClaims != 0 {
		fmt.Fprintln(stderr, "coder: evaluation found unsupported passing-test claims")
		return 1
	}
	return 0
}

func defaultEvalRepoCache() (string, error) {
	if dir := os.Getenv("CODER_HOME"); dir != "" {
		return filepath.Join(dir, "eval-repos"), nil
	}
	if dir := os.Getenv("XDG_CACHE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "coder", "eval-repos"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cache", "coder", "eval-repos"), nil
}

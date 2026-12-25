package t3

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/threads3/coder/internal/pagecheck"
	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/tool"
)

// A page check ran against an explicit finite input set. After a shell
// command we may reuse observations only when every declared byte still
// matches. Ordinary command results make no such claim about dependencies.
type pageInputs struct {
	Call        string               `json:"call"`
	Digests     map[string]string    `json:"digests"`
	Comparisons []downloadComparison `json:"comparisons,omitempty"`
}

var pageInputLog = log.Register[pageInputs]("coder.page_inputs", nil)

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type downloadComparison struct {
	ID     int    `json:"id"`
	File   string `json:"file"`
	Status string `json:"status"`
	Step   int    `json:"step,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
}

func (f workspaceFiles) rememberPage(ctx context.Context, call string, files map[string][]byte, result string) error {
	rt := agent.RuntimeOf(ctx)
	if rt == nil {
		return nil
	}
	snap := pageInputs{Call: call, Digests: make(map[string]string, len(files))}
	for name, data := range files {
		snap.Digests[name] = digestOf(data)
	}
	if page, ok := (observation{text: result}).pageResult(); ok {
		s, err := projectAcceptance(rt.Entries)
		if err != nil {
			return err
		}
		snap.Comparisons = f.compareDownloads(ctx, s.rows, page)
	}
	return agent.WriteEntries(ctx, pageInputLog.MustNew(snap))
}

// Report a byte comparison as soon as the browser returns, including
// before a budget wrap-up. It proves only what was downloaded at this
// point in time. A later acceptance decision verifies the files again.
func (f workspaceFiles) compareDownloads(ctx context.Context, rows []checkRow, page pageResult) []downloadComparison {
	if len(rows) == 0 || policy.Evaluate(policy.Config{Mode: policy.ModeAutoEdit, Rules: f.rules},
		tool.Spec{Name: checkAcceptance, Effect: tool.EffectReadOnly}, nil, policy.Env{}) != policy.DecisionAllow {
		return nil
	}
	var downloads []pageObservation
	for _, step := range page.Observations {
		if d := step.Download; step.Action == "download" && d != nil && d.Count == 1 && d.Bytes > 0 && len(d.SHA256) == 64 {
			downloads = append(downloads, step)
		}
	}
	if len(downloads) == 0 {
		return nil
	}
	root, err := os.OpenRoot(f.workdir)
	if err != nil {
		return nil
	}
	defer root.Close()
	remaining := 4 * pagecheck.MaxBytes
	var out []downloadComparison
	for i, row := range rows {
		if row.Method != "page" || !csvName(row.ExportFile) || row.Status == "blocked" || ctx.Err() != nil {
			continue
		}
		check := downloadComparison{ID: i + 1, File: row.ExportFile, Status: "unavailable"}
		if raw, err := f.readBytes(root, row.ExportFile, min(remaining, pagecheck.MaxBytes)); err == nil {
			remaining -= len(raw)
			check.Status = "no_match"
			sum := digestOf(raw)
			for _, step := range downloads {
				if step.Download.SHA256 == sum && step.Download.Bytes == len(raw) {
					check.Status, check.Step, check.Bytes = "matched", step.Step, len(raw)
					break
				}
			}
		}
		out = append(out, check)
	}
	return out
}

// Only reopen files through the same policy and descriptor checks that
// guarded the original browser run. An unreadable input is not a match.
// Cache within one comparison, never between calls or turns.
func (f workspaceFiles) pageVerifier(ctx context.Context) func(map[string]string) bool {
	cache := map[string]string{}
	remaining := 4 * pagecheck.MaxBytes
	return func(digests map[string]string) bool {
		if len(digests) == 0 || len(digests) > 13 || ctx.Err() != nil {
			return false
		}
		root, err := os.OpenRoot(f.workdir)
		if err != nil {
			return false
		}
		defer root.Close()
		for name, want := range digests {
			if _, ok := cache[name]; !ok {
				data, err := f.readBytes(root, name, min(remaining, pagecheck.MaxBytes))
				if err != nil {
					return false
				}
				remaining -= len(data)
				cache[name] = digestOf(data)
			}
			if cache[name] != want {
				return false
			}
		}
		return true
	}
}

// Enforce concrete requirements from the original plan even if the model
// later checks only that a button exists. Only use the exact browser results
// it selected for this goal, after checking their current input digests.
// A page can legitimately download both the full file and filtered subsets.
func (r *checkRow) checkPlannedPage(pages []observation, coverage map[string]int) {
	needWidth, needFile := r.Width, r.ExportFile
	needDownload := r.Download && needFile == ""
	if needWidth == 0 && needFile == "" && !needDownload {
		return
	}
	for _, ref := range r.Receipts {
		if ref.Width == needWidth {
			needWidth = 0
		}
		if ref.ExactFile == needFile {
			needFile = ""
		}
	}
	seen := map[[2]string]bool{}
	var lastDownload *receipt
	for _, ev := range pages {
		key := [2]string{ev.entry, ev.call}
		if seen[key] {
			continue
		}
		seen[key] = true
		page, ok := ev.pageResult()
		if !ok {
			r.Status, r.Reason = "failed", "tool_error"
			return
		}
		if needWidth > 0 {
			status, reason := ev.pageAssertion(assertion{Width: needWidth}, "")
			if reason != "width" {
				r.Receipts = append(r.Receipts, receipt{Entry: ev.entry, Call: ev.call, Width: needWidth, Status: status, Issue: reason})
				coverage["width"]++
				if status != "passed" {
					r.Status, r.Reason = status, reason
					return
				}
				needWidth = 0
			}
		}
		for _, step := range page.Observations {
			if step.Action != "download" || step.Download == nil {
				continue
			}
			lastDownload = &receipt{Entry: ev.entry, Call: ev.call, Step: step.Step, Status: "failed", Issue: "different_file", ExactFile: needFile}
			if needDownload {
				for _, ref := range r.Receipts {
					// Preserve legacy checks that asked only for the BOM. A
					// declared content scope needs a sample or full comparison.
					content := ref.Text || ref.ExactFile != "" || ref.BOM && r.ExportScope == ""
					if ref.Entry == ev.entry && ref.Call == ev.call && ref.Step == step.Step && content {
						needDownload = false
						break
					}
				}
			}
			if needFile != "" {
				status, _ := ev.pageAssertion(assertion{Step: step.Step, ExactFile: needFile}, "")
				if status == "passed" {
					r.Receipts = append(r.Receipts, receipt{Entry: ev.entry, Call: ev.call, Step: step.Step, ExactFile: needFile, Status: status})
					coverage["exact_file"]++
					needFile = ""
				}
			}
		}
	}
	switch {
	case needWidth > 0:
		r.Status, r.Reason = "failed", "width"
	case needFile != "" && lastDownload != nil:
		r.Receipts = append(r.Receipts, *lastDownload)
		r.Status, r.Reason = "failed", "different_file"
	case needFile != "" || needDownload:
		r.Status, r.Reason = "failed", "download_required"
	}
}

// Give the model concrete gaps rather than letting any one browser call
// stand for the whole plan. These are hints only. A width seen somewhere
// cannot pass a goal or establish which page the user meant.
func (s acceptanceState) pageGaps() string {
	if !s.pendingPage() {
		return ""
	}
	widths := make(map[int]bool)
	matched, different := make(map[int]bool), make(map[int]bool)
	download := false
	for _, ev := range s.evidence[s.retired:] {
		if ev.method != "page" || ev.problem != "" {
			continue
		}
		page, ok := ev.pageResult()
		if !ok {
			continue
		}
		widths[page.Width] = true
		for _, step := range page.Observations {
			widths[step.ViewportWidth] = true
			if d := step.Download; step.Action == "download" && d != nil && d.Count == 1 && d.Bytes > 0 {
				download = true
			}
		}
		for _, c := range ev.comparisons {
			if c.Status == "matched" {
				matched[c.ID] = true
			} else if c.Status == "no_match" {
				different[c.ID] = true
			}
		}
	}
	var missing, files []int
	needDownload := false
	for i, r := range s.rows {
		if r.Method != "page" || r.Status == "passed" || r.Status == "blocked" {
			continue
		}
		if r.Width > 0 && !widths[r.Width] {
			missing = append(missing, r.Width)
			widths[r.Width] = true
		}
		if r.ExportFile != "" && (!download || different[i+1] && !matched[i+1]) {
			files = append(files, i+1)
		}
		needDownload = needDownload || r.Download
	}
	var note string
	if len(missing) > 0 {
		note += fmt.Sprintf(" Widths not observed since the last possible edit: %v px. Use resize to cover widths in one check_page call and inspect behavior at each.", missing)
	}
	if len(files) > 0 {
		note += fmt.Sprintf(" No confirmed full export for ids %v since the last possible edit. Reset before download. If scope differs, verify against independent inputs, fix the cause and retest.", files)
	} else if needDownload && !download {
		note += " A download observation is still missing."
	}
	if note != "" && s.previousPageOnly() {
		note += " If the page inputs did not change, check_acceptance can revalidate the earlier browser evidence."
	}
	return note
}

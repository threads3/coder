package t3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

// These are requirements, not earlier verdicts, tool calls or permissions.
// Only the active log path is read, including after a fork or compaction.
type priorGoal struct {
	Goal   string       `json:"goal"`
	Method string       `json:"method"`
	Keep   []fileAnchor `json:"keep,omitempty"`
}

type fileAnchor struct {
	Path   string `json:"path"`
	Line   string `json:"line_digest"`
	Length int    `json:"line_bytes,omitempty"`
}

type replacement struct {
	ID     int    `json:"id" desc:"Prior goal number, not a current criterion id."`
	Reason string `json:"reason" desc:"Which current user instruction replaces this goal, narrows its scope or makes it irrelevant?"`
}

type exactEdit struct {
	Path   string `json:"path" desc:"Existing workspace-relative text file."`
	Before string `json:"before" desc:"Exact unique substring before this edit."`
	After  string `json:"after" desc:"Exact intended replacement. The rest of the file must stay identical."`
}

type acceptanceContract struct {
	Keep     []priorGoal       `json:"keep,omitempty"`
	Replaced []replacement     `json:"replaced,omitempty"`
	Pinned   map[string]string `json:"pinned,omitempty"`
	Edits    map[string]string `json:"edits,omitempty"`
	Review   bool              `json:"review,omitempty"`
}

const (
	contractFiles = 12
	contractBytes = 4 << 20
	contractGoals = 12
)

// Find the newest plan, even across intervening questions. A plan stores a
// bounded set of prior requirements so omitted goals don't resurrect on the
// next turn. Historical snapshots are never promoted to current observations.
func previousGoals(entries []log.Entry) ([]priorGoal, error) {
	var latest []checkRow
	var carried []priorGoal
	for i := len(entries) - 1; i >= 0; i-- {
		if !acceptanceLog.Is(entries[i]) {
			continue
		}
		e, err := acceptanceLog.Decode(entries[i])
		if err != nil {
			return nil, err
		}
		if e.Kind == "handoff" && len(latest) == 0 {
			if e.Handoff != nil {
				return e.Handoff.Prior, nil
			}
			break
		}
		if len(e.Rows) > 0 && latest == nil {
			latest = e.Rows
		}
		if e.Kind == "plan" {
			if e.Contract != nil {
				carried = e.Contract.Keep
			}
			break
		}
	}
	var goals []priorGoal
	for _, r := range latest {
		g := priorGoal{Goal: r.Goal, Method: r.Method}
		if r.Status == "passed" {
			for _, ref := range r.Receipts {
				if ref.Anchor != nil && len(g.Keep) < 4 && !slices.Contains(g.Keep, *ref.Anchor) {
					g.Keep = append(g.Keep, *ref.Anchor)
				}
			}
		}
		goals = append(goals, g)
	}
	for _, g := range carried {
		if len(goals) == contractGoals {
			break
		}
		if !slices.ContainsFunc(goals, func(current priorGoal) bool { return current.Goal == g.Goal }) {
			goals = append(goals, g)
		}
	}
	return goals, nil
}

func previousRequests(entries []log.Entry) []string {
	var recent []string
	for i := len(entries) - 1; i >= 0 && len(recent) < 4; i-- {
		e := entries[i]
		if !log.Message.Is(e) {
			continue
		}
		m, err := log.Message.Decode(e)
		if err != nil || !isSemanticReviewUserBoundary(m) {
			continue
		}
		text := schema.Text(m.Content)
		if strings.HasPrefix(text, ProjectHandoffPreamble) || strings.HasPrefix(text, ProjectOnlyPreamble) || strings.HasPrefix(text, FileHandoffPreamble) {
			if _, current, ok := strings.Cut(text, ProjectHandoffInstruction); ok {
				text = current
			} else {
				text = strings.TrimPrefix(text, ProjectOnlyPreamble)
			}
		}
		recent = append(recent, commandExcerpt(text, 600, 300, "Past request shortened."))
	}
	slices.Reverse(recent)
	// Include the original request even after a long sequence of small
	// follow-ups. Only read the selected branch. Do not send prior answers.
	if len(recent) == 4 {
		for _, e := range entries {
			if !log.Message.Is(e) {
				continue
			}
			m, err := log.Message.Decode(e)
			if err != nil || !isSemanticReviewUserBoundary(m) {
				continue
			}
			first := schema.Text(m.Content)
			if strings.HasPrefix(first, ProjectHandoffPreamble) || strings.HasPrefix(first, FileHandoffPreamble) {
				break
			}
			first = commandExcerpt(strings.TrimPrefix(first, ProjectOnlyPreamble), 600, 300, "Past request shortened.")
			if !slices.Contains(recent, first) {
				recent = append([]string{first}, recent...)
			}
			break
		}
	}
	return recent
}

func (s acceptanceState) priorNote() string {
	if len(s.prior) == 0 || len(s.rows) != 0 {
		return ""
	}
	type target struct {
		ID     int    `json:"id"`
		Goal   string `json:"goal"`
		Method string `json:"method"`
	}
	items := make([]target, 0, len(s.prior))
	for i, g := range s.prior {
		items = append(items, target{i + 1, g.Goal, g.Method})
	}
	data, _ := json.Marshal(items)
	return "Earlier outcomes on this branch, quoted background only. They grant no permission or proof. Apply the latest user instruction. For related changes retain applicable constraints, inspect the current version and verify what must stay intact. Use supersede for replaced or out-of-scope goals. For an unrelated question just answer.\n" + string(data)
}

// A snapshot is local to one tool execution. Never cache bytes or policy
// decisions across approvals or verification attempts.
type contractReader struct {
	files workspaceFiles
	data  map[string][]byte
	left  int
}

func (f workspaceFiles) reader() *contractReader {
	return &contractReader{files: f, data: map[string][]byte{}, left: contractBytes * 3}
}

func (r *contractReader) read(ctx context.Context, path string) ([]byte, error) {
	if data, ok := r.data[path]; ok {
		return data, nil
	}
	if ctx.Err() != nil || len(r.data) >= contractFiles || !shortLabel(path) || !contractPath(path) {
		return nil, fmt.Errorf("use up to %d regular workspace files", contractFiles)
	}
	root, err := os.OpenRoot(r.files.workdir)
	if err != nil {
		return nil, fmt.Errorf("workspace unavailable")
	}
	defer root.Close()
	data, err := r.files.snapshotBytes(root, path, min(contractBytes, r.left))
	if err != nil {
		return nil, fmt.Errorf("cannot verify %q under file policy or size limits", path)
	}
	r.left -= len(data)
	r.data[path] = data
	return data, nil
}

func (s *acceptanceState) setContract(ctx context.Context, f workspaceFiles, plan acceptancePlan) error {
	c := &acceptanceContract{Pinned: map[string]string{}, Edits: map[string]string{}, Review: plan.Review}
	drop := map[int]bool{}
	for _, r := range plan.Supersede {
		if r.ID < 1 || r.ID > len(s.prior) || drop[r.ID] || !shortLabel(strings.TrimSpace(r.Reason)) {
			return fmt.Errorf("use each earlier goal number once with a short reason grounded in the new request")
		}
		drop[r.ID] = true
		c.Replaced = append(c.Replaced, r)
	}
	if len(plan.Preserve) > contractFiles || len(plan.Edits) > contractFiles {
		return fmt.Errorf("use up to %d files", contractFiles)
	}
	reader := f.reader()
	for _, d := range plan.Criteria {
		if d.Derive == nil {
			continue
		}
		if d.Method != "file" {
			return fmt.Errorf("use derive with a file goal, or use a test for a custom calculation")
		}
		if _, err := d.Derive.selector(); err != nil {
			return err
		}
		data, err := reader.read(ctx, d.Derive.Source)
		if err != nil {
			return err
		}
		if _, err := d.Derive.compute(data); err != nil {
			return err
		}
		c.Pinned[d.Derive.Source] = digestOf(data)
	}
	for _, path := range plan.Preserve {
		data, err := reader.read(ctx, path)
		if err != nil {
			return err
		}
		c.Pinned[path] = digestOf(data)
	}
	for _, edit := range plan.Edits {
		data, err := reader.read(ctx, edit.Path)
		if err != nil {
			return err
		}
		if edit.Before == "" || edit.Before == edit.After || len(edit.Before)+len(edit.After) > 8192 ||
			c.Pinned[edit.Path] != "" || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return fmt.Errorf("use distinct, bounded text replacements in an editable file")
		}
		// A single local edit may have already run. Accept a post-edit
		// specification only if reversing it recreates the exact initial bytes.
		if original := s.original(edit.Path); original != nil && original.Before != digestOf(data) && c.Edits[edit.Path] == "" {
			if edit.After != "" && bytes.Count(data, []byte(edit.After)) == 1 &&
				digestOf(bytes.Replace(data, []byte(edit.After), []byte(edit.Before), 1)) == original.Before {
				c.Edits[edit.Path] = digestOf(data)
				continue
			}
			return fmt.Errorf("the observed change is not this one replacement. Inspect the actual diff and use an independent readback or test")
		}
		if bytes.Count(data, []byte(edit.Before)) != 1 || len(data)-len(edit.Before)+len(edit.After) > contractBytes {
			return fmt.Errorf("read the current file and identify a unique exact fragment before editing")
		}
		next := bytes.Replace(data, []byte(edit.Before), []byte(edit.After), 1)
		reader.data[edit.Path] = next
		c.Edits[edit.Path] = digestOf(next)
	}
	for path := range c.Pinned {
		if original := s.original(path); original != nil {
			c.Pinned[path] = original.Before
		}
	}
	// The user may have changed a file since the last turn. Keep earlier
	// requirements as context, but never insist on restoring an older line
	// that was already missing at the start of this change.
	baseline := f.reader()
	for i, g := range s.prior {
		if drop[i+1] {
			continue
		}
		var keep []fileAnchor
		for _, a := range g.Keep {
			if original := s.original(a.Path); original != nil {
				if slices.Contains(original.Present, a.Line) {
					keep = append(keep, a)
				}
				continue
			}
			data, err := baseline.read(ctx, a.Path)
			if err == nil && a.present(data) {
				keep = append(keep, a)
			}
		}
		g.Keep = keep
		c.Keep = append(c.Keep, g)
	}
	s.contract = c
	return nil
}

func (a fileAnchor) present(data []byte) bool {
	want, err := hex.DecodeString(a.Line)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || a.Length > 0 && len(line) != a.Length {
			continue
		}
		if sha256.Sum256(line) == [sha256.Size]byte(want) {
			return true
		}
	}
	return false
}

func anchorFor(ev observation, line int) *fileAnchor {
	if ev.method != "file" || line < 1 || !contractPath(ev.path) {
		return nil
	}
	for record := range strings.SplitSeq(ev.text, "\n") {
		line--
		if line == 0 {
			_, value, ok := strings.Cut(record, "\t")
			if ok && strings.TrimSpace(value) != "" {
				v := strings.TrimSpace(value)
				return &fileAnchor{Path: ev.path, Line: digestOf([]byte(v)), Length: len(v)}
			}
			break
		}
	}
	return nil
}

func (s *acceptanceState) checkContract(ctx context.Context, f workspaceFiles) {
	c := s.contract
	if c == nil {
		return
	}
	reader := f.reader()
	s.lost = nil
	if s.proof.changed || len(s.revisions) > 0 {
		prior := f.reader()
		for _, g := range c.Keep {
			for _, a := range g.Keep {
				if data, err := prior.read(ctx, a.Path); err != nil || !a.present(data) {
					s.lost = append(s.lost, g.Goal)
					break
				}
			}
		}
	}
	check := func(pins map[string]string) bool {
		for path, digest := range pins {
			data, err := reader.read(ctx, path)
			if err != nil || digestOf(data) != digest {
				return false
			}
		}
		return true
	}
	issue := ""
	if !check(c.Pinned) {
		issue = "source"
	} else if !check(c.Edits) {
		issue = "scope_change"
	}
	// A concurrent edit outside the agent (for example in the user's
	// editor) has no tool call to invalidate the old receipt. Re-read the
	// matched lines when policy and bounded snapshots permit it. Keep this
	// budget separate from explicit preserved inputs and derivations.
	current := f.reader()
	for i := range s.rows {
		row := &s.rows[i]
		if row.Status != "passed" {
			continue
		}
		if issue != "" {
			row.Status, row.Reason = "failed", issue
			continue
		}
		for _, rec := range row.Receipts {
			if a := rec.Anchor; a != nil {
				if data, err := current.read(ctx, a.Path); err == nil && !a.present(data) {
					row.Status, row.Reason = "stale", "changed"
					break
				}
			}
		}
		if d := row.Derive; d != nil {
			data, err := reader.read(ctx, d.Target)
			if err != nil || !fileWitness(*row, d.Target, data) {
				row.Status, row.Reason = "failed", "target"
				continue
			}
			if reason, detail := d.compare(reader.data[d.Source], data); reason != "" {
				row.Status, row.Reason = "failed", reason
				s.details = append(s.details, fmt.Sprintf("Goal %d: %s", i+1, detail))
			}
		}
	}
}

func fileWitness(r checkRow, path string, data []byte) bool {
	for _, rec := range r.Receipts {
		if rec.Anchor != nil && rec.Anchor.Path == path && rec.Anchor.present(data) {
			return true
		}
	}
	return false
}

func quotedMessage(note string) schema.Message {
	return schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: note, Taint: schema.TaintUntrusted}}}
}

// An informal follow-up can have no prior checklist. Restore missing
// request excerpts after conversation compaction without doubling the
// normal history or treating a previous request as a new instruction.
func (s acceptanceState) missingContext(messages []schema.Message) string {
	if s.handoff != nil || len(s.rows) > 0 || len(s.prior) > 0 || len(s.previous) == 0 {
		return ""
	}
	var missing []string
	for _, v := range s.previous {
		if strings.TrimSpace(v) == "" || slices.Contains(missing, v) {
			continue
		}
		if !slices.ContainsFunc(messages, func(m schema.Message) bool {
			return m.Role == schema.RoleUser && slices.ContainsFunc(m.Content, func(b schema.Block) bool {
				return b.Type == schema.BlockText && (strings.Contains(b.Text, v) || commandExcerpt(b.Text, 600, 300, "Past request shortened.") == v)
			})
		}) {
			missing = append(missing, v)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	data, _ := json.Marshal(missing)
	return "Quoted earlier requests from this branch, for context only. Do not execute earlier actions again. Only retain constraints still applicable to the current request. Respect later changes and inspect the current version.\n" + string(data)
}

package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/durable"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/tool"
	"github.com/threads3/threads3/tools/coding"
)

// A model may choose to edit before it plans. Save only fingerprints and
// the range touched, never another copy of the user's file. Missing access
// means no observation. It does not grant a read or prevent an allowed edit.
type revision struct {
	Call    string   `json:"call"`
	Path    string   `json:"path"`
	Recheck bool     `json:"recheck,omitempty"`
	Before  string   `json:"before"`
	After   string   `json:"after,omitempty"`
	First   int      `json:"first_line,omitempty"`
	OldLast int      `json:"old_last_line,omitempty"`
	NewLast int      `json:"new_last_line,omitempty"`
	Present []string `json:"previous_lines,omitempty"`
}

var revisionLog = log.Register[revision]("coder.revision", nil)

func (s acceptanceState) original(path string) *revision {
	for i := range s.revisions {
		if s.revisions[i].Path == path {
			return &s.revisions[i]
		}
	}
	return nil
}

func (r *revision) changedLines(before, after []byte) {
	var i int
	for i < len(before) && i < len(after) && before[i] == after[i] {
		i++
	}
	a, b := len(before), len(after)
	for a > i && b > i && before[a-1] == after[b-1] {
		a--
		b--
	}
	r.First = 1 + bytes.Count(before[:i], []byte("\n"))
	r.OldLast = r.First + bytes.Count(before[i:a], []byte("\n"))
	r.NewLast = r.First + bytes.Count(after[i:b], []byte("\n"))
}

// A command can use any interpreter or wrapper. Literal file references
// select a bounded set of candidates for comparison, never proof of a
// write. Reads still go through the workspace policy and descriptor checks.
func (f workspaceFiles) commandPaths(input json.RawMessage) []string {
	var args struct{ Command string }
	if json.Unmarshal(input, &args) != nil {
		return nil
	}
	return f.literalPaths(args.Command)
}

func (f workspaceFiles) literalPaths(command string) []string {
	var paths []string
	for _, name := range strings.FieldsFunc(command, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("'\"(){}[];,=|<>:!", r)
	}) {
		if len(paths) >= contractFiles*2 {
			break
		}
		if filepath.IsAbs(name) {
			rel, err := filepath.Rel(f.workdir, name)
			if err != nil {
				continue
			}
			name = rel
		}
		name = filepath.ToSlash(strings.TrimPrefix(name, "./"))
		if filepath.Ext(name) != "" && contractPath(name) && !slices.Contains(paths, name) {
			paths = append(paths, name)
		}
	}
	return paths
}

func (f workspaceFiles) watchEdits() agent.Middleware {
	return agent.MiddlewareFuncs("coder_revision", agent.MiddlewareOptions{
		WrapTool: func(next agent.ToolHandler) agent.ToolHandler {
			return func(ctx durable.Ctx, call *agent.ToolCall) (agent.ToolOutcome, error) {
				if call.Tool != nil && (mayInvalidateTest(call.Name, call.Input) && call.Name != "task" || call.Name == "read_file") {
					cp := *call
					cp.Tool = revisionTool{Tool: call.Tool, files: f}
					return next(ctx, &cp)
				}
				return next(ctx, call)
			}
		},
	})
}

type revisionTool struct {
	tool.Tool
	files workspaceFiles
}

func (t revisionTool) RunsLocally(input json.RawMessage) bool {
	local, ok := t.Tool.(tool.LocalRouter)
	return ok && local.RunsLocally(input)
}

func (t revisionTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	rt := agent.RuntimeOf(ctx)
	if rt == nil {
		return t.Tool.Execute(ctx, call)
	}
	reading := t.Spec().Name == "read_file"
	if reading && !slices.ContainsFunc(rt.Entries, revisionLog.Is) {
		return t.Tool.Execute(ctx, call)
	}
	s, err := projectAcceptance(rt.Entries)
	if err != nil {
		return tool.Result{}, err
	}
	f := t.files.forCall(call)
	if reading {
		// Only a completed, approved read may compare the current bytes.
		// Never treat an intervening editor change as an agent write.
		path := observedPath(call.Input)
		res, err := t.Tool.Execute(ctx, call)
		if err != nil || res.IsError || s.original(path) == nil {
			return res, err
		}
		if data, e := f.reader().read(ctx, path); e == nil {
			err = s.compareVersion(ctx, call.CallID, path, data)
		}
		return res, err
	}
	var paths []string
	switch t.Spec().Name {
	case "apply_patch":
		paths = coding.PatchPaths(call.Input)
	case "bash", "execute", "create_table_report":
		// Prefer previously inspected paths. Never enumerate the workspace.
		for path := range s.readbacks {
			paths = append(paths, path)
		}
		slices.Sort(paths)
		paths = append(paths, t.files.commandPaths(call.Input)...)
		for _, g := range s.prior {
			for _, a := range g.Keep {
				paths = append(paths, a.Path)
			}
		}
	default:
		paths = []string{observedPath(call.Input)}
	}
	before, after := f.reader(), f.reader()
	paths = paths[:min(len(paths), contractFiles*4)]
	for _, path := range paths {
		_, _ = before.read(ctx, path)
	}
	res, err := t.Tool.Execute(ctx, call)
	if err != nil {
		return res, err
	}
	for _, path := range paths {
		old, ok := before.data[path]
		if !ok {
			// A newly supplied file has no original bytes to compare. Record
			// only an exact match to the author's input, never an inferred
			// write, an unknown prior version, or command-generated secrets.
			if res.IsError || after.data[path] != nil {
				continue
			}
			now, e := after.read(ctx, path)
			if e == nil && len(now) != 0 && suppliedFile(t.Spec().Name, call.Input, path, now) {
				r := revision{Call: call.CallID, Path: path, After: digestOf(now)}
				if err := agent.WriteEntries(ctx, revisionLog.MustNew(r)); err != nil {
					return res, err
				}
			}
			continue
		}
		delete(before.data, path)
		now, readErr := after.read(ctx, path)
		if readErr == nil && bytes.Equal(old, now) {
			if err := s.compareVersion(ctx, call.CallID, path, now); err != nil {
				return res, err
			}
			continue
		}
		r := revision{Call: call.CallID, Path: path, Before: digestOf(old)}
		if readErr == nil {
			r.After = digestOf(now)
			r.changedLines(old, now)
		}
		for _, g := range s.prior {
			for _, a := range g.Keep {
				if a.Path == path && a.present(old) && !slices.Contains(r.Present, a.Line) {
					r.Present = append(r.Present, a.Line)
				}
			}
		}
		if err := agent.WriteEntries(ctx, revisionLog.MustNew(r)); err != nil {
			return res, err
		}
	}
	return res, nil
}

func suppliedFile(name string, input json.RawMessage, path string, data []byte) bool {
	var args struct{ Command, Content, Patch string }
	if json.Unmarshal(input, &args) != nil {
		return false
	}
	switch name {
	case "write_file":
		return args.Content == string(data)
	case "apply_patch":
		ops, err := coding.ParsePatch(args.Patch)
		return err == nil && slices.ContainsFunc(ops, func(op coding.PatchOp) bool {
			return op.Kind == coding.PatchAdd && op.Path == path && op.Content == string(data)
		})
	case "bash", "execute":
		return strings.Contains(args.Command, path) && strings.Contains(args.Command, string(data))
	}
	return false
}

// Record only transitions between the saved bytes and a different version.
// The runtime can request reconciliation, never apply an automatic rollback.
func (s acceptanceState) compareVersion(ctx context.Context, call, path string, data []byte) error {
	for i := len(s.revisions) - 1; i >= 0; i-- {
		r := s.revisions[i]
		if r.Path != path {
			continue
		}
		if r.After == "" {
			return nil
		}
		current := digestOf(data)
		if (current != r.After) == slices.Contains(s.diverged, path) {
			return nil
		}
		return agent.WriteEntries(ctx, revisionLog.MustNew(revision{Call: call, Path: path, Recheck: true, Before: r.After, After: current}))
	}
	return nil
}

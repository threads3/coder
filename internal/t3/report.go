package t3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/threads3/coder/internal/report"
	"github.com/threads3/coder/internal/safety"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/tool"
)

type tableReportInput struct {
	Title    string          `json:"title" desc:"Short report title"`
	Path     string          `json:"path" desc:"New .html file in the workspace root. Never overwrites."`
	Detail   string          `json:"detail" desc:"Existing UTF-8 detail .csv or .tsv in the workspace root with headers"`
	FilterBy string          `json:"filter_by,omitempty" desc:"Exact detail column name for a drop-down filter"`
	Summary  string          `json:"summary,omitempty" desc:"Optional overall summary .csv or .tsv in the workspace root"`
	Metrics  []report.Metric `json:"metrics,omitempty" desc:"Up to 8 verified overall values, unaffected by filters"`
	Note     string          `json:"note,omitempty" desc:"Short explanation of scope, findings or method"`
	Language string          `json:"language,omitempty" desc:"en or zh-CN. Defaults to the language of the title."`
}

type reportFiles struct {
	workdir     string
	permissions []deep.Permission
	rules       []policy.Rule
}

// File permissions can pause a single ordinary file tool. A composite tool
// cannot assume that approval for one operation also covers the others. Fail
// closed when a constituent file operation has a separate ask or deny rule.
func (f reportFiles) allowed(name string, op deep.Operation) bool {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || strings.HasPrefix(name, ".") ||
		strings.ContainsAny(name, "/\\:\x00\r\n") || safety.SensitiveWorkspaceFile(name) {
		return false
	}
	full := filepath.ToSlash(filepath.Join(f.workdir, name))
	if firstPermissionVerdict(f.permissions, op, full) == permissionAskOrDeny {
		return false
	}
	spec := tool.Spec{Name: "read_file", Effect: tool.EffectReadOnly}
	if op == deep.OpWrite {
		spec = tool.Spec{Name: "write_file", Effect: tool.EffectWorkspaceWrite}
	}
	return policy.Evaluate(policy.Config{Mode: policy.ModeAutoEdit, Rules: f.rules}, spec, nil, policy.Env{}) == policy.DecisionAllow
}

func (f reportFiles) read(root *os.Root, name string) (report.Table, error) {
	ext := strings.ToLower(filepath.Ext(name))
	if (ext != ".csv" && ext != ".tsv") || !f.allowed(name, deep.OpRead) {
		return report.Table{}, errors.New("need a permitted workspace-root CSV or TSV file")
	}
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > report.MaxInputBytes {
		return report.Table{}, errors.New("expected a regular, non-symlink table of at most 1 MiB")
	}
	file, err := root.Open(name)
	if err != nil {
		return report.Table{}, err
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return report.Table{}, errors.New("table changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, report.MaxInputBytes+1))
	if err != nil {
		return report.Table{}, err
	}
	delimiter := ','
	if ext == ".tsv" {
		delimiter = '\t'
	}
	return report.Parse(raw, delimiter)
}

func (f reportFiles) create(ctx context.Context, in tableReportInput) (string, error) {
	if !strings.EqualFold(filepath.Ext(in.Path), ".html") || !f.allowed(in.Path, deep.OpWrite) {
		return "", errors.New("output must be a permitted new workspace-root .html file")
	}
	root, err := os.OpenRoot(f.workdir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	page := report.Page{Title: in.Title, Note: in.Note, Metrics: in.Metrics, FilterBy: in.FilterBy,
		Chinese: in.Language == "zh-CN" || (in.Language == "" && strings.IndexFunc(in.Title, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0)}
	page.Detail, err = f.read(root, in.Detail)
	if err != nil {
		return "", fmt.Errorf("detail: %w", err)
	}
	if in.Summary != "" {
		summary, err := f.read(root, in.Summary)
		if err != nil {
			return "", fmt.Errorf("summary: %w", err)
		}
		page.Summary = &summary
	}
	data, err := report.Render(page)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Exclusive creation also rejects existing symlinks and concurrent writers.
	out, err := root.OpenFile(in.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create new report: %w", err)
	}
	_, err = out.Write(data)
	if err = errors.Join(err, out.Close()); err != nil {
		return "", fmt.Errorf("incomplete report, inspect the file before retrying: %w", err)
	}
	return fmt.Sprintf("Created %q (%d bytes) with %d detail rows and %d columns. Filtering, search and filtered CSV export are built in. Browser interactions and calculations were not tested by this tool.", in.Path, len(data), len(page.Detail.Rows), len(page.Detail.Columns)), nil
}

func (f reportFiles) tool() tool.Tool {
	return tool.Typed(tool.Spec{Name: "create_table_report", Version: "1", Effect: tool.EffectWorkspaceWrite,
		Description: "Turn already computed CSV/TSV files into a new, self-contained offline HTML report. Includes overall metrics, summary table, detail search, optional column filter and CSV download of all matching rows. Use this instead of writing custom HTML for standard table reports. Workspace-root files only. Max 1 MiB and 10,000 rows per input."},
		func(ctx context.Context, _ tool.Call, in tableReportInput) (tool.Result, error) {
			text, err := f.create(ctx, in)
			if err != nil {
				return tool.TextResult(err.Error(), true), nil
			}
			return tool.TextResult(text, false), nil
		})
}

package t3

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/threads3/coder/internal/report"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/tool"
)

type tableReportInput struct {
	Title    string          `json:"title" desc:"Short report title"`
	Path     string          `json:"path" desc:"New .html file in the workspace root. Never overwrites."`
	Detail   string          `json:"detail" desc:"The requested detail file itself, a workspace-root UTF-8 CSV/TSV with headers. Its rows and columns are exported."`
	FilterBy string          `json:"filter_by,omitempty" desc:"Exact detail column name for a drop-down filter"`
	Summary  string          `json:"summary,omitempty" desc:"Optional overall summary .csv or .tsv in the workspace root"`
	Metrics  []report.Metric `json:"metrics,omitempty" desc:"Up to 8 verified overall values, unaffected by filters"`
	Note     string          `json:"note,omitempty" desc:"Short explanation of scope, findings or method"`
	Language string          `json:"language,omitempty" desc:"en or zh-CN. Defaults to the language of the title."`
}

func (f workspaceFiles) read(root *os.Root, name string) (report.Table, error) {
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".csv" && ext != ".tsv" {
		return report.Table{}, errors.New("need a permitted workspace-root CSV or TSV file")
	}
	raw, err := f.readBytes(root, name, report.MaxInputBytes)
	if err != nil {
		return report.Table{}, err
	}
	delimiter := ','
	if ext == ".tsv" {
		delimiter = '\t'
	}
	return report.Parse(raw, delimiter)
}

func (f workspaceFiles) create(ctx context.Context, in tableReportInput) (string, error) {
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
	return fmt.Sprintf("Created %q (%d bytes) with %d detail rows and %d columns. Details and exports use %q. Confirm that this matches the requested table and scope. Browser interactions and calculations were not tested by this tool. Use check_page (#filter, #search, #count, #detail tbody tr, #reset, #download) without printing the embedded dataset. The CSV uses BOM and CRLF. For identical exports compare the unfiltered download with exact_file in check_acceptance.", in.Path, len(data), len(page.Detail.Rows), len(page.Detail.Columns), in.Detail), nil
}

func (f workspaceFiles) reportTool() tool.Tool {
	return tool.Typed(tool.Spec{Name: "create_table_report", Version: "1", Effect: tool.EffectWorkspaceWrite,
		Description: "Turn already computed CSV/TSV files into a new, self-contained offline HTML report. Includes overall metrics, summary table, detail search, optional column filter and CSV download of all matching rows. Use this instead of writing custom HTML for standard table reports. Workspace-root files only. Max 1 MiB and 10,000 rows per input."},
		func(ctx context.Context, call tool.Call, in tableReportInput) (tool.Result, error) {
			text, err := f.forCall(call).create(ctx, in)
			if err != nil {
				return tool.TextResult(err.Error(), true), nil
			}
			return tool.TextResult(text, false), nil
		})
}

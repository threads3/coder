package t3

import (
	"context"
	"fmt"
	"os"
	"unicode/utf8"

	"github.com/threads3/coder/internal/pagecheck"
	"github.com/threads3/threads3/tool"
)

const pageCheckGuidance = `
The check_page browser tool is already configured. Call it directly without searching the host, temporary directories or shell for browser runtimes. When asked to verify a local static page, use check_page with the HTML filename, every required JS/CSS asset, a viewport width and a short sequence of CSS-selector actions. It runs a real isolated Chromium browser. Use inspect on important controls or table rows after changes, download on an export control, and compare actual values, row counts and bytes with the expected output. The standard create_table_report template uses #filter, #search, #detail tbody tr, #count, #reset and #download. When checking how one page adapts to multiple widths, group the steps in one call. Start at one width, then use {"action":"resize","width":360} without selector or value and inspect again. Resize keeps the same document. Confirm that the page retained the filter. Inspect the select and table rows directly. selection gives the current option label and index. firstRow gives horizontal bounds and fitsWidth for up to 12 cells. Reuse those observations instead of repeating the same browser sequence. Use a fresh check when initial load at a particular width matters. Check page errors, scrollWidth, firstBounds and any horizontalOverflow. If the page fits but a nested region scrolls or clips, check whether important controls and values are reachable. On phones, keep key fields visible together when feasible. An ok driver result means the actions ran, not that the data is correct. Never install a browser, write a replacement driver, or request an unsandboxed shell to retry a blocked page check.`

// ExternalWrite keeps an explicit approval boundary in ask and auto. This is
// a separate browser process, not a command in the workspace shell sandbox.
func (f workspaceFiles) pageTool(runner pagecheck.Runner) tool.Tool {
	return tool.Typed(tool.Spec{
		Name: "check_page", Version: "1", Effect: tool.EffectExternalWrite,
		Description: "Use isolated, offline Chromium on the listed local HTML, JS and CSS files. Resize the same page, measure layout, inspect visible text, interact and observe actual downloads (count, BOM, byte length, hash, sample, and data rows after the header and columns for rectangular UTF-8 CSV). No shell, URLs, server or arbitrary evaluation. Workspace-root files only, 2 MiB total.",
	}, func(ctx context.Context, call tool.Call, in pagecheck.Input) (tool.Result, error) {
		if err := ctx.Err(); err != nil {
			return tool.TextResult(err.Error(), true), nil
		}
		if err := in.Validate(); err != nil {
			return tool.TextResult(err.Error(), true), nil
		}
		root, err := os.OpenRoot(f.workdir)
		if err != nil {
			return tool.TextResult("unable to open the task workspace", true), nil
		}
		defer root.Close()
		files := make(map[string][]byte, len(in.Assets)+1)
		remaining := pagecheck.MaxBytes
		for _, name := range append([]string{in.Path}, in.Assets...) {
			data, err := f.forCall(call).readBytes(root, name, remaining)
			if err != nil {
				return tool.TextResult(fmt.Sprintf("cannot load %q: %v", name, err), true), nil
			}
			if !utf8.Valid(data) {
				return tool.TextResult("use only UTF-8 text files", true), nil
			}
			files[name] = data
			remaining -= len(data)
		}
		out, err := runner.Run(ctx, in, files)
		if err != nil {
			return tool.TextResult(err.Error(), true), nil
		}
		if err := f.forCall(call).rememberPage(ctx, call.CallID, files, out); err != nil {
			return tool.Result{}, err
		}
		return tool.TextResult(out, false), nil
	})
}

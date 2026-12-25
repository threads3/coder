package pagecheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/report"
)

// Check the exact script embedded in the binary, even on CI hosts where
// running a sandboxed browser is unavailable. Parsing never runs the script.
func TestDriverSyntax(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is optional")
	}
	cmd := exec.CommandContext(t.Context(), node, "--check")
	cmd.Stdin = strings.NewReader(driver)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("driver syntax: %v, %s", err, output)
	}
}

func TestRequestBoundary(t *testing.T) {
	valid := Input{Path: "退货台.html", Assets: []string{"data.js", "app.css"}, Width: 360, Steps: []Step{{Action: "check", Selector: "#late"}}}
	valid.Steps = append(valid.Steps, Step{Action: "resize", Width: 320}, Step{Action: "resize", Width: 1920})
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, in := range []Input{
		{Path: "https://example.com/index.html"}, {Path: "../outside.html"}, {Path: ".env.html"},
		{Path: "page.html", Assets: []string{"../data.js"}}, {Path: "index.html", Assets: []string{"remote.js?x"}},
		{Path: "index.html", Assets: []string{"app.js", "app.js"}},
		{Path: "index.html", Assets: []string{"private.txt"}}, {Path: "index.html", Width: 2000},
		{Path: "index.html", Steps: []Step{{Action: "execute", Selector: "body"}}},
		{Path: "index.html", Steps: []Step{{Action: "inspect", Selector: "div >> text=other"}}},
		{Path: "index.html", Steps: make([]Step, 17)},
		{Path: "index.html", Steps: []Step{{Action: "inspect"}}},
		{Path: "index.html", Steps: []Step{{Action: "inspect", Selector: "body", Width: 360}}},
		{Path: "index.html", Steps: []Step{{Action: "resize"}}},
		{Path: "index.html", Steps: []Step{{Action: "resize", Width: 319}}},
		{Path: "index.html", Steps: []Step{{Action: "resize", Width: 1921}}},
		{Path: "index.html", Steps: []Step{{Action: "resize", Width: 360, Selector: "#go"}}},
		{Path: "index.html", Steps: []Step{{Action: "resize", Width: 360, Value: "ignored"}}},
	} {
		if in.Validate() == nil {
			t.Errorf("accepted invalid request %+v", in)
		}
	}
	r := Runner{}
	if _, err := r.Run(t.Context(), valid, map[string][]byte{"退货台.html": {}}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing asset: %v", err)
	}
	if _, err := r.Run(t.Context(), Input{Path: "index.html"}, map[string][]byte{"index.html": {}, "extra.js": {}}); err == nil || !strings.Contains(err.Error(), "distinct") {
		t.Fatalf("extra file: %v", err)
	}
	if _, err := r.Run(t.Context(), Input{Path: "index.html"}, map[string][]byte{"index.html": make([]byte, MaxBytes+1)}); err == nil || !strings.Contains(err.Error(), "2 MiB") {
		t.Fatalf("file bound: %v", err)
	}
}

func TestOperatorOptInCannotComeFromTask(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODER_BROWSER_PLAYWRIGHT", "")
	t.Setenv("CODER_BROWSER_EXECUTABLE", "")
	if _, ok := FromEnvironment(dir); ok {
		t.Fatal("enabled by default")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODER_BROWSER_EXECUTABLE", exe)
	t.Setenv("CODER_BROWSER_PLAYWRIGHT", dir)
	if _, ok := FromEnvironment(dir); ok {
		t.Fatal("accepted project-local package")
	}
	t.Setenv("CODER_BROWSER_PLAYWRIGHT", "./node_modules/playwright")
	if _, ok := FromEnvironment(dir); ok {
		t.Fatal("accepted relative package path")
	}
	t.Setenv("CODER_BROWSER_PLAYWRIGHT", t.TempDir())
	mock := filepath.Join(dir, "browser")
	if err := os.WriteFile(mock, []byte("not executable"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODER_BROWSER_EXECUTABLE", mock)
	if _, ok := FromEnvironment(dir); ok {
		t.Fatal("accepted project-local executable")
	}
}

func testBrowser(t *testing.T) Runner {
	t.Helper()
	if os.Getenv("CODER_TEST_BROWSER_CHECK") != "1" {
		t.Skip("set CODER_TEST_BROWSER_CHECK=1 with a trusted Playwright and Chromium installation")
	}
	r, ok := FromEnvironment(t.TempDir())
	if !ok {
		t.Fatal("set CODER_BROWSER_PLAYWRIGHT and CODER_BROWSER_EXECUTABLE to absolute paths outside the task")
	}
	return r
}

func TestIsolatedBrowserDownloads(t *testing.T) {
	r := testBrowser(t)
	in := Input{Path: "page.html", Assets: []string{"main.js", "main.css"}, Width: 360, Steps: []Step{
		{Action: "select", Selector: "#store", Value: "North"}, {Action: "fill", Selector: "#text", Value: "单号001"},
		{Action: "check", Selector: "#flag"}, {Action: "click", Selector: "#refresh"}, {Action: "inspect", Selector: "#out"}, {Action: "download", Selector: "#download"},
	}}
	raw, err := r.Run(t.Context(), in, map[string][]byte{
		"page.html": []byte(`<!doctype html><meta charset="utf-8"><link rel="stylesheet" href="main.css">
			<select id="store"><option>All</option><option value="a">North</option></select>
			<input id="text"><input id="flag" type="checkbox"><button id="refresh">refresh</button>
			<p id="out"></p><button id="download">export</button><script src="./main.js"></script>`),
		"main.css": []byte("body { margin:0 }"),
		"main.js": []byte(`const el=x=>document.getElementById(x);
			el('refresh').onclick=()=>el('out').textContent=[el('store').value, el('text').value, el('flag').checked].join(',');
			el('download').onclick=()=>{const a=document.createElement('a'); a.download='chosen.csv';
			a.href=URL.createObjectURL(new Blob(['\ufeff'+el('out').textContent+'\r\n']));a.click()};`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Initial      struct{ ScrollWidth int }
		Observations []struct {
			Text     string
			Download struct {
				Count  int
				Bytes  int
				SHA256 string
				BOM    bool `json:"utf8_bom"`
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Observations) != 6 || result.Initial.ScrollWidth != 360 || result.Observations[4].Text != "a,单号001,true" {
		t.Fatal(raw)
	}
	csv := []byte("\ufeffa,单号001,true\r\n")
	sum := sha256.Sum256(csv)
	download := result.Observations[5].Download
	if download.Count != 1 || !download.BOM || download.Bytes != len(csv) || download.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal(raw)
	}
}

func TestPageCanFitWhileContentsDoNot(t *testing.T) {
	r := testBrowser(t)
	in := Input{Path: "index.html", Width: 360, Steps: []Step{
		{Action: "inspect", Selector: "#amount"}, {Action: "click", Selector: "#compact"},
	}}
	raw, err := r.Run(t.Context(), in, map[string][]byte{"index.html": []byte(`<!doctype html>
    <style>body{margin:0}#wrap{width:330px;overflow:auto}#row{width:620px;text-align:right}</style>
    <div id="wrap"><div id="row"><span id="amount">9.99</span></div></div>
    <button id="compact" onclick="document.getElementById('row').style.width='100%'">Fit</button>`)})
	if err != nil {
		t.Fatal(err)
	}
	type region struct {
		Element             string
		Width, ContentWidth int
	}
	var result struct {
		Initial struct {
			ScrollWidth        int
			HorizontalOverflow []region
		}
		Observations            []struct{ FirstBounds struct{ X, Width int } }
		FinalHorizontalOverflow []region
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	if result.Initial.ScrollWidth != 360 || len(result.Initial.HorizontalOverflow) != 1 ||
		result.Initial.HorizontalOverflow[0] != (region{"div#wrap", 330, 620}) ||
		len(result.Observations) != 2 || result.Observations[0].FirstBounds.X < 360 ||
		result.FinalHorizontalOverflow == nil || len(result.FinalHorizontalOverflow) > 0 {
		t.Fatal(raw)
	}
}

func TestBrowserReportsBlockedResourcesAndFailedActions(t *testing.T) {
	r := testBrowser(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name, body string
		steps      []Step
		want       string
	}{
		{"blocked resource", `<img src="https://other.invalid/a.png">`, nil, `"blocked":1`},
		{"missing script", `<script src="missing.js"></script>`, nil, `"blocked":1`},
		{"page error", `<script>throw new Error('test error')</script>`, nil, "test error"},
		{"action failure", `<p>missing</p>`, []Step{{Action: "click", Selector: "#missing"}}, "step 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.Run(ctx, Input{Path: "index.html", Steps: tc.steps}, map[string][]byte{"index.html": []byte(tc.body)})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s, got %v", tc.want, err)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.Run(cancelled, Input{Path: "p.html"}, map[string][]byte{"p.html": []byte("test")}); err != context.Canceled {
		t.Fatalf("cancellation: %v", err)
	}
}

// TestReportInteraction checks the actual report template, including an
// off-screen row, before trusting either the driver or the page's counter.
func TestReportInteraction(t *testing.T) {
	r := testBrowser(t)
	rows := [][]string{{"0000", "East", "</script><img src=x>"}}
	for i := 1; i <= 56; i++ {
		rows = append(rows, []string{fmt.Sprintf("%04d", i), "East", "-1.20"})
	}
	rows = append(rows, []string{"0057", "West", "=SUM(1,2)"}, []string{"0058", "West", "one\n\"two\""})
	page, err := report.Render(report.Page{Title: "Sales", FilterBy: "Region", Detail: report.Table{Columns: []string{"ID", "Region", "Value"}, Rows: rows}})
	if err != nil {
		t.Fatal(err)
	}
	in := Input{Path: "离线检查.html", Width: 360, Steps: []Step{
		{Action: "inspect", Selector: "#detail tbody tr"},
		{Action: "click", Selector: "#next"},
		{Action: "inspect", Selector: "#detail tbody tr"},
		{Action: "select", Selector: "#filter", Value: "West"},
		{Action: "inspect", Selector: "#count"},
		{Action: "download", Selector: "#download"},
		{Action: "fill", Selector: "#search", Value: "0058"},
		{Action: "inspect", Selector: "#detail tbody tr"},
		{Action: "click", Selector: "#reset"},
		{Action: "inspect", Selector: "#count"},
		{Action: "download", Selector: "#download"},
	}}
	raw, err := r.Run(t.Context(), in, map[string][]byte{in.Path: page})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Observations []struct {
			Visible, ScrollWidth int
			Text                 string
			Download             struct {
				SHA256 string
				CSV    *struct {
					Rows    int `json:"data_rows"`
					Columns int
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	obs := result.Observations
	if len(obs) != len(in.Steps) || obs[0].Visible != 50 || obs[2].Visible != 9 || obs[4].Text != "2 rows" ||
		obs[7].Visible != 1 || !strings.Contains(obs[7].Text, "0058") || obs[9].Text != "59 rows" {
		t.Fatal(raw)
	}
	for _, o := range obs {
		if o.ScrollWidth > in.Width {
			t.Fatalf("overflow: %d", o.ScrollWidth)
		}
	}
	header := "\ufeffID,Region,Value\r\n"
	west := "0057,West,\"'=SUM(1,2)\"\r\n0058,West,\"one\n\"\"two\"\"\"\r\n"
	all := "0000,East,</script><img src=x>\r\n"
	for i := 1; i <= 56; i++ {
		all += fmt.Sprintf("%04d,East,-1.20\r\n", i)
	}
	for step, expected := range map[int]string{5: header + west, 10: header + all + west} {
		digest := sha256.Sum256([]byte(expected))
		// The larger download exceeds the sample and contains a quoted
		// newline as well as an escaped quote and a quoted comma.
		size := obs[step].Download.CSV
		if size == nil || size.Columns != 3 || size.Rows != map[int]int{5: 2, 10: 59}[step] {
			t.Fatalf("wrong CSV dimensions on step %d: %+v", step+1, size)
		}
		if obs[step].Download.SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatalf("CSV mismatch on step %d", step+1)
		}
	}
}

func TestResizeRetainsSelectionAcrossBreakpoints(t *testing.T) {
	r := testBrowser(t)
	in := Input{Path: "index.html", Width: 1280, Steps: []Step{
		{Action: "select", Selector: "#shop", Value: "n"},
		{Action: "resize", Width: 360},
		{Action: "inspect", Selector: "#row"},
		{Action: "download", Selector: "#go"},
		{Action: "resize", Width: 1280},
		{Action: "inspect", Selector: "#row"},
	}}
	raw, err := r.Run(t.Context(), in, map[string][]byte{"index.html": []byte(`<!doctype html>
    <style>body{margin:0}#wrap{overflow:auto}#row{width:600px}#narrow{display:none}
    @media(max-width:560px){#wide{display:none}#narrow{display:inline}}</style>
    <select id="shop"><option value="">All</option><option value="n">North</option></select>
    <div id="wrap"><div id="row"><b id="wide">wide</b><b id="narrow">phone</b> <span id="value">All</span></div></div>
    <button id="go">Download</button>
    <script>const select=document.querySelector('select');
      select.onchange=()=>document.querySelector('#value').textContent=select.selectedOptions[0].text;
      document.querySelector('#go').onclick=()=>{const a=document.createElement('a');a.download='store.csv';
        a.href=URL.createObjectURL(new Blob([select.value]));a.click()};
    </script>`)})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Width        int
		Observations []struct {
			ViewportWidth, ScrollWidth int
			Text                       string
			HorizontalOverflow         []struct{ Width, ContentWidth int }
			Download                   struct {
				Sample string
				Count  int
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	steps := result.Observations
	if result.Width != 1280 || len(steps) != 6 {
		t.Fatal(raw)
	}
	for i, width := range []int{1280, 360, 360, 360, 1280, 1280} {
		if steps[i].ViewportWidth != width || steps[i].ScrollWidth != width {
			t.Fatal(raw)
		}
	}
	clip := steps[1].HorizontalOverflow
	if len(clip) != 1 || clip[0].Width != 360 || clip[0].ContentWidth != 600 || len(steps[4].HorizontalOverflow) != 0 ||
		steps[2].Text != "phone North" || steps[5].Text != "wide North" || steps[3].Download.Count != 1 || steps[3].Download.Sample != "n" {
		t.Fatal(raw)
	}
}

func TestReportFitsNarrowWindowsAfterFiltering(t *testing.T) {
	r := testBrowser(t)
	table := report.Table{Columns: []string{"编号", "门店", "商品", "退款金额", "状态", "说明"}, Rows: [][]string{
		{"0003", "北店", strings.Repeat("超长商品001", 20), "123.40", "已核对", ""},
		{"0058", "南店", "second", "3.09", "已核对", ""},
	}}
	page, err := report.Render(report.Page{Title: "核对", Detail: table, Summary: &table, FilterBy: "门店", Chinese: true})
	if err != nil {
		t.Fatal(err)
	}
	in := Input{Path: "sheet.html", Width: 1280, Steps: []Step{
		{Action: "select", Selector: "#filter", Value: "北店"},
		{Action: "resize", Width: 320},
		{Action: "inspect", Selector: "#detail tbody td[data-label='退款金额']"},
		{Action: "inspect", Selector: "#summary tbody td:nth-child(6)"},
		{Action: "download", Selector: "#download"},
		{Action: "inspect", Selector: "#filter"},
		{Action: "inspect", Selector: "#detail tbody tr"},
		{Action: "resize", Width: 1280},
		{Action: "inspect", Selector: "#detail tbody tr"},
	}}
	raw, err := r.Run(t.Context(), in, map[string][]byte{in.Path: page})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Observations []struct {
			ViewportWidth, ScrollWidth, Visible int
			HorizontalOverflow                  []json.RawMessage
			Text                                string
			FirstBounds                         struct{ X, Width int }
			Selection                           struct {
				Index, Count int
				Label        string
			}
			FirstRow struct {
				TotalCells int
				Cells      []struct {
					Column, X, Width int
					FitsWidth        bool
				}
			}
			Download struct{ Sample string }
		}
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	obs := result.Observations
	if len(obs) != 9 || obs[1].ViewportWidth != 320 || obs[1].ScrollWidth != 320 || len(obs[1].HorizontalOverflow) != 0 ||
		obs[2].Visible != 1 || obs[2].Text != "123.40" || obs[3].Visible != 2 ||
		!strings.Contains(obs[4].Download.Sample, "0003,北店") || strings.Contains(obs[4].Download.Sample, "0058") ||
		obs[5].Selection.Label != "北店" || obs[5].Selection.Count != 1 || obs[5].Selection.Index != 1 ||
		obs[6].FirstRow.TotalCells != 6 || len(obs[6].FirstRow.Cells) != 6 ||
		obs[8].ViewportWidth != 1280 || obs[8].Visible != 1 || !strings.Contains(obs[8].Text, "123.40") {
		t.Fatal(raw)
	}
	for i, cell := range obs[6].FirstRow.Cells {
		if !cell.FitsWidth || cell.X < 0 || cell.Width <= 0 || cell.X+cell.Width > 320 || cell.Column != i+1 {
			t.Fatal(raw)
		}
	}
	for _, i := range []int{2, 3} {
		rect := obs[i].FirstBounds
		if rect.X < 0 || rect.Width <= 0 || rect.X+rect.Width > 320 {
			t.Fatalf("cell outside viewport: %+v", rect)
		}
	}
}

func TestInspectRecognizesClippedCellsAndPrivateValues(t *testing.T) {
	r := testBrowser(t)
	in := Input{Path: "test.html", Width: 1280, Steps: []Step{
		{Action: "inspect", Selector: "select"},
		{Action: "inspect", Selector: "tr"},
	}}
	raw, err := r.Run(t.Context(), in, map[string][]byte{"test.html": []byte(`<!doctype html>
    <select><option value="internal-only" selected>Public label</option><option>Other</option></select>
    <div style="width:170px;overflow:auto"><table style="width:320px;table-layout:fixed"><tr><td>One</td><td>Two</td></tr></table></div>`)})
	if err != nil || strings.Contains(raw, "internal-only") {
		t.Fatal(raw, err)
	}
	var result struct {
		Observations []struct {
			Selection struct{ Label string }
			FirstRow  struct{ Cells []struct{ FitsWidth bool } }
		}
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Observations) != 2 || result.Observations[0].Selection.Label != "Public label" {
		t.Fatal(raw)
	}
	cells := result.Observations[1].FirstRow.Cells
	if len(cells) != 2 || !cells[0].FitsWidth || cells[1].FitsWidth {
		t.Fatal(raw)
	}
}

func TestBrowserCountsCompleteCSVOnly(t *testing.T) {
	r := testBrowser(t)
	in := Input{Path: "test.html"}
	for range 5 {
		in.Steps = append(in.Steps, Step{Action: "download", Selector: "#save"})
	}
	raw, err := r.Run(t.Context(), in, map[string][]byte{"test.html": []byte(`<!doctype html><button id=save>Save</button>
	<script>
	 const examples = [
	   ["header.CSV", "\ufeffa,b,c\r\n"],
	   ["wrong.csv", "a,b\n1,2\n3"],
	   ["more.csv", "a,b\n" + "1,2\n".repeat(800) + '"last,record","value\nvalue"'],
	   ["quotes.csv", 'a,b\n1,"two'],
	   ["other.txt", "a,b\n1,2"]
	 ];
	 document.querySelector('#save').onclick = () => {
	   const [name,text]=examples.shift();
	   const a=document.createElement('a'); a.download=name;
	   a.href=URL.createObjectURL(new Blob([text]));a.click();
	 };
	</script>`)})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Observations []struct {
			Download struct {
				CSV *struct {
					Rows        *int `json:"data_rows"`
					Columns     int
					Unavailable bool
				}
				Sample string
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil || len(got.Observations) != 5 {
		t.Fatal(err, raw)
	}
	for j, rows := range []int{0, -1, 801, -1, -1} {
		d := got.Observations[j].Download
		if j == 4 {
			if d.CSV != nil {
				t.Error("unexpected CSV metadata on plain text")
			}
		} else if rows < 0 {
			if d.CSV == nil || !d.CSV.Unavailable || d.CSV.Rows != nil {
				t.Errorf("unsupported file %d: %+v", j, d.CSV)
			}
		} else if d.CSV == nil || d.CSV.Unavailable || d.CSV.Rows == nil || *d.CSV.Rows != rows || d.CSV.Columns != []int{3, 0, 2, 0, 0}[j] {
			t.Errorf("file %d: %+v", j, d.CSV)
		}
		if strings.Contains(d.Sample, "last,record") {
			t.Error("full file exposed in limited sample")
		}
	}
}

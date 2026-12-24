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
			Download             struct{ SHA256 string }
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
		if obs[step].Download.SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatalf("CSV mismatch on step %d", step+1)
		}
	}
}

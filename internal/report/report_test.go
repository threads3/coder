package report

import (
	"strings"
	"testing"
)

func TestParseKeepsTextAndRejectsAmbiguity(t *testing.T) {
	table, err := Parse([]byte("\xef\xbb\xbfid,amount,title\r\n00001,-12.30,\"one, \"\"two\"\"\nthree\"\r\n"), ',')
	if err != nil || len(table.Rows) != 1 || table.Rows[0][0] != "00001" || table.Rows[0][1] != "-12.30" || table.Rows[0][2] != "one, \"two\"\nthree" {
		t.Fatalf("%+v, %v", table, err)
	}
	for _, body := range []string{"", "a,a\n1,2", "a, a\n1,2", "a,\n1,2", "a,b\n1", "a,b\n\"unterminated", "a,b\n\xff,2", "a,b\nx,\x00", strings.Repeat("a", MaxInputBytes+1), "name\n" + strings.Repeat("1\n", 10001)} {
		if _, err := Parse([]byte(body), ','); err == nil {
			t.Fatalf("accepted invalid table of %d bytes", len(body))
		}
	}
	empty, err := Parse([]byte("one\ttwo\n"), '\t')
	if err != nil || len(empty.Columns) != 2 || empty.Rows == nil || len(empty.Rows) != 0 {
		t.Fatalf("header-only TSV: %+v %v", empty, err)
	}
}

func TestRenderIsInertAndSelfContained(t *testing.T) {
	payload := `</script><img src=x onerror="alert(1)">`
	detail := Table{Columns: []string{"label", "region"}, Rows: [][]string{{payload, "North"}}}
	p := Page{Title: payload, Note: payload, Detail: detail, Summary: &detail, FilterBy: "region", Metrics: []Metric{{Label: "value", Value: payload}}}
	raw, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	if strings.Contains(html, payload) || strings.Contains(html, "<img") || strings.Contains(html, "ZgotmplZ") || strings.Count(html, "</script>") != 1 || !strings.Contains(html, `\u003c/script\u003e`) || !strings.Contains(html, `default-src 'none'`) {
		t.Fatal("unsafe or incomplete HTML escaping")
	}
	p.FilterBy = "unknown"
	if _, err := Render(p); err == nil {
		t.Error("missing filter column accepted")
	}
	p.FilterBy = ""
	p.Metrics = make([]Metric, 9)
	if _, err := Render(p); err == nil {
		t.Error("too many metrics accepted")
	}
}

func TestMobileLabelsRespectTextAndBoundedPreviews(t *testing.T) {
	table := Table{Columns: []string{`描述 " <img src=x>`, "金额"}, Rows: [][]string{{"001", "-1.20"}}}
	raw, err := Render(Page{Title: "核对", Detail: table, Summary: &table, Chinese: true})
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	if strings.Count(html, `data-label="金额"`) != 2 || strings.Count(html, `class="records"`) != 2 ||
		strings.Contains(html, "<img") || !strings.Contains(html, `data-label="描述 &#34; &lt;img src=x&gt;"`) {
		t.Fatal("both previews should contain escaped text labels")
	}
	table.Columns[0] = strings.Repeat("a", 1025)
	raw, err = Render(Page{Title: "核对", Detail: table})
	if err != nil || strings.Contains(string(raw), `data-label="`) || strings.Contains(string(raw), `class="records"`) {
		t.Fatalf("oversized headers need a plain preview: %v", err)
	}
}

func TestReportSettingsSurviveReplacingTheDetailLine(t *testing.T) {
	detail := Table{Columns: []string{"ID", "Region"}, Rows: [][]string{{"01", "North"}}}
	summary := Table{Columns: []string{"Total"}, Rows: [][]string{{"1"}}}
	raw, err := Render(Page{Title: "Report", Detail: detail, Summary: &summary, FilterBy: "Region", Chinese: true})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	seen := 0
	for i, line := range lines {
		if strings.HasPrefix(line, "const data = ") {
			seen++
			lines[i] = `const data = {"Columns":["ID","Region"],"Rows":[]};`
		}
	}
	if seen != 1 {
		t.Fatalf("found %d detail declarations", seen)
	}
	compact := strings.Join(strings.Fields(strings.Join(lines, "\n")), "")
	for _, declaration := range []string{"constindex=1;", "constzh=true;", `constsummary={"Columns":["Total"],"Rows":[["1"]]};`} {
		if !strings.Contains(compact, declaration) {
			t.Errorf("lost setting after replacing table: %s", declaration)
		}
	}
}

// Package report renders portable, self-contained reports from already
// computed tables. It never evaluates spreadsheet cells or loads resources.
package report

import (
	"bytes"
	_ "embed"
	"encoding/csv"
	"errors"
	"fmt"
	"html/template"
	"io"
	"strings"
	"unicode/utf8"
)

const MaxInputBytes = 1 << 20

//go:embed page.html
var pageSource string

var page = template.Must(template.New("report").Parse(pageSource))

type Table struct {
	Columns []string
	Rows    [][]string
}

// Preview returns a bounded, inert fallback for script-free readers.
func (t Table) Preview() [][]string {
	return t.Rows[:min(len(t.Rows), 50, 1024/max(1, len(t.Columns)))]
}

// CardLabels repeat only short headers in the script-free preview. Keep
// very large headings once in the table instead of multiplying their size
// by every row, including when a large summary is rendered in the browser.
func (t Table) CardLabels() []string {
	remaining := 1024
	for _, column := range t.Columns {
		remaining -= len(column)
		if remaining < 0 {
			return nil
		}
	}
	return t.Columns
}

type Metric struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Page keeps summary and detail independent. Filtering never changes the
// meaning of the overall metrics and never discards rows from the source.
type Page struct {
	Title, Note string
	Metrics     []Metric
	Detail      Table
	Summary     *Table
	FilterBy    string
	Chinese     bool
}

// Parse preserves leading zeroes, whitespace and numeric precision. The
// caller supplies the delimiter from the file format, never a guessed dialect.
func Parse(raw []byte, delimiter rune) (Table, error) {
	if len(raw) > MaxInputBytes || !utf8.Valid(raw) || bytes.ContainsRune(raw, 0) {
		return Table{}, errors.New("table must be UTF-8 text of at most 1 MiB")
	}
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	r.Comma = delimiter
	head, err := r.Read()
	if err != nil || len(head) > 80 {
		return Table{}, errors.New("expected a header with 1 to 80 columns")
	}
	seen := map[string]bool{}
	for _, name := range head {
		key := strings.TrimSpace(name)
		if key == "" || seen[key] {
			return Table{}, errors.New("every column needs a unique, non-blank heading")
		}
		seen[key] = true
	}
	t := Table{Columns: head, Rows: [][]string{}}
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Table{}, fmt.Errorf("invalid table: %w", err)
		}
		if len(t.Rows) >= 10000 || (len(t.Rows)+1)*len(head) > 100000 {
			return Table{}, errors.New("report limit is 10,000 rows and 100,000 cells per table")
		}
		t.Rows = append(t.Rows, row)
	}
	return t, nil
}

// Render encodes data in a JavaScript expression context with html/template.
// All displayed cells, options and annotations are subsequently text nodes.
func Render(p Page) ([]byte, error) {
	if strings.TrimSpace(p.Title) == "" || len(p.Title) > 512 || len(p.Note) > 4096 || len(p.Metrics) > 8 {
		return nil, errors.New("provide a short title, an optional note and up to eight metrics")
	}
	for _, metric := range p.Metrics {
		if strings.TrimSpace(metric.Label) == "" || len(metric.Label) > 256 || len(metric.Value) > 512 {
			return nil, errors.New("use a short label and value for each metric")
		}
	}
	filter := -1
	if p.FilterBy != "" {
		for i, column := range p.Detail.Columns {
			if column == p.FilterBy {
				filter = i
				break
			}
		}
		if filter < 0 {
			return nil, errors.New("filter_by must name a detail column exactly")
		}
	}
	var out bytes.Buffer
	if err := page.Execute(&out, struct {
		Page
		Filter int
	}{p, filter}); err != nil {
		return nil, err
	}
	if out.Len() > 2<<20 {
		return nil, errors.New("rendered page exceeds 2 MiB")
	}
	return out.Bytes(), nil
}

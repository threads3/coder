package t3

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/threads3/threads3/schema"
)

// Optional checks for dated sources. Time windows are chosen from the
// request, never inferred from a hostname, country or a fixed number of days.
type sourceWindow struct {
	From      string   `json:"from,omitempty" desc:"First required ISO calendar date YYYY-MM-DD, inclusive."`
	Through   string   `json:"through,omitempty" desc:"Last required date YYYY-MM-DD in the same time zone, inclusive."`
	Dates     string   `json:"dates,omitempty" desc:"Optional dot path to a JSON array of ISO dates, e.g. daily.time. Otherwise compare visible dates in text."`
	Fields    []string `json:"fields,omitempty" desc:"Optional dot paths to arrays aligned with dates. Require a non-null value on each required date."`
	Published string   `json:"published,omitempty" desc:"Optional dot path to the publication timestamp field in a JSON source, not the access time."`
	Since     string   `json:"since,omitempty" desc:"Earliest publication day YYYY-MM-DD for published."`
}

func (w sourceWindow) validate() error {
	if w.Since != "" || w.Published != "" {
		if _, err := time.Parse(time.DateOnly, w.Since); err != nil || !shortLabel(w.Published) {
			return fmt.Errorf("pair published with since (YYYY-MM-DD)")
		}
		if w.From == "" && w.Through == "" && w.Dates == "" && len(w.Fields) == 0 {
			return nil
		}
	}
	start, a := time.Parse(time.DateOnly, w.From)
	end, b := time.Parse(time.DateOnly, w.Through)
	if a != nil || b != nil || end.Before(start) || end.Sub(start) > 366*24*time.Hour {
		return fmt.Errorf("use an inclusive from and through date (YYYY-MM-DD) up to a year apart")
	}
	if w.Dates != "" && !shortLabel(w.Dates) || len(w.Fields) > 16 || w.Dates == "" && len(w.Fields) != 0 {
		return fmt.Errorf("provide the dates array path for up to 16 aligned fields")
	}
	for _, key := range w.Fields {
		if !shortLabel(key) {
			return fmt.Errorf("use a dot path per field")
		}
	}
	return nil
}

func dotValue(root any, path string) any {
	for key := range strings.SplitSeq(path, ".") {
		obj, _ := root.(map[string]any)
		root = obj[key]
	}
	return root
}

func sourceDate(value any) string {
	v, _ := value.(string)
	if _, err := time.Parse(time.DateOnly, v); err == nil {
		return v
	}
	if d, err := time.Parse(time.RFC3339, v); err == nil {
		return d.Format(time.DateOnly)
	}
	return ""
}

func publishedAfterRetrieval(issued, retrieved string) bool {
	at, err := time.Parse(time.RFC3339, retrieved)
	if err != nil {
		return false
	}
	if d, err := time.Parse(time.RFC3339, issued); err == nil {
		return d.Unix() > at.Unix()
	}
	// Date-only fields may belong to any civil time zone, up to UTC+14.
	return issued > at.UTC().Add(14*time.Hour).Format(time.DateOnly)
}

var calendarDate = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)

func (w sourceWindow) check(body, retrieved string) (reason, detail string) {
	var doc any
	if (w.Published != "" || w.Dates != "") && json.Unmarshal([]byte(body), &doc) != nil {
		return "source_format", "Use a complete JSON response for structured fields."
	}
	if w.Published != "" {
		issued, _ := dotValue(doc, w.Published).(string)
		if d := sourceDate(issued); d == "" || d < w.Since || publishedAfterRetrieval(issued, retrieved) {
			return "freshness", "Publication date is missing, invalid, in the future or too old. Access time is not publication time."
		}
	}
	if w.From == "" {
		return "", ""
	}
	days := map[string]int{}
	if w.Dates != "" {
		rows, ok := dotValue(doc, w.Dates).([]any)
		if !ok {
			return "source_format", "The declared date array is missing."
		}
		var columns [][]any
		for _, key := range w.Fields {
			values, ok := dotValue(doc, key).([]any)
			if !ok || len(values) != len(rows) {
				return "source_format", "Missing or misaligned field: " + key
			}
			columns = append(columns, values)
		}
		for i, raw := range rows {
			date := sourceDate(raw)
			if date == "" || date < w.From || date > w.Through {
				continue
			}
			days[date]++
			for j, col := range columns {
				if text, ok := col[i].(string); col[i] == nil || ok && strings.TrimSpace(text) == "" {
					return "coverage", fmt.Sprintf("Missing %s on %s.", w.Fields[j], date)
				}
			}
		}
	} else {
		for _, d := range calendarDate.FindAllString(body, -1) {
			days[d] = 1
		}
	}
	start, _ := time.Parse(time.DateOnly, w.From)
	for d := start; d.Format(time.DateOnly) <= w.Through; d = d.AddDate(0, 0, 1) {
		key := d.Format(time.DateOnly)
		if days[key] != 1 {
			return "coverage", fmt.Sprintf("Missing or ambiguous date %s. Do not fill it from a snippet or a different period.", key)
		}
	}
	return "", ""
}

func (s *acceptanceState) observeWeb(entry string, b schema.Block, input json.RawMessage, declined bool) {
	if declined {
		s.webDenied = true
		var args struct{ URL string }
		if b.ToolName == "web_fetch" && json.Unmarshal(input, &args) == nil {
			if u, err := url.Parse(args.URL); err == nil && u.Hostname() != "" {
				s.declinedHosts = append(s.declinedHosts, strings.ToLower(u.Hostname()))
			}
		}
		return
	}
	if b.IsError {
		s.webFailures++
		return
	}
	if b.ToolName == "web_search" {
		s.searched = true
		return
	}
	src, ok := s.fetches[b.ToolCallID]
	body, hasHeader := strings.CutPrefix(schema.Text(b.Content), src.header())
	if !ok || !hasHeader || digestOf([]byte(body)) != src.Digest {
		s.webFailures++
		return
	}
	delete(s.fetches, b.ToolCallID)
	s.evidence = append(s.evidence, observation{entry: entry, call: b.ToolCallID, method: "web", path: src.URL, text: body, retrieved: src.Retrieved})
	s.sources = append(s.sources, src)
	s.proof.observed = true
}

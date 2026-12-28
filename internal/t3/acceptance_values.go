package t3

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text excerpts remain useful in prose, but a part of a number is not
// evidence for that number. Look past a misleading first occurrence.
func literalMatch(value, match string) bool {
	if match == "" {
		return true
	}
	for start := 0; start < len(value); {
		at := strings.Index(value[start:], match)
		if at < 0 {
			break
		}
		at += start
		if wholeNumberEdges(value, at, at+len(match)) {
			return true
		}
		start = at + 1
	}
	return false
}

func wholeNumberEdges(s string, lo, hi int) bool {
	first, _ := utf8.DecodeRuneInString(s[lo:hi])
	last, _ := utf8.DecodeLastRuneInString(s[lo:hi])
	if unicode.IsDigit(first) && lo > 0 {
		prev, n := utf8.DecodeLastRuneInString(s[:lo])
		before, _ := utf8.DecodeLastRuneInString(s[:lo-n])
		if unicode.IsDigit(prev) || strings.ContainsRune("-+−", prev) ||
			(prev == '.' || prev == ',') && unicode.IsDigit(before) {
			return false
		}
	}
	if unicode.IsDigit(last) && hi < len(s) {
		next, n := utf8.DecodeRuneInString(s[hi:])
		after, _ := utf8.DecodeRuneInString(s[hi+n:])
		if unicode.IsDigit(next) || (next == '.' || next == ',') && unicode.IsDigit(after) ||
			(next == 'e' || next == 'E') && (unicode.IsDigit(after) || after == '-' || after == '+') {
			return false
		}
	}
	return true
}

func observedPath(input json.RawMessage) string {
	var args struct{ Path string }
	if json.Unmarshal(input, &args) != nil || !filepath.IsLocal(args.Path) {
		return ""
	}
	return filepath.Clean(args.Path)
}

// A small, optional native calculation. Choose a normal executable test
// instead for joins, domain-specific rounding or arbitrary transformations.
// No dynamic expressions, model-supplied expected answers or floating point.
type derivation struct {
	Source  string `json:"source" desc:"Original UTF-8 CSV or TSV in the workspace. Pinned before editing."`
	Op      string `json:"op" desc:"sum, count, min, max or mean. Compare exact decimal values."`
	Column  string `json:"column,omitempty" desc:"Value column header. Omit only for count."`
	Where   string `json:"where,omitempty" desc:"Optional column header to filter by."`
	Equals  string `json:"equals,omitempty" desc:"Exact field value to keep when where is set."`
	Target  string `json:"target" desc:"Saved text report in the workspace. Read this file for evidence."`
	Pattern string `json:"pattern" desc:"RE2 with one numeric capture, matching exactly once in target. Identify the field, never embed an expected answer."`
}

var simpleDecimal = regexp.MustCompile("^[+-]?([0-9]+([.][0-9]*)?|[.][0-9]+)$")

func exactDecimal(value string) (*big.Rat, bool) {
	value = strings.TrimSpace(value)
	if len(value) > 128 || !simpleDecimal.MatchString(value) {
		return nil, false
	}
	return new(big.Rat).SetString(value)
}

func (d derivation) selector() (*regexp.Regexp, error) {
	if d.Source == d.Target || !contractPath(d.Target) || !contractPath(d.Source) ||
		!shortLabel(d.Source) || !shortLabel(d.Target) || len(d.Pattern) > 384 {
		return nil, errors.New("use different workspace paths for source and target and a short capture pattern")
	}
	p, err := regexp.Compile(d.Pattern)
	if err != nil || p.NumSubexp() != 1 {
		return nil, errors.New("use one RE2 capture for the reported decimal value")
	}
	return p, nil
}

func (d derivation) compute(raw []byte) (*big.Rat, error) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	switch strings.ToLower(filepath.Ext(d.Source)) {
	case ".tsv":
		r.Comma = '\t'
	case ".csv":
	default:
		return nil, errors.New("derive requires CSV or TSV input")
	}
	switch d.Op {
	case "count", "min", "max", "mean", "sum":
	default:
		return nil, errors.New("unknown operation, use a test for custom calculations")
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, errors.New("expected UTF-8 source data")
	}
	header, err := r.Read()
	if err != nil || len(header) > 2048 {
		return nil, errors.New("cannot read the source header")
	}
	cols := map[string]int{}
	for i, name := range header {
		if _, dup := cols[name]; name == "" || dup {
			return nil, errors.New("need nonempty, unique headers")
		}
		cols[name] = i
	}
	col, hasCol := cols[d.Column]
	filter, hasFilter := cols[d.Where]
	if d.Op != "count" && !hasCol || d.Op == "count" && d.Column != "" ||
		d.Where != "" && !hasFilter || d.Where == "" && d.Equals != "" {
		return nil, errors.New("check exact source headers and filter, omit column for count")
	}
	r.ReuseRecord = true
	out := new(big.Rat)
	var count int64
	for i := 1; ; i++ {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || i > 200000 {
			return nil, errors.New("malformed or oversized table, use a parser test")
		}
		if hasFilter && row[filter] != d.Equals {
			continue
		}
		count++
		if d.Op == "count" {
			continue
		}
		n, ok := exactDecimal(row[col])
		if !ok {
			return nil, fmt.Errorf("non-decimal value in data record %d", i)
		}
		switch d.Op {
		case "min", "max":
			if count == 1 || d.Op == "min" && n.Cmp(out) < 0 || d.Op == "max" && n.Cmp(out) > 0 {
				out.Set(n)
			}
		default:
			out.Add(out, n)
		}
	}
	switch {
	case d.Op == "count":
		out.SetInt64(count)
	case count == 0:
		return nil, errors.New("no qualifying records, use a test for an explicit empty-set convention")
	case d.Op == "mean":
		out.Quo(out, new(big.Rat).SetInt64(count))
	}
	return out, nil
}

func (d derivation) compare(data, result []byte) (string, string) {
	re, err := d.selector()
	if err != nil || !utf8.Valid(result) {
		return "target", ""
	}
	text := string(result)
	m := re.FindAllStringSubmatchIndex(text, 2)
	if len(m) != 1 || m[0][2] < 0 || !wholeNumberEdges(text, m[0][2], m[0][3]) {
		return "target", ""
	}
	got, ok := exactDecimal(text[m[0][2]:m[0][3]])
	if !ok {
		return "target", ""
	}
	want, err := d.compute(data)
	if err != nil {
		return "source", ""
	}
	if got.Cmp(want) != 0 {
		return "value", fmt.Sprintf("Expected %s from the source, observed %s in the report.", want.RatString(), got.RatString())
	}
	return "", ""
}

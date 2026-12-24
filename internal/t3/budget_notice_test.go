package t3

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/log"
)

func TestClosestLimitUsesMeasuredRunUsage(t *testing.T) {
	now := time.Now()
	cfg := Budget{MaxTurns: 12, MaxInputTokens: 200, MaxOutputTokens: 40, MaxDuration: time.Minute, MaxCostUSD: 1}
	for _, tc := range []struct {
		usage    deep.BudgetUsage
		resource string
	}{
		{deep.BudgetUsage{}, ""},
		{deep.BudgetUsage{Turns: 8, InputTokens: 149, OutputTokens: 29, CostUSD: .74}, ""},
		{deep.BudgetUsage{Turns: 9}, "turns"},
		{deep.BudgetUsage{Turns: 3, InputTokens: 150}, "input_tokens"},
		{deep.BudgetUsage{Turns: 3, InputTokens: 150, OutputTokens: 35}, "output_tokens"},
		{deep.BudgetUsage{Turns: 3, StartedAt: now.Add(-48 * time.Second)}, "duration_seconds"},
		{deep.BudgetUsage{Turns: 10, CostUSD: .98}, "cost_usd"},
		{deep.BudgetUsage{Turns: 12, CostUSD: .98}, ""},
		{deep.BudgetUsage{Turns: 10, InputTokens: 200}, ""},
		{deep.BudgetUsage{Turns: 2, StartedAt: now.Add(time.Minute)}, ""},
	} {
		snapshot, ok := closestLimit(cfg, tc.usage, now)
		if ok != (tc.resource != "") || snapshot.Reason != tc.resource {
			t.Errorf("usage %+v: got %+v (%v), want %q", tc.usage, snapshot, ok, tc.resource)
		}
	}
	if _, ok := closestLimit(Budget{}, deep.BudgetUsage{Turns: 100}, now); ok {
		t.Error("unlimited run got a notice")
	}
}

func TestBudgetNoticePreservesToolsAndNextInput(t *testing.T) {
	var calls atomic.Int32
	s := safetyFixture(t, t.TempDir(), nil, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		i := calls.Add(1)
		advisory := strings.Contains(requestText(req), "Run limit approaching.")
		if advisory != (i == 2) || (len(req.Tools) == 0) != (i == 3) {
			t.Errorf("request %d: advisory %v, tools %d", i, advisory, len(req.Tools))
		}
		switch i {
		case 1:
			sseTool(w, "first", "write_file", `{"path":"first.txt","content":"a"}`)
		case 2:
			sseTool(w, "second", "write_file", `{"path":"second.txt","content":"b"}`)
		default:
			sseReply(w, map[string]any{"content": "response"}, "stop")
		}
	})
	s.cfg.Budget = Budget{MaxTurns: 2}
	if _, err := s.rebuild(s.model); err != nil {
		t.Fatal(err)
	}
	const thread = "notice"
	r, err := s.Run(t.Context(), thread, "write two files", func(Event) error { return nil })
	if err != nil || r.Status != Blocked || r.Reason != "budget_exhausted:turns" {
		t.Fatalf("first run %+v %v", r, err)
	}
	r, err = s.Run(t.Context(), thread, "next input", func(Event) error { return nil })
	if err != nil || r.Status != Completed || calls.Load() != 4 {
		t.Fatalf("next run %+v %v (%d calls)", r, err, calls.Load())
	}
	entries, err := s.a.Entries(t.Context(), thread)
	if err != nil {
		t.Fatal(err)
	}
	notices, stops := 0, 0
	for i, e := range entries {
		if deep.BudgetExhausted.Is(e) {
			stops++
		}
		if !budgetNotice.Is(e) {
			continue
		}
		notices++
		data, err := budgetNotice.Decode(e)
		if err != nil || data.Reason != "turns" || data.Used != 1 || data.Limit != 2 || i+1 == len(entries) || !log.Message.Is(entries[i+1]) {
			t.Fatalf("notice %+v, %v", data, err)
		}
	}
	if notices != 1 || stops != 1 {
		t.Fatalf("notices=%d stops=%d", notices, stops)
	}
}

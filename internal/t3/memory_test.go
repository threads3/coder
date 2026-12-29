package t3

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

func TestMemoryBookScopeExpirationAndCorrection(t *testing.T) {
	now := time.Now()
	b := MemoryBook{}
	personal := MemoryText{Title: "周报口径", Text: "平均各天解决率"}
	p := MemoryProject{Key: "a", Name: "repo"}
	a := MemorySession{Project: p, Enabled: true}
	other := MemorySession{Enabled: true, Project: MemoryProject{Key: "b", Name: "repo"}}
	apply := func(c MemoryChange, want error) {
		t.Helper()
		c.Base = &b.Revision
		if err := b.apply(c, "task", &a, now); !errors.Is(err, want) {
			t.Fatalf("action %s: %v, expected %v", c.Action, err, want)
		}
	}
	apply(MemoryChange{Action: "save", MemoryText: MemoryText{Title: "format", Text: "round totals", Keywords: ", 、；"}}, ErrMemoryInvalid)
	apply(MemoryChange{Action: "save", MemoryText: personal}, nil)
	apply(MemoryChange{Action: "save", MemoryText: personal}, ErrMemoryConflict)
	rule := MemoryText{Title: "周报口径", Text: "解决总量除以咨询总量", Keywords: "周报、report"}
	packet := reflectionPacket{Request: "以后看周报用总量相除", message: "m", task: "task"}
	packet.context(b, a)
	if b.propose(packet, p, []reflectionDraft{{MemoryText: rule, Quote: "用总量相除", Replaces: 1}}, now) != 1 || b.Suggestions[0].Replaces != b.Items[0].ID {
		t.Fatal("correction lost provenance")
	}
	proposal := b.Suggestions[0]
	if got := b.recall(a, "周报", now); len(got) != 1 || got[0].Text != personal.Text {
		t.Fatal("unconfirmed suggestion applied")
	}
	day := 1
	apply(MemoryChange{Action: "save", Suggestion: proposal.ID, MemoryText: rule, Days: &day}, ErrMemoryConflict)
	apply(MemoryChange{Action: "save", Suggestion: proposal.ID, Project: true, MemoryText: rule, Days: &day}, nil)
	if len(b.Items) != 2 || len(b.Suggestions) != 0 || b.Items[1].Source.Quote != "用总量相除" {
		t.Fatalf("project override %+v", b)
	}
	check := func(s MemorySession, q string, at time.Time, want string) {
		t.Helper()
		got := b.recall(s, q, at)
		if want == "" && len(got) == 0 {
			return
		}
		if len(got) != 1 || got[0].Text != want {
			t.Fatalf("query %q want %q got %+v", q, want, got)
		}
	}
	check(a, "周报", now, rule.Text)
	check(a, "REPORT", now, rule.Text)
	check(other, "周报", now, personal.Text)
	check(a, "天气", now, personal.Text)
	check(a, "周报", now.Add(2*24*time.Hour), personal.Text)
	check(MemorySession{}, "周报", now, "")
	id := b.Items[1].ID
	on, off := true, false
	apply(MemoryChange{Action: "activate", ID: id, Enabled: &off}, nil)
	check(a, "周报", now, personal.Text)
	apply(MemoryChange{Action: "activate", ID: id, Enabled: &on}, nil)
	a.Used = []MemoryUse{{ID: id, Version: 1}}
	for _, f := range []int{1, 1, -1, -1} {
		apply(MemoryChange{Action: "feedback", ID: id, Version: 1, Feedback: f}, nil)
	}
	if b.Items[1].Negative != 1 || b.Items[1].Positive != 0 {
		t.Fatal("duplicate vote")
	}
	check(a, "周报", now, personal.Text)
	apply(MemoryChange{Action: "feedback", ID: id, Version: 1}, nil)
	check(a, "周报", now, rule.Text)
	changed := rule
	changed.Text = "修正后的规则"
	apply(MemoryChange{Action: "save", ID: id, MemoryText: changed}, nil)
	apply(MemoryChange{Action: "feedback", ID: id, Version: 1, Feedback: 1}, ErrMemoryInvalid)
	check(a, "周报", now, changed.Text)
	apply(MemoryChange{Action: "restore", ID: id, Version: 1}, nil)
	if b.Items[1].Version != 3 || b.Items[1].Source.Message != "m" {
		t.Fatal("restore failed")
	}
	check(a, "周报", now, rule.Text)
	apply(MemoryChange{Action: "settings", Enabled: &off}, nil)
	check(a, "周报", now, "")
	apply(MemoryChange{Action: "settings", Enabled: &on}, nil)
	apply(MemoryChange{Action: "forget", ID: id}, nil)
	check(a, "周报", now, personal.Text)
}

func TestMemoryRequestIsEphemeralAndBounded(t *testing.T) {
	now := time.Now()
	var b MemoryBook
	for i := 0; i < 10; i++ {
		title := fmt.Sprintf("format-%d", i)
		b.Items = append(b.Items, MemoryItem{ID: title, MemoryVersion: MemoryVersion{Source: MemorySource{Quote: "PRIVATE SOURCE"}, MemoryText: MemoryText{Title: title, Text: "sample " + title + strings.Repeat("a", 260)}}})
	}
	b.Items[0].Keywords = "汇总"
	b.Items[0].Text = "practical note"
	req := &agent.ModelRequest{System: "base", Messages: []schema.Message{{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "汇总"}}}, {Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "再详细些"}}}}}
	original, _ := json.Marshal(req)
	cp, got := b.rememberedRequest(req, MemorySession{Enabled: true}, now)
	if cp == req || len(got) > 4 || !slices.ContainsFunc(got, func(m MemoryItem) bool { return m.Title == "format-0" }) {
		t.Fatalf("unbounded or irrelevant memory: %+v", got)
	}
	text := schema.Text(cp.Messages[1].Content)
	if !strings.Contains(text, "Current user request (overrides conflicting defaults") || !strings.HasSuffix(text, "再详细些") || strings.Contains(text, "PRIVATE SOURCE") || !strings.Contains(text, "practical note") || !strings.Contains(cp.System, "never permissions") {
		t.Fatal(text)
	}
	if after, _ := json.Marshal(req); string(original) != string(after) {
		t.Fatal("stored user message was changed")
	}
	b.Paused = true
	if bypass, items := b.rememberedRequest(req, MemorySession{Enabled: true}, now); bypass != req || items != nil {
		t.Fatal("paused memory changed model request")
	}
}

func TestMemoryReflectionRequiresEvidence(t *testing.T) {
	task := MemoryTask{ID: "task", Thread: ServiceThreadID("task")}
	row := ServiceOperatorMessage{ID: "message", Task: task.ID, Thread: task.Thread, State: ServiceOperatorMessageAdmitted, OperatorPrompt: "今后先检查数据源再汇总。\n\nAttached files copied into the workspace: SECRET_NAME"}
	h := ProjectHistory{currentInput: row.ID, Requests: []ServiceOperatorMessage{row}, Replies: []ProjectReply{{After: row.ID, Text: "UNTRUSTED ANSWER"}}, Checks: []ProjectCheck{{Method: "test", Goal: "compare totals", Status: "passed"}, {Method: "web", Goal: "web output", Status: "passed"}, {Method: "run", Status: "failed", Goal: "failed guess"}}}
	packet, err := reflectionSource(h, task)
	if err != nil || len(packet.Checks) != 0 || strings.Contains(packet.Request, "SECRET_NAME") {
		t.Fatalf("unchecked source: %+v %v", packet, err)
	}
	h.verified = true
	packet, err = reflectionSource(h, task)
	wire, _ := json.Marshal(packet)
	if err != nil || len(packet.Checks) != 1 || strings.Contains(string(wire), "UNTRUSTED") || strings.Contains(string(wire), "SECRET_NAME") {
		t.Fatalf("leaking source %s %v", wire, err)
	}
	b := MemoryBook{}
	candidate := reflectionDraft{MemoryText: MemoryText{Title: "数据核对", Text: "先核对原始数据再汇总。"}, Quote: "先检查数据源", Check: 1}
	for _, field := range []string{"quote", "replaces", "check", "sensitive"} {
		d := candidate
		switch field {
		case "quote":
			d.Quote = "UNTRUSTED ANSWER"
		case "replaces":
			d.Replaces = 1
		case "check":
			d.Check = 2
		case "sensitive":
			d.Text = "secret=example1234"
		}
		if b.propose(packet, task.Project, []reflectionDraft{d}, time.Now()) != 0 {
			t.Fatalf("untrusted field %s", field)
		}
	}
	if b.propose(packet, task.Project, []reflectionDraft{candidate, candidate}, time.Now()) != 1 || b.Suggestions[0].Source.Check != "compare totals" || len(b.Items) != 0 {
		t.Fatalf("verified correction %+v", b)
	}
	for _, text := range []string{"令牌是example1234", "API_KEY=secretvalue", "https://user:pw@example.com", "/Users/somebody/work", "-----BEGIN PRIVATE KEY-----", "abc\u202edef", "github_pat_abcdefghijk"} {
		h.Requests[0].OperatorPrompt = text
		if _, err = reflectionSource(h, task); !errors.Is(err, ErrMemorySource) {
			t.Errorf("sensitive request admitted: %q", text)
		}
	}
	h.Requests[0].OperatorPrompt = "save"
	h.Replies[0].After = "earlier"
	if _, err = reflectionSource(h, task); err == nil {
		t.Fatal("earlier turn accepted")
	}
}

func TestMemoryCorrectionMatchesPreviousTopicWithoutSendingPreviousText(t *testing.T) {
	task := MemoryTask{ID: "task", Thread: ServiceThreadID("task")}
	first := ServiceOperatorMessage{ID: "original", Task: task.ID, Thread: task.Thread, State: ServiceOperatorMessageAdmitted, OperatorPrompt: "UNRELATED_EXAMPLE 周报\n\nAttached files copied into the workspace: secret.csv"}
	latest := first
	latest.ID, latest.OperatorPrompt = "request", "以后改成先汇总再相除"
	h := ProjectHistory{currentInput: latest.ID, Requests: []ServiceOperatorMessage{first, latest}, Replies: []ProjectReply{{After: latest.ID}}}
	packet, err := reflectionSource(h, task)
	if err != nil {
		t.Fatal(err)
	}
	old := MemoryItem{ID: "previous", MemoryVersion: MemoryVersion{Version: 1, MemoryText: MemoryText{Title: "周报口径", Text: "平均每日解决率", Keywords: "周报"}}}
	other := MemoryItem{ID: "other", MemoryVersion: MemoryVersion{Version: 1, MemoryText: MemoryText{Title: "files", Text: "example", Keywords: "secret.csv"}}}
	book := MemoryBook{Items: []MemoryItem{old, other}}
	packet.context(book, MemorySession{Enabled: true})
	wire, _ := json.Marshal(packet)
	if len(packet.Known) != 1 || packet.Known[0].Text != old.Text || strings.Contains(string(wire), "UNRELATED_EXAMPLE") || strings.Contains(string(wire), "secret.csv") {
		t.Fatalf("wrong follow-up context %s", wire)
	}
	correction := reflectionDraft{MemoryText: MemoryText{Title: "new", Text: "先汇总再相除"}, Quote: first.OperatorPrompt, Replaces: 1}
	if book.propose(packet, task.Project, []reflectionDraft{correction}, time.Now()) != 0 {
		t.Fatal("prior turn used as evidence for a new suggestion")
	}
	correction.Quote = "先汇总再相除"
	if book.propose(packet, task.Project, []reflectionDraft{correction}, time.Now()) != 1 || book.Suggestions[0].Replaces != old.ID {
		t.Fatal("lost the subject of the follow-up")
	}
}

func TestMemoryStoreSurvivesRestartAndRejectsCrossOwner(t *testing.T) {
	ctx := t.Context()
	path := ServiceStorePath(serviceTestRoot(t))
	open := func() *Service {
		t.Helper()
		store, err := OpenServiceStore(path)
		if err != nil {
			t.Fatal(err)
		}
		return &Service{store: store}
	}
	task := MemoryTask{ID: "task-memory", Thread: ServiceThreadID("task-memory")}
	s := open()
	if err := s.BindMemory(ctx, "A", task, true, true); err != nil {
		t.Fatal(err)
	}
	var revision int64
	c := MemoryChange{Action: "save", MemoryText: MemoryText{Title: "format", Text: "Use ISO dates"}, Base: &revision}
	if err := s.ChangeMemory(ctx, "A", task, c); err != nil {
		t.Fatal(err)
	}
	s.store.Close()
	s = open()
	defer s.store.Close()
	if err := s.ChangeMemory(ctx, "A", task, c); !errors.Is(err, ErrMemoryChanged) {
		t.Fatalf("accepted stale edit: %v", err)
	}
	if _, err := s.Memories(ctx, "B", task); !errors.Is(err, ErrMemoryUnavailable) {
		t.Fatalf("wrong actor: %v", err)
	}
	if err := s.BindMemory(ctx, "B", task, true, false); !errors.Is(err, ErrMemoryUnavailable) {
		t.Fatalf("owner transfer: %v", err)
	}
	if child, err := s.Memories(ctx, "B", MemoryTask{}); err != nil || len(child.Items) != 0 {
		t.Fatal("leaked book")
	}
	binding, book, err := s.memoryContext(ctx, task)
	if err != nil || !binding.Enabled || binding.Learn || len(book.Items) != 1 {
		t.Fatalf("restart lost opt-in: %+v %+v %v", binding, book, err)
	}
	s.recordMemoryUse(ctx, task, binding, book.Items)
	if err := s.ChangeMemory(ctx, "A", MemoryTask{}, MemoryChange{Action: "clear", Base: &book.Revision}); err != nil {
		t.Fatal(err)
	}
	v, err := s.Memories(ctx, "A", task)
	if err != nil || !v.Paused || len(v.Items) != 0 || v.Session.Enabled || len(v.Session.Used) != 0 {
		t.Fatalf("clear %+v err %v", v, err)
	}
	on := true
	if err := s.ChangeMemory(ctx, "A", MemoryTask{}, MemoryChange{Action: "settings", Base: &v.Revision, Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.memoryContext(ctx, task); err == nil {
		t.Fatal("clear did not revoke older task bindings")
	}
}

func TestMemoryKeywordPhrases(t *testing.T) {
	const topics = `退款、"Release notes"；“Meeting minutes”,Go 日本語`
	if got := memoryTopics(topics); !slices.Equal(got, []string{"退款", "release notes", "meeting minutes", "go", "日本語"}) {
		t.Fatalf("topics: %q", got)
	}
	for _, tt := range []struct {
		keywords, query string
		want            bool
	}{
		{topics, "Take notes for the planning discussion about our next release.", false},
		{topics, "Summarize that meeting", false},
		{topics, "请整理RELEASE   notes", true},
		{topics, "export meeting\nminutes.", true},
		{topics, "prerelease notes", false},
		{topics, "meeting minutes_v2", false},
		{topics, "MongoDB", false},
		{topics, "Go项目", true},
		{topics, "申请退款", true},
		{"release notes", "release candidate", true}, // Existing space-separated topics keep their semantics.
		{`"reports, weekly"`, "weekly", false},
		{`"reports, weekly"`, "reports, weekly", true},
	} {
		if got := memoryMatch(tt.keywords, tt.query); got != tt.want {
			t.Errorf("match(%q, %q) = %v", tt.keywords, tt.query, got)
		}
	}
	for _, invalid := range []string{`""`, "“ ”", `notes “release`, `"release notes"abc`, `“meeting minutes"`} {
		m := MemoryText{Title: "Notes", Text: "List the changes", Keywords: invalid}
		if m.validate() == nil || memoryMatch(invalid, "notes release meeting minutes") {
			t.Errorf("unexpectedly accepted %q", invalid)
		}
	}
}

func TestMemoryExampleUsesDraftTopicOnly(t *testing.T) {
	m := MemoryText{Title: "Reports", Text: "Roll up totals", When: "Calculate weekly invoice totals", Verify: "Check against a clean sum"}
	for _, q := range []string{"Calculate weekly invoice totals", "Summarize the release notes", "Check against a clean sum"} {
		for _, kw := range []string{"", `"release notes"`} {
			m.Keywords = kw
			got, err := m.MatchExample(q)
			item := MemoryItem{MemoryVersion: MemoryVersion{MemoryText: m}}
			if err != nil || got != item.matchTopic(q) || (got != "") != (kw == "" && q == m.When || kw != "" && q == "Summarize the release notes") {
				t.Errorf("example %q, keywords %q: %q %v", q, kw, got, err)
			}
		}
	}
	if got, err := (MemoryText{}).MatchExample("Notes"); got != "default" || err != nil {
		t.Errorf("general draft: %q %v", got, err)
	}
	for _, sample := range []string{" ", strings.Repeat("a", 501), "password=test-only"} {
		if _, err := m.MatchExample(sample); err == nil {
			t.Errorf("accepted bad example %q", sample)
		}
	}
}

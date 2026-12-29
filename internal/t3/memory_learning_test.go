package t3

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

func memoryRequest(prompts ...string) *agent.ModelRequest {
	req := &agent.ModelRequest{}
	for _, p := range prompts {
		req.Messages = append(req.Messages, schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: p}}})
	}
	return req
}

func TestMemoryLatestTopicWins(t *testing.T) {
	book := MemoryBook{Items: []MemoryItem{
		{ID: "weekly", MemoryVersion: MemoryVersion{MemoryText: MemoryText{Title: "周报", Text: "按自然周汇总", Keywords: "周报"}}},
		{ID: "invoice", MemoryVersion: MemoryVersion{MemoryText: MemoryText{Title: "发票", Text: "核对税号", Keywords: "发票"}}},
	}}
	for _, c := range []struct{ query, want string }{
		{"把发票上的税号找出来", "invoice"}, {"北京明天天气怎样？", ""}, {"再短些", "weekly"}, {"以后改成先汇总再相除", "weekly"},
	} {
		req := memoryRequest("写周报", c.query)
		_, got := book.rememberedRequest(req, MemorySession{Enabled: true}, time.Now())
		if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || got[0].ID != c.want) {
			t.Errorf("switching to %q expected %q, got %d notes", c.query, c.want, len(got))
		}
	}
}

func TestMemorySuggestWithoutRecall(t *testing.T) {
	book := MemoryBook{Automatic: true}
	s := MemorySession{Enabled: true}
	yes, no := true, false
	if err := book.apply(MemoryChange{Action: "session", Base: &book.Revision, Enabled: &no, Automatic: &yes}, "a", &s, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s.Enabled || !s.Learn {
		t.Fatalf("wanted private suggestions without using saved notes, got use=%t learn=%t", s.Enabled, s.Learn)
	}
}

func TestMemoryProcedureSelectionAndPriority(t *testing.T) {
	now := time.Now()
	s := MemorySession{Enabled: true, Project: MemoryProject{Key: "a"}}
	book := MemoryBook{}
	update := func(c MemoryChange, want error) {
		t.Helper()
		c.Base = &book.Revision
		if err := book.apply(c, "task", &s, now); !errors.Is(err, want) {
			t.Fatalf("action %q: %v, want %v", c.Action, err, want)
		}
	}
	method := MemoryText{Title: "周报", When: "汇总工单数据并计算整体解决率", Text: "总解决量除以总咨询量", Verify: "从原始表独立重算，并与交付文件比对"}
	bad := method
	bad.Verify = ""
	update(MemoryChange{Action: "save", MemoryText: bad}, ErrMemoryInvalid)
	bad = method
	bad.When = "access_token=NOTAREALCREDENTIAL"
	update(MemoryChange{Action: "save", MemoryText: bad}, ErrMemorySensitive)
	update(MemoryChange{Action: "save", MemoryText: method, Project: true}, nil)
	m := book.Items[0]
	m.Source.Quote = "private example"
	book.Items[0] = m
	selected := func(prompt, reason string) {
		t.Helper()
		req := memoryRequest(prompt)
		cp, items := book.rememberedRequest(req, s, now)
		if reason == "" {
			if cp != req || len(items) > 0 {
				t.Fatal(prompt, items)
			}
			return
		}
		if len(items) != 1 || items[0].match != reason {
			t.Fatalf("%q: wanted %s got %+v", prompt, reason, items)
		}
		text := schema.Text(cp.Messages[0].Content)
		if !strings.Contains(text, `"verify":"`+method.Verify) || !strings.Contains(text, `"steps":"`+method.Text) || strings.Contains(text, "private example") {
			t.Fatalf("bad projection: %s", text)
		}
	}
	selected("请把本月的工单按组统计，再给我整体解决率", "situation")
	selected("明天天气", "")
	selected("请检查这里的交付文件", "")
	selected("统计数据", "")
	yes := true
	pin := MemoryChange{Action: "priority", Enabled: &yes, ID: m.ID, Version: m.Version}
	s.Project.Key = "other"
	update(pin, ErrMemoryChanged)
	s.Project.Key = "a"
	update(pin, nil)
	selected("这次也照之前的做法", "selected")
	s.Used = []MemoryUse{{ID: m.ID, Version: m.Version}}
	update(MemoryChange{Action: "feedback", ID: m.ID, Version: m.Version, Feedback: -1}, nil)
	selected("汇总工单数据并计算整体解决率", "")
	update(pin, ErrMemoryChanged)
	update(MemoryChange{Action: "feedback", ID: m.ID, Version: m.Version, Feedback: 0}, nil)
	update(pin, nil)
	changed := method
	changed.Verify = "检查原始表再重算并比较交付文件"
	update(MemoryChange{Action: "save", ID: m.ID, MemoryText: changed}, nil)
	selected("这次也照之前的做法", "")
	update(pin, ErrMemoryChanged)
	update(MemoryChange{Action: "restore", ID: m.ID, Version: 1}, nil)
	selected("这次也照之前的做法", "")
	selected("汇总工单数据", "situation")
	if book.Items[0].Version != 3 || book.Items[0].Verify != method.Verify {
		t.Fatal("procedure restore lost validation")
	}
	if !memoryMatch("Go,Python", "用Go写") || memoryMatch("go", "MongoDB") || memoryMatch("go", "gogo") {
		t.Fatal("keyword boundaries")
	}
}

func TestMemoryReflectionSelectedTurnsAndProof(t *testing.T) {
	now := time.Now()
	task := MemoryTask{ID: "t", Thread: "s", Project: MemoryProject{Key: "A"}}
	row := func(id, text string) ServiceOperatorMessage {
		return ServiceOperatorMessage{ID: id, Task: task.ID, Thread: task.Thread, State: ServiceOperatorMessageAdmitted, OperatorPrompt: text}
	}
	h := ProjectHistory{currentInput: "last", Requests: []ServiceOperatorMessage{row("first", "周报用总量相除\n\nAttached files copied into the workspace: secret.csv"), row("private", "not selected"), row("correction", "以后要独立复算"), row("last", "把修正后的报告交付")}, Replies: []ProjectReply{{After: "last", Text: "irrelevant model response"}}, Checks: []ProjectCheck{{Goal: "核验导出的文件", Method: "test", Status: "passed"}}, verified: true, retried: true}
	p, err := reflectionSource(h, task)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "周报") || strings.Contains(string(raw), "private") || len(p.Earlier) > 0 {
		t.Fatal("automatic review exposed earlier messages")
	}
	for _, ids := range [][]string{{"last"}, {"first", "first"}, {"missing"}, {"first", "correction", "private", "a", "b"}} {
		if p.selectEarlier(h, task, ids) == nil {
			t.Fatalf("accepted %q", ids)
		}
	}
	for _, other := range []ServiceOperatorMessage{row("first", "password=test1234"), row("first", strings.Repeat("x", 601)), row("first", "来源错误"), row("first", "错误会话"), row("first", "未接收")} {
		if other.OperatorPrompt == "来源错误" {
			other.Task = "other"
		}
		if other.OperatorPrompt == "错误会话" {
			other.Thread = "other"
		}
		if other.OperatorPrompt == "未接收" {
			other.State = "queued"
		}
		tmp := h
		tmp.Requests = []ServiceOperatorMessage{other, h.Requests[3]}
		if p.selectEarlier(tmp, task, []string{"first"}) == nil {
			t.Fatal("untrusted source")
		}
	}
	if err := p.selectEarlier(h, task, []string{"correction", "first"}); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(p)
	if len(p.Earlier) != 2 || p.Earlier[0] != "周报用总量相除" || !p.Retried {
		t.Fatalf("bad provenance: %s", raw)
	}
	for _, secret := range []string{"secret.csv", "not selected", "irrelevant model response", "correction", "first"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("leak: %s", secret)
		}
	}
	d := reflectionDraft{MemoryText: MemoryText{Title: "周报", Text: "用总量相除", When: "统计周报", Verify: "独立复算"}, Quote: "以后要独立复算", Check: 1}
	var b MemoryBook
	for _, variant := range []string{"omitted", "unsafe", "missing proof", "unknown proof"} {
		v := d
		switch variant {
		case "omitted":
			v.Quote = "not selected"
		case "unsafe":
			v.Verify = "api_key=badstring"
		case "missing proof":
			v.Check = 0
		case "unknown proof":
			v.Check = 2
		}
		if b.propose(p, task.Project, []reflectionDraft{v}, now) != 0 {
			t.Fatal("unsafe procedure accepted", variant)
		}
	}
	if b.propose(p, task.Project, []reflectionDraft{d}, now) != 1 || len(b.Items) != 0 || b.Suggestions[0].Source.Message != "correction" || !b.Suggestions[0].Source.Retried {
		t.Fatal("proposal not traceable")
	}
	if b.propose(p, task.Project, []reflectionDraft{d}, now) != 0 {
		t.Fatal("double counted proof")
	}
	p.task = "independent"
	if b.propose(p, task.Project, []reflectionDraft{d}, now) != 1 || len(b.Suggestions) != 1 || len(b.Suggestions[0].AlsoSeen) != 1 {
		t.Fatal("duplicate flooded pending queue")
	}
	if b.propose(p, task.Project, []reflectionDraft{d}, now) != 0 {
		t.Fatal("counted a task twice")
	}
	if b.propose(p, MemoryProject{Key: "B"}, []reflectionDraft{d}, now) != 1 || len(b.Suggestions) != 2 {
		t.Fatal("merged unrelated projects")
	}
}

func TestMemoryUsageCountsAndInvalidation(t *testing.T) {
	ctx := t.Context()
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Service{store: store}
	task := func(id string) MemoryTask { return MemoryTask{ID: id, Thread: ServiceThreadID(id)} }
	a, b := task("memory1"), task("memory2")
	owner := "owner"
	rev := int64(0)
	change := func(c MemoryChange) {
		t.Helper()
		c.Base = &rev
		if err := s.ChangeMemory(ctx, owner, MemoryTask{}, c); err != nil {
			t.Fatal(err)
		}
		rev++
	}
	y := true
	change(MemoryChange{Action: "settings", Automatic: &y})
	change(MemoryChange{Action: "save", MemoryText: MemoryText{Title: "Report", Text: "Use metric units"}})
	bind := func(m MemoryTask, use bool) (memoryBinding, MemoryBook) {
		if err := s.BindMemory(ctx, owner, m, use, true); err != nil {
			t.Fatal(err)
		}
		binding, book, err := s.memoryContext(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return binding, book
	}
	binding, book := bind(a, false)
	packet := reflectionPacket{Request: "New report"}
	packet.context(book, binding.MemorySession)
	if !binding.Learn || binding.Enabled || len(packet.Known) != 0 || len(book.recall(binding.MemorySession, "report", time.Now())) != 0 {
		t.Fatal("suggestion-only mode sent memory")
	}
	binding, book = bind(a, true)
	matches := book.recall(binding.MemorySession, "report", time.Now())
	s.recordMemoryUse(ctx, a, binding, matches)
	s.recordMemoryUse(ctx, a, binding, matches)
	second, _ := bind(b, true)
	s.recordMemoryUse(ctx, b, second, matches)
	v, err := s.Memories(ctx, owner, a)
	if err != nil || v.Revision != rev || v.Items[0].Sessions != 2 || v.Items[0].LastUsed == 0 || len(v.Session.Used) != 1 || v.Session.Used[0].Reason != "default" {
		t.Fatalf("bad activity counts %+v %v", v, err)
	}
	if err := s.updateMemory(ctx, owner, a, func(b *MemoryBook, _ *memoryBinding) error {
		b.Items[0].LastUsed = time.Now().Add(-92 * 24 * time.Hour).UnixMilli()
		b.activityChanged = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	existing, aged, err := s.memoryContext(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	s.recordMemoryUse(ctx, a, existing, aged.Items)
	v, err = s.Memories(ctx, owner, a)
	if err != nil || v.Items[0].Sessions != 2 || v.Items[0].LastUsed < aged.Items[0].LastUsed+1 || v.Revision != rev {
		t.Fatal("repeat usage did not refresh the day independently of votes and versions")
	}
	change(MemoryChange{Action: "save", ID: matches[0].ID, MemoryText: MemoryText{Title: "Report", Text: "Use precise metric units"}})
	s.recordMemoryUse(ctx, a, binding, matches)
	v, err = s.Memories(ctx, owner, a)
	if err != nil || v.Items[0].Sessions != 0 || v.Items[0].History[0].Sessions != 2 {
		t.Fatal("stale usage moved to new version")
	}
}

func TestMemoryProcedureRelevance(t *testing.T) {
	// A real review used "from the source data" and "deliver" for a report.
	// A delivery checklist shares both phrases but is unrelated to the report.
	for _, c := range []struct {
		when, prompt string
		want         bool
	}{
		{"从源数据生成汇总周报并准备交付时", "请用 tickets.csv 中的数据写一份工单周报，逐周给出解决率，交付 weekly.md。", true},
		{"从源数据生成汇总周报并准备交付时", "如果我要从源数据生成一份交付清单，这属于什么类型的文档？只给一个名称，不做文件处理。", false},
		{"从源数据生成汇总周报并准备交付时", "从源数据生成汇总周报并准备交付时先做什么？", true},
		{"When generating weekly refund reports from data", "Create the weekly report for refund requests", true},
		{"When generating weekly refund reports from data", "When generating a chart from data choose an axis", false},
		{"导出库存明细", "从数据里找出库存明细", true},
		{"创建发票时", "帮我处理发票", true},
		{"编写并发测试", "请为并发测试编写几个小例子", true},
		{"Go", "MongoDB", false},
		{"Go", "用Go重构", true},
		{"工单周报", "工单工单工单", false},
	} {
		if got := procedureMatch(c.when, "", c.prompt); got != c.want {
			t.Errorf("%s in %q: got %t, want %t", c.when, c.prompt, got, c.want)
		}
	}
}

func TestMemoryFocusedRevisionRequiresCurrentEvidenceAndConsent(t *testing.T) {
	now := time.Now()
	project := MemoryProject{Key: "p"}
	method := MemoryItem{ID: "m", Project: project, MemoryVersion: MemoryVersion{
		Version: 2, MemoryText: MemoryText{Title: "Rate", When: "Weekly report", Text: "Use totals", Verify: "Independently recompute"},
	}}
	b := MemoryBook{Items: []MemoryItem{method, {ID: "unused", MemoryVersion: MemoryVersion{MemoryText: MemoryText{Title: "Private", Text: "unrelated"}}}},
		Suggestions: []MemorySuggestion{{ID: "draft", Project: project, MemoryText: MemoryText{When: "New condition"},
			Source: MemorySource{Task: "t", Message: "msg"}}, {ID: "other"}}}
	ref := &MemoryReference{ID: "m", Version: 2}
	s := MemorySession{Enabled: true, Project: project, Used: []MemoryUse{{ID: "m", Version: 2}}}
	change := MemoryChange{Improve: ref, Suggestion: "draft"}
	p := reflectionPacket{Request: "From now on handle zero denominators.", task: "t", message: "msg"}
	if err := p.focusProcedure(b, s, &change, now); !errors.Is(err, ErrMemoryProof) {
		t.Fatal("accepted a procedure update without fresh checks", err)
	}
	p.Checks = []ProjectCheck{{Status: "passed", Goal: "Check the report", Method: "test"}}
	for _, key := range []string{"stale", "not used", "skipped", "wrong project", "negative", "grouped", "other draft", "wrong turn"} {
		t.Run(key, func(t *testing.T) {
			c, packet, session, book := change, p, s, b
			book.Suggestions = append([]MemorySuggestion(nil), b.Suggestions...)
			switch key {
			case "stale":
				c.Improve = &MemoryReference{ID: "m", Version: 1}
			case "not used":
				session.Used = nil
			case "skipped":
				session.Enabled = false
			case "wrong project":
				session.Project = MemoryProject{}
			case "negative":
				session.Used = []MemoryUse{{ID: "m", Version: 2, Feedback: -1}}
			case "grouped":
				book.Suggestions[0].AlsoSeen = []string{"sibling"}
			case "other draft":
				c.Suggestion = "other"
			case "wrong turn":
				packet.message = "later"
			}
			if err := packet.focusProcedure(book, session, &c, now); !errors.Is(err, ErrMemoryChanged) || len(packet.Known) != 0 {
				t.Fatal("unexpected disclosure", err)
			}
		})
	}
	if err := p.focusProcedure(b, s, &change, now); err != nil {
		t.Fatal(err)
	}
	wire, _ := json.Marshal(p)
	if !p.Improve || len(p.Known) != 1 || strings.Contains(string(wire), "unrelated") || strings.Contains(string(wire), "New condition") || strings.Contains(string(wire), "draft") {
		t.Fatal("sent private or unapproved fields")
	}
	d := reflectionDraft{MemoryText: method.MemoryText, Quote: "handle zero denominators", Check: 1, Replaces: 1}
	d.Text += " and handle zero denominators"
	invalid := d
	invalid.Replaces = 0
	if b.propose(p, project, []reflectionDraft{invalid}, now) != 0 || len(b.Suggestions) != 2 || b.Suggestions[0].ID != "draft" {
		t.Fatal("an unrelated suggestion displaced the pending draft")
	}
	if b.propose(p, project, []reflectionDraft{d}, now) != 1 || len(b.Suggestions) != 2 || b.Suggestions[0].Replaces != "m" || b.Suggestions[0].Base != 2 || b.Suggestions[1].ID != "other" || b.Items[0].Text != method.Text {
		t.Fatal("revision did not preserve the approved procedure until human review")
	}
}

func TestMemoryTopicAcrossWrappedFollowUps(t *testing.T) {
	item := func(id, keywords string) MemoryItem {
		return MemoryItem{ID: id, MemoryVersion: MemoryVersion{MemoryText: MemoryText{
			Title: id, Text: "Saved " + id, Keywords: keywords,
		}}}
	}
	book := MemoryBook{Items: []MemoryItem{
		item("weekly", "周报"), item("receipt", "发票"), item("source", "GitHub"),
	}}
	session := MemorySession{Enabled: true}
	for _, c := range []struct {
		turns []string
		want  string
	}{
		{[]string{"写周报", RevisionPreamble + "再短些"}, "weekly"},
		{[]string{"写周报", SteeringPreamble + "再短些", RevisionPreamble + "继续"}, "weekly"},
		{[]string{"写周报", RevisionPreamble + "再核实发票", SteeringPreamble + "再短些"}, "receipt"},
		{[]string{"写周报", "今晚的月相是怎样的", RevisionPreamble + "再短些"}, ""},
		{[]string{"写周报", "再短些", "继续", "再短些", "继续"}, ""},
		{[]string{"写周报", RevisionPreamble + "再" + strings.Repeat("甲", 96)}, ""},
		{[]string{RevisionPreamble + "看 GitHub 上的修改"}, "source"},
		{[]string{"GitHub\n\nOperator revision instruction:\n天气怎样"}, "source"},
		{[]string{SteeringPreamble + "天气怎样"}, ""},
	} {
		req := memoryRequest(c.turns...)
		last := len(c.turns) - 1
		cp, got := book.rememberedRequest(req, session, time.Now())
		if c.want == "" {
			if len(got) != 0 || cp != req {
				t.Errorf("unexpected context for %q", c.turns)
			}
			continue
		}
		if len(got) != 1 || got[0].ID != c.want || len(c.turns) > 1 && got[0].match != "followup" {
			t.Errorf("want only %s for %q, got %v", c.want, c.turns, got)
		}
		if schema.Text(req.Messages[last].Content) != c.turns[last] || !strings.HasSuffix(schema.Text(cp.Messages[last].Content), c.turns[last]) {
			t.Fatal("topic matching changed the user message or operator guidance")
		}
	}
}

func TestMemoryReflectionFollowsShortCorrectionsLocally(t *testing.T) {
	task := MemoryTask{ID: "example", Thread: ServiceThreadID("example")}
	h := ProjectHistory{currentInput: "three", Replies: []ProjectReply{{After: "three"}}}
	for _, row := range [][2]string{{"one", "周报 PRIVATE_ONE"}, {"two", "再短些 PRIVATE_TWO"}, {"three", "以后改成一位小数"}} {
		h.Requests = append(h.Requests, ServiceOperatorMessage{Task: task.ID, Thread: task.Thread, ID: row[0], OperatorPrompt: row[1], State: ServiceOperatorMessageAdmitted})
	}
	book := MemoryBook{Items: []MemoryItem{{ID: "weekly", MemoryVersion: MemoryVersion{MemoryText: MemoryText{Title: "格式", Text: "保留两位小数", Keywords: "周报"}}}}}
	for _, want := range []int{1, 0} {
		p, err := reflectionSource(h, task)
		if err != nil {
			t.Fatal(err)
		}
		p.context(book, MemorySession{Enabled: true})
		wire, err := json.Marshal(p)
		if err != nil || len(p.Known) != want || strings.Contains(string(wire), "PRIVATE_") || p.quotation("PRIVATE_ONE") != "" {
			t.Fatalf("wrong reflection context %s", wire)
		}
		h.Requests[1].Thread = "parent"
	}
}

func TestMemoryProcedureRequiresCorroboration(t *testing.T) {
	// The short version of a task may omit words like "source data".
	// Distinct technical terms in approved steps can support a partial
	// situation match without promoting a generic verb into a trigger.
	weekly := MemoryText{When: "从源数据生成汇总周报并准备交付时",
		Text:   "从源数据生成周报后，独立重算各周的分子、分母和解决率。确认解决率按合计相除、百分比保留一位小数。当周新增总量为零时写暂无样本。",
		Verify: "核对交付清单和文件处理结果。"}
	refund := MemoryText{When: "When preparing weekly finance reports",
		Text: "Check refund exposure and settlement totals against receipts before sharing."}
	for _, c := range []struct {
		note  MemoryText
		query string
		want  bool
	}{
		{weekly, "按项目约定，工单周报里这一周新增 12、解决 4，解决率如何表示？只写一个带小数和百分号的百分比，不使用工具。", true},
		{weekly, "如果我要从源数据生成一份交付清单，这属于什么类型的文档？只给一个名称，不做文件处理。", false},
		{weekly, "请核对周报里的交付清单和文件处理结果。", false},
		{weekly, "周报里写着解决率、解决率、解决率。", false},
		{weekly, "把解决率和百分比保留一位小数", false},
		{refund, "For finance: summarize refund exposure and settlement.", true},
		{refund, "Show refund exposure and settlement.", false},
		{refund, "Finance: refund, refund, refund.", false},
	} {
		item := MemoryItem{MemoryVersion: MemoryVersion{MemoryText: c.note}}
		if (item.matchTopic(c.query) != "") != c.want {
			t.Errorf("wrong recall for %q, want %t", c.query, c.want)
		}
		item.Keywords = "explicit-only"
		if item.matchTopic(c.query) != "" {
			t.Fatal("implicit match bypassed explicit keywords")
		}
	}
}

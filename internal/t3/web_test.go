package t3

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/tools/web"
)

type testWebRoundTrip func(*http.Request) (*http.Response, error)

func (f testWebRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestWebAccessApprovalAndPolicy(t *testing.T) {
	env := map[string]string{}
	get := func(key string) string { return env[key] }
	w, err := configureWeb(get, nil)
	if err != nil || !w.fetch || !w.search || w.provider != "exa" {
		t.Fatalf("access %s %v", w.provider, err)
	}
	w.config.ConfigDir = t.TempDir()
	yolo := policy.Config{Mode: policy.ModeFullAuto, Rules: append(w.rules, policy.Rule{Tool: "*:*", Decision: policy.DecisionAllow})}
	inputs := map[string]string{"web_fetch": `{"url":"https://source.example/x"}`, "web_search": `{"query":"public data"}`}
	for _, v := range web.Tools(w.config) {
		sp := v.Spec()
		if policy.Evaluate(yolo, sp, []byte(inputs[sp.Name]), policy.Env{}) != policy.DecisionAsk {
			t.Fatalf("unapproved egress %s", sp.Name)
		}
	}
	yes := true
	if err := web.AllowWrite(w.config.ConfigDir, "source.example", &yes); err != nil {
		t.Fatal(err)
	}
	for _, v := range web.Tools(w.config) {
		sp := v.Spec()
		if policy.Evaluate(yolo, sp, []byte(inputs[sp.Name]), policy.Env{}) != policy.DecisionAllow {
			t.Fatal("approval lost")
		}
	}
	env["CODER_WEB_SEARCH"] = "off"
	w, err = configureWeb(get, []policy.Rule{{Tool: "web_fetch", Decision: policy.DecisionDeny}})
	if err != nil || w.fetch || w.search || w.config.Search != nil {
		t.Fatal("denied tools exposed")
	}
	env["CODER_WEB"] = "off"
	w, err = configureWeb(get, []policy.Rule{{Tool: "*", Decision: policy.DecisionAllow}})
	if err != nil || w.fetch || w.search {
		t.Fatal("disabled web")
	}
	for _, v := range web.Tools(w.config) {
		if policy.Evaluate(policy.Config{Rules: w.rules}, v.Spec(), []byte(inputs["web_fetch"]), policy.Env{}) != policy.DecisionDeny {
			t.Fatal("policy reopened disabled web")
		}
	}
	for _, v := range []string{"invalid", "brave", "searxng"} {
		env["CODER_WEB"] = "ask"
		env["CODER_WEB_SEARCH"] = v
		if _, err := configureWeb(get, nil); err == nil {
			t.Fatal("incomplete configuration fell through to a different provider")
		}
	}
}

func TestWebRejectionStopsRepeatedQueries(t *testing.T) {
	t.Setenv("CODER_WEB", "ask")
	t.Setenv("CODER_WEB_SEARCH", "exa")
	for _, name := range []string{"web_fetch", "web_search"} {
		t.Run(name, func(t *testing.T) {
			var steps atomic.Int32
			s := interactiveFixtureMode(t, "yolo", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				if steps.Add(1) == 1 {
					args := `{"query":"public documentation"}`
					if name == "web_fetch" {
						args = `{"url":"https://source.example/"}`
					}
					sseTool(w, "web", name, args)
					return
				}
				if requestToolNames(req)["web_fetch"] || requestToolNames(req)["web_search"] || !strings.Contains(requestSystemText(req), "Web access was declined") {
					t.Error("offered a retry after denial")
				}
				sseReply(w, map[string]any{"content": "Unable to verify it online."}, "stop")
			})
			key := ""
			paused, err := s.Run(t.Context(), "search", "Look this up", func(e Event) error {
				if e.Type == "approval.needed" && e.ToolName == name {
					key = e.ApprovalKey
				}
				return nil
			})
			if err != nil || paused.Status != NeedsApproval || key == "" {
				t.Fatalf("no permission prompt %v %v", paused, err)
			}
			answers, _ := json.Marshal(map[string]any{key: map[string]string{"type": "reject"}})
			finished, err := s.Resume(t.Context(), "search", string(answers), func(Event) error { return nil })
			if err != nil || steps.Load() != 2 || finished.Status != Blocked || finished.Reason != "result_unverified" {
				t.Fatalf("rejection retried %v %d", err, steps.Load())
			}
			entries, err := s.a.Entries(t.Context(), "search")
			if err != nil {
				t.Fatal(err)
			}
			state, err := projectAcceptance(entries)
			if err != nil || !state.webDenied || len(state.sources) != 0 || len(state.evidence) != 0 {
				t.Fatal("declined request produced evidence")
			}
		})
	}
}

func TestWebTransport(t *testing.T) {
	for _, u := range []string{"ftp://source.example", "http://localhost", "http://127.0.0.1:80", "https://[::ffff:169.254.169.254]/x", "https://user:pass@source.example", "https://source.example:444/a", "https://source.example/?api%5Fkey=value", "https://docs.example/?access_token=test", "file:///tmp/file"} {
		if publicURL(u) {
			t.Errorf("allowed %s", u)
		}
	}
	w, err := configureWeb(func(string) string { return "" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	hc := w.config.Client
	req, _ := http.NewRequest("GET", "https://source.example/", nil)
	for _, u := range []string{"http://source.example/", "https://other.example/", "https://source.example:8080/"} {
		redirected, _ := http.NewRequest("GET", u, nil)
		if hc.CheckRedirect(redirected, []*http.Request{req}) == nil {
			t.Errorf("followed %s", u)
		}
	}
	for _, status := range []int{200, 202, 204, 206, 301, 403, 404, 429, 500} {
		src := webSource{}
		r := req.WithContext(context.WithValue(t.Context(), sourceKey{}, &src))
		tr := sourceTransport{testWebRoundTrip(func(r *http.Request) (*http.Response, error) {
			res := &http.Response{Request: r, StatusCode: status, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}}
			res.Header.Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
			return res, nil
		})}
		res, err := tr.RoundTrip(r)
		if status != 200 {
			if err == nil || src.URL != "" {
				t.Fatalf("HTTP %d produced proof", status)
			}
			continue
		}
		if err != nil || src.URL != req.URL.String() || src.Modified != "2015-10-21T07:28:00Z" || src.Retrieved == "" {
			t.Fatalf("missing HTTP metadata %v %v", src, err)
		}
		res.Body.Close()
	}
	if _, err := io.ReadAll(&boundedBody{ReadCloser: io.NopCloser(strings.NewReader("oversize")), left: 3}); err == nil {
		t.Error("oversized body")
	}
}

func TestWebSearchAdapters(t *testing.T) {
	data := `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"Title: First\nURL: https://source.example/a\nHighlights:\na useful excerpt\nTitle: Not public\nURL: http://127.0.0.1\nTitle: Dup\nURL: https://source.example/a\nTitle: Other\nURL: https://other.example/b\nbody"}]}}`
	for _, raw := range []string{data, ": keepalive\r\n\r\nevent: message\r\ndata: " + data + "\r\n\r\n"} {
		calls := 0
		s := publicSearch{exaSearch{&http.Client{Transport: testWebRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			var body map[string]any
			if r.URL.Hostname() != "mcp.exa.ai" || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body["method"] != "tools/call" {
				t.Fatal("modified provider request")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
		})}}}
		hits, err := s.Search(t.Context(), "public reference", 5)
		if err != nil || len(hits) != 2 || hits[0].Title != "First" || hits[0].Snippet != "a useful excerpt" {
			t.Fatalf("%v %v", hits, err)
		}
		if _, err := s.Search(t.Context(), "test token=private", 2); err == nil || calls != 1 {
			t.Fatal("leaked sensitive query")
		}
	}
	for _, raw := range []string{"garbage", `{"id":1,"result":{"isError":true}}`, `{"id":1,"error":{"message":"private"}}`} {
		if _, err := exaResults(raw); err == nil {
			t.Fatal("accepted search error")
		}
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/search" || r.URL.Query().Get("q") != "public & open" {
			t.Error("incorrect endpoint")
		}
		io.WriteString(w, `{"results":[{"url":"https://source.example/","title":"First","content":"excerpt"}]}`)
	}))
	defer server.Close()
	env := map[string]string{"THREADS3_SEARXNG_URL": server.URL}
	b, name, err := searchBackend(func(key string) string { return env[key] })
	if err != nil || name != "searxng" {
		t.Fatal(err)
	}
	hits, err := b.Search(t.Context(), "public & open", 2)
	if err != nil || len(hits) != 1 || hits[0].Snippet != "excerpt" || calls.Load() != 1 {
		t.Fatalf("self-hosted: %v %v", hits, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = b.Search(ctx, "public & open", 2); err == nil || strings.Contains(err.Error(), server.URL) {
		t.Fatalf("exposed operator endpoint %v", err)
	}
}

func TestWebSourceDatesAndProvenance(t *testing.T) {
	window := sourceWindow{From: "2026-12-31", Through: "2027-01-02", Dates: "series.days", Fields: []string{"series.val"}, Published: "issued", Since: "2026-12-30"}
	if err := window.validate(); err != nil {
		t.Fatal(err)
	}
	body := `{"issued":"2026-12-30T15:10:02Z","series":{"days":["2026-12-31","2027-01-01","2027-01-02"],"val":[0,-2,5]}}`
	for _, tc := range []struct{ data, reason string }{
		{body, ""},
		{strings.Replace(body, "2026-12-30", "2027-01-30", 1), "freshness"},
		{strings.Replace(body, "2026-12-30", "2025-12-30", 1), "freshness"},
		{strings.Replace(body, "2027-01-01", "2027-01-02", 1), "coverage"},
		{strings.Replace(body, "-2", "null", 1), "coverage"},
		{strings.Replace(body, "0,-2", "0", 1), "source_format"},
		{body[:30], "source_format"},
	} {
		if got, _ := window.check(tc.data, "2026-12-31T00:00:00Z"); got != tc.reason {
			t.Errorf("%s: %q want %q", tc.data, got, tc.reason)
		}
	}
	if err := (sourceWindow{From: "2024-01-01", Through: "2027-01-01"}).validate(); err == nil {
		t.Error("unbounded range")
	}
	if why, _ := (sourceWindow{From: window.From, Through: window.Through}).check("2026-12-31 2027-01-02", ""); why != "coverage" {
		t.Error("missed missing date")
	}
	src := webSource{Call: "w", URL: "https://example.org/file", Retrieved: "2026-12-31T00:00:00Z", Digest: digestOf([]byte(body))}
	pair := func(name string, record bool, source, text string) acceptanceState {
		msg := func(role schema.Role, b schema.Block) log.Entry {
			return log.Message.MustNew(schema.Message{Role: role, Content: []schema.Block{b}})
		}
		path := []log.Entry{
			msg(schema.RoleUser, schema.Block{Type: schema.BlockText, Text: "Look up"}),
			msg(schema.RoleAssistant, schema.Block{Type: schema.BlockToolUse, ToolName: name, ToolCallID: "w", Input: json.RawMessage(`{}`)}),
		}
		if record {
			path = append(path, sourceLog.MustNew(src))
		}
		result := msg(schema.RoleUser, schema.Block{Type: schema.BlockToolResult, ToolName: name, ToolCallID: "w", Source: source, Content: []schema.Block{{Type: schema.BlockText, Text: src.header() + text}}})
		result.ID = "entry"
		path = append(path, result)
		s, err := projectAcceptance(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, bad := range []acceptanceState{pair("web_search", true, "", body), pair("web_fetch", false, "", body), pair("web_fetch", true, "approval", body), pair("web_fetch", true, "", body+"tampered")} {
		if len(bad.evidence) != 0 || len(bad.sources) != 0 {
			t.Fatal("unverified data counted as a fetched source")
		}
	}
	s := pair("web_fetch", true, "", body)
	s.rows = []checkRow{{criterion: criterion{Method: "web", Goal: "Daily values", Window: &window}}}
	if err := s.evaluate([]assertion{{ID: 1, Match: src.Retrieved}}); err != nil || s.passed() {
		t.Fatal("used access metadata as source")
	}
	if err := s.evaluate([]assertion{{ID: 1, Match: "2027-01-01"}}); err != nil || !s.passed() || s.rows[0].Receipts[0].Entry != "entry" {
		t.Fatalf("correct source rejected: %v %v", err, s.rows)
	}
	window.Through = "2027-01-03"
	if err := s.evaluate([]assertion{{ID: 1, Match: "2027-01-01"}}); err != nil || s.passed() || s.rows[0].Reason != "coverage" {
		t.Fatal("missing last date")
	}
}
func TestWebRetryCannotBypassDecline(t *testing.T) {
	t.Setenv("CODER_WEB", "ask")
	t.Setenv("CODER_WEB_SEARCH", "exa")
	var calls atomic.Int32
	s := interactiveFixtureMode(t, "yolo", func(w http.ResponseWriter, _ *http.Request, r modelRequest) {
		switch calls.Add(1) {
		case 1:
			sseTool(w, "one", "web_fetch", `{"url":"https://source.example/path"}`)
		case 2:
			sseTool(w, "two", "bash", `{"command":"printf 'https://SOURCE.example/path'"}`)
		default:
			if !strings.Contains(requestToolText(r), "did not run") {
				t.Error("refusal not enforced before command dispatch")
			}
			sseReply(w, map[string]any{"content": "No online source was available."}, "stop")
		}
	})
	var key string
	_, err := s.Run(t.Context(), "denied", "Check the page.", func(e Event) error {
		if e.Type == "approval.needed" {
			key = e.ApprovalKey
		}
		return nil
	})
	if err != nil || key == "" {
		t.Fatalf("approval %v", err)
	}
	answers, _ := json.Marshal(map[string]any{key: map[string]string{"type": "reject"}})
	result, err := s.Resume(t.Context(), "denied", string(answers), func(Event) error { return nil })
	if err != nil || calls.Load() != 3 || result.Status != Blocked {
		t.Fatalf("result %v %v", result, err)
	}
	entries, err := s.a.Entries(t.Context(), "denied")
	if err != nil {
		t.Fatal(err)
	}
	state, err := projectAcceptance(entries)
	if err != nil || !state.webDenied || state.repeatsRefusal(&agent.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}) || !state.repeatsRefusal(&agent.ToolCall{Name: "web_search"}) {
		t.Fatalf("refusal did not preserve local work: %v", err)
	}
}

func TestWebConflictsIncludeUncitedObservations(t *testing.T) {
	s := acceptanceState{
		request:  "Compare the two estimates.",
		contract: &acceptanceContract{},
		rows:     []checkRow{{criterion: criterion{Goal: "Estimates agree", Method: "web"}, Status: "passed", Receipts: []receipt{{Entry: "a", Call: "same"}}}},
		sources:  []webSource{{URL: "https://a.example/"}, {URL: "https://b.example/"}},
		evidence: []observation{{entry: "a", call: "same", method: "web", text: "12 mm", path: "https://a.example/"}, {entry: "b", call: "same", method: "web", text: "0 mm", path: "https://b.example/"}},
	}
	s.scheduleReview()
	if !s.waitingReview() || s.passed() {
		t.Fatal("unreviewed claims passed")
	}
	req := s.reviewRequest(&agent.ModelRequest{})
	text := schema.Text(req.Messages[0].Content)
	if !strings.Contains(text, "12 mm") || !strings.Contains(text, "0 mm") || !strings.Contains(text, "OtherPages") || len(req.Tools) != 0 {
		t.Fatal("contradictory source omitted")
	}
	s.applyReview(outcomeReview{Status: "revise", IDs: []int{1}, Note: "Sources differ."})
	if s.passed() || s.rows[0].Reason != "review" {
		t.Error("ignored source disagreement")
	}
}
func TestWebRejectsPrivateRedirectAndSearchTimeout(t *testing.T) {
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://docs.example/", nil)
	for _, loc := range []string{"/file?access_token=unpublished", "https://other.example/", "http://127.0.0.1/"} {
		tr := sourceTransport{testWebRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 302, Body: http.NoBody, Header: http.Header{"Location": {loc}}}, nil
		})}
		if _, err := tr.RoundTrip(req); err == nil || strings.Contains(err.Error(), "unpublished") {
			t.Fatal("unapproved redirect followed or logged")
		}
	}
	b := publicSearch{exaSearch{&http.Client{Transport: testWebRoundTrip(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})}}}
	if _, err := b.Search(t.Context(), "public query", 1); err == nil || err.Error() != "search timed out" {
		t.Errorf("unexpected diagnostic: %v", err)
	}
	s := acceptanceState{sources: []webSource{{URL: "https://docs.example/"}}}
	if gap := s.verificationGap(completionClaims{complete: true, verified: true}); gap != "" {
		t.Fatalf("successful lookup reported as %q", gap)
	}
}

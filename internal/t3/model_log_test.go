package t3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/threads3/threads3/integrations/model/provider"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/schema"
)

func TestModelLogFilter(t *testing.T) {
	redact := logFilter{keys: []string{"fixture-provider-secret"}}
	for _, body := range []string{
		`{"object":[{ "empty":{},"x":"nested {\"x\": 1} input: a\\b", "a:b":"\u003a" }],"ok":true}`,
		`{"messages":[{"role":"user", "content":"你好 <>"}],"stream":true,"temperature":0.000001, "max_tokens":2048}`,
		": keep-alive\n\nid: a1\nretry: 2500\ndata: {\"content\":\"ok\"}\n\ndata:[DONE]\n\n",
		"event: message_start\r\ndata: { \"index\": 1, \"text\":\"<img>\" }\r\n\r\ndata: [DONE]\r\n\r\n",
		`{"reasoning":{"effort":"high","summary":"auto"},"reasoning_content":null}`,
		`{"thinking":{"type":"enabled","budget_tokens":256},"usage":{"reasoning_tokens":12},"huge":9007199254740993}`,
	} {
		if safe, changed := redact.body(body); changed || safe != body {
			t.Errorf("changed harmless body %q", safe)
		}
	}
	for _, body := range []string{
		`{"reasoning":{"text":"private-test"}}`,
		`{"reasoning":{"effort":["private-test"]},"thinking":{"budget_tokens":"private-test"}}`,
		`{"nested":{"reasoning":{"summary":"private-test"}}}`,
		`{"answer":"<think>private-test</think>public"}`,
		`{"answer":"<foreign-thinking>\nprivate-test\n</foreign-thinking>public"}`,
		`{"value":"fixture-provider-secret","value":"other"}`,
		`{"reasoning_content":"private-test","reasoning_content":null,"answer":"ok"}`,
		`{"choices":[{"delta":{"text":"<think>private-test</think>","\u0074ext":"shown"}}]}`,
		`{"meta":{"token":"private-test"},"meta":{},"ok":"\u003a"}`,
		`{"GITHUB_TOKEN":"private-test","MY_API_KEY":"private-test","db_password":"private-test","app_secret":"private-test"}`,
		`{"text":"export GITHUB_TOKEN=private-test\nAWS_SECRET_ACCESS_KEY=private-test"}`,
		`{"id_token":"private-test","clientSecret":"private-test","auth_token":"private-test"}`,
		"data: {\"content\":\"<thi\"}\n\ndata: {\"content\":\"nk>private-test</think>ok\"}\n\n",
		`{"api\u005fkey":"private-test","password":"private-test","Authorization":"private-test","ok":9007199254740993}`,
		`{"messages":[{"role":"assistant","reasoning_content":"private-test","content":"hello"}]}`,
		`{"content":[{"type":"thinking","thinking":"private-test","signature":"private-test"},{"type":"text","text":"visible"}]}`,
		`{"parts":[{"thought":true,"text":"private-test"},{"text":"public","thoughtSignature":"private-test"}]}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"private-test"}`,
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"private-test"}}`,
		`{"error":{"message":"provider echoed fixture-provider-secret"}}`,
		`{"url":"https://user:private-test@example.com/data?token=private-test&format=json"}`,
		`{"content":"Authorization: Bearer private-test"}`,
		`{"content":"export MY_API_KEY='private-test'"}`,
		`{"content":"{\"secret\":\"private-test\"}"}`,
		`{"content":"data:image/png;base64,private-test"}`,
		`{"content":"-----BEGIN OPENSSH PRIVATE KEY-----\nprivate-test\n-----END OPENSSH PRIVATE KEY-----"}`,
		`{"source":{"type":"base64","data":"private-test"}}`,
		"data: {\"delta\":{\"content\":\"fixture-pro\"}}\n\ndata: {\"delta\":{\"content\":\"vider-secret\"}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"private-test\"}}]}\n\ndata: [DONE]\n\n",
		"{incomplete private-test", "data: {\"thinking\":\"private-test", "\x00private-test",
	} {
		safe, changed := redact.body(body)
		if !changed || strings.Contains(safe, "private-test") || strings.Contains(safe, "fixture-pro") ||
			strings.Contains(body, "9007199254740993") && !strings.Contains(safe, "9007199254740993") {
			t.Errorf("filter failed for %q: %q", body, safe)
		}
	}
	text, _ := redact.final(&schema.Message{Content: []schema.Block{
		{Type: schema.BlockThinking, Thinking: "private-test"},
		{Type: schema.BlockText, Text: "public text"},
		{Type: schema.BlockToolUse, ToolName: "read", Input: json.RawMessage(`{"path":"abc"}`)},
	}})
	if text != "public text\nread {\"path\":\"abc\"}" {
		t.Fatalf("final = %q", text)
	}
}

func TestModelLogCredentialResolution(t *testing.T) {
	// Observe the keys read by the actual configured adapters. In particular
	// do not redact an entire Ollama request just because its name occurs.
	t.Setenv("OLLAMA_HOST", "http://127.0.0.1:1")
	t.Setenv("DASHSCOPE_API_KEY", "test-resolved-credential")
	for _, name := range []string{"ollama", "qwen"} {
		key := new(modelLogCredentials)
		resolve := key.observe(modelConfigGetenv(ModelConfig{}, name, nil))
		if _, err := provider.OpenWith(name, provider.Options{Getenv: resolve}); err != nil {
			t.Fatal(err)
		}
		f := key.filter()
		if f.label(name) != name || f.text("ollama model") != "ollama model" {
			t.Fatalf("masked public provider name %q", name)
		}
		if name == "qwen" && f.text("test-resolved-credential") != logHidden {
			t.Fatal("missed a credential under the preset's alternate name")
		}
	}
}

func TestModelLogIsolationRetentionAndReopen(t *testing.T) {
	t.Setenv("CODER_MODEL_LOGS", "on")
	path := ServiceStorePath(serviceTestRoot(t))
	worker, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	console, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	ctx := t.Context()
	api := &Service{store: console}
	db := worker.modelLogs
	if db == nil {
		t.Fatal("model log schema unavailable")
	}
	save := func(task, thread, text string) {
		t.Helper()
		if err := db.save(ctx, task, thread, ModelLogSummary{Model: "demo", State: "received", StartedAt: time.Now()}, ModelLogBodies{Request: text, Response: "data: one"}); err != nil {
			t.Fatal(err)
		}
	}
	list := func(task, thread string, want int) []ModelLogSummary {
		t.Helper()
		index, err := api.ListModelLogs(ctx, task, thread)
		if err != nil || len(index.Calls) != want {
			t.Fatalf("got %d calls, want %d: %v", len(index.Calls), want, err)
		}
		return index.Calls
	}
	save("one", "thread", "private request")
	id := list("one", "thread", 1)[0].ID
	detail, err := api.ReadModelLog(ctx, "one", "thread", id)
	if err != nil || detail.Request != "private request" {
		t.Fatalf("read: %+v %v", detail, err)
	}
	for range 2 {
		if err := api.SetModelLogsPaused(ctx, "one", "thread", true); err != nil {
			t.Fatal(err)
		}
	}
	save("one", "thread", "new input while paused")
	if list("one", "thread", 1)[0].ID != id {
		t.Fatal("paused worker replaced an older log")
	}
	save("one", "fork", "fork only")
	save("two", "thread", "second only")
	for _, pair := range [][2]string{{"one", "fork"}, {"two", "thread"}, {"one", "THREAD"}} {
		if _, err := api.ReadModelLog(ctx, pair[0], pair[1], id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("unexpected cross-session access %v: %v", pair, err)
		}
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE coder_service_model_logs SET recorded_ms=0 WHERE call_id=?", id); err != nil {
		t.Fatal(err)
	}
	list("one", "thread", 0)
	for range 2 {
		if err := api.SetModelLogsPaused(ctx, "one", "thread", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := api.ReadModelLog(ctx, "one", "thread", id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired body: %v", err)
	}
	for i := 0; i <= modelLogPerThread; i++ {
		save("one", "thread", "same input")
	}
	list("one", "thread", modelLogPerThread)
	var count int
	if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM coder_service_model_logs").Scan(&count); err != nil || count != modelLogPerThread+2 {
		t.Fatalf("prune count=%d err=%v", count, err)
	}
	if err := api.ClearModelLogs(ctx, "one", "thread"); err != nil {
		t.Fatal(err)
	}
	list("one", "thread", 0)
	list("one", "fork", 1)
	list("two", "thread", 1)
	t.Setenv("CODER_MODEL_LOGS", "off")
	disabled, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer disabled.Close()
	if disabled.modelLogs == nil || disabled.modelLogs.recording {
		t.Fatal("did not honor disabled logging")
	}
	if err := (&Service{store: disabled}).SetModelLogsPaused(ctx, "one", "thread", false); !errors.Is(err, ErrModelLogsUnavailable) {
		t.Fatal("overrode service-wide logging opt-out")
	}
	if (lockedWorkspaceAgent{task: "one", logs: disabled.modelLogs}).withModelLogs(ctx, "thread") != ctx {
		t.Fatal("disabled stream captured")
	}
}

// Also exercise real Postgres and MySQL placeholder typing, exact session
// matching, opaque compressed payloads and idempotent setting updates.
func checkNetworkModelLogs(t *testing.T, store *ServiceStore, task, thread string) {
	t.Helper()
	if store.modelLogs == nil {
		t.Fatal("network model log tables unavailable")
	}
	ctx := t.Context()
	api := &Service{store: store}
	defer api.ClearModelLogs(ctx, task, thread)
	defer api.SetModelLogsPaused(ctx, task, thread, false)
	body := ModelLogBodies{Request: "中文 & <raw>", Response: "data: test\r\n"}
	for _, paused := range []bool{true, true, false} {
		if err := api.SetModelLogsPaused(ctx, task, thread, paused); err != nil {
			t.Fatal(err)
		}
		if err := store.modelLogs.save(ctx, task, thread, ModelLogSummary{Model: "smoke", StartedAt: time.Now()}, body); err != nil {
			t.Fatal(err)
		}
		index, err := api.ListModelLogs(ctx, task, thread)
		if err != nil || index.Paused != paused || (len(index.Calls) == 0) != paused {
			t.Fatalf("incorrect paused state %v (%d calls): %v", index.Paused, len(index.Calls), err)
		}
		if !paused {
			got, err := api.ReadModelLog(ctx, task, thread, index.Calls[0].ID)
			if err != nil || got != body || len(index.Calls) != 1 {
				t.Fatalf("unexpected network log: %v", err)
			}
			if _, err := api.ReadModelLog(ctx, task, strings.ToUpper(thread), index.Calls[0].ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("wrong thread: %v", err)
			}
		}
	}
}

func TestModelLogsFailedAndCancelledCalls(t *testing.T) {
	t.Setenv("CODER_MODEL_LOGS", "on")
	db, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service := &Service{store: db}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid request","token":"private-test"}}`)
	}))
	defer provider.Close()
	t.Setenv("OPENAI_API_KEY", "fake-capture-test-key")
	t.Setenv("OPENAI_BASE_URL", provider.URL)
	t.Setenv("THREADS3_OPENAI_API", "chat")
	m, err := openModelLoaded(Config{SessionStore: db.Threads}, "openai:failure", ModelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	scope := lockedWorkspaceAgent{task: "one", logs: db.modelLogs}
	ctx := scope.withModelLogs(t.Context(), "root")
	if _, err = m.Stream(ctx, &model.Request{System: "Try"}); err == nil {
		t.Fatal("provider failure was swallowed")
	}
	got, err := service.ListModelLogs(ctx, "one", "root")
	if err != nil || len(got.Calls) != 1 || got.Calls[0].State != "failed" || got.Calls[0].HTTPStatus != 400 {
		t.Fatalf("unexpected index %+v: %v", got, err)
	}
	detail, err := service.ReadModelLog(ctx, "one", "root", got.Calls[0].ID)
	if err != nil || !strings.Contains(detail.Response, "invalid request") || strings.Contains(detail.Response, "private-test") {
		t.Fatalf("failure body: %+v %v", detail, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = m.Stream(cancelled, &model.Request{System: "Cancel"}); err == nil {
		t.Fatal("expected cancelled call")
	}
	got, err = service.ListModelLogs(ctx, "one", "root")
	if err != nil || len(got.Calls) != 2 || got.Calls[0].State != "interrupted" {
		t.Fatalf("interrupted: %+v %v", got, err)
	}
	if _, err = m.Stream(t.Context(), &model.Request{System: "No service scope"}); err == nil {
		t.Fatal("expected error outside service")
	}
	got, _ = service.ListModelLogs(ctx, "one", "root")
	if len(got.Calls) != 2 {
		t.Fatal("call outside session was logged")
	}
}

func TestModelLogRetryTruncationAndTerminalMessage(t *testing.T) {
	t.Setenv("CODER_MODEL_LOGS", "on")
	db, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	api := Service{store: db}
	ctx := (lockedWorkspaceAgent{task: "test", logs: db.modelLogs}).withModelLogs(t.Context(), "parent")
	large := `{"prompt":"` + strings.Repeat("x", model.CaptureLimit) + `"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/first" {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":"rate limit"}`)
			return
		}
		_, _ = io.WriteString(w, `{"content":"ok"}`)
	}))
	defer server.Close()
	provider := model.FromFunc(model.Info{Provider: "fake", Model: "tiny"}, model.Capabilities{}, func(ctx context.Context, _ *model.Request) (*schema.Message, error) {
		for _, path := range []string{"/first", "/second"} {
			body := `{"small":true}`
			if path == "/first" {
				body = large
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
			if err != nil {
				return nil, err
			}
			res, err := model.CaptureDo(ctx, server.Client(), req, []byte(body))
			if err != nil {
				return nil, err
			}
			_, err = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if err != nil {
				return nil, err
			}
		}
		return &schema.Message{Usage: &schema.Usage{Known: true, InputTokens: 5, OutputTokens: 1},
			Content: []schema.Block{{Type: schema.BlockThinking, Thinking: "private-test"}, {Type: schema.BlockText, Text: "ok"}}}, nil
	})
	m := withModelCapture(provider, nil)
	stream, err := m.Stream(ctx, &model.Request{})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := stream.Recv()
	if err != nil || ev.Type != model.EventTextDelta || ev.Delta != "ok" {
		t.Fatalf("unexpected delta: %v %v", ev.Type, err)
	}
	before, err := api.ListModelLogs(ctx, "test", "parent")
	if err != nil || len(before.Calls) > 0 {
		t.Fatal("wrote a log before receiving the terminal event")
	}
	message, err := model.Collect(stream, nil)
	if err != nil || message.Content[1].Text != "ok" {
		t.Fatalf("model result changed: %v", err)
	}
	_ = stream.Close()
	index, err := api.ListModelLogs(ctx, "test", "parent")
	if err != nil || len(index.Calls) != 2 {
		t.Fatalf("expected two attempts, got %d: %v", len(index.Calls), err)
	}
	last, retry := index.Calls[0], index.Calls[1]
	if retry.State != "retry" || retry.Attempt != 1 || retry.HTTPStatus != 429 || !retry.RequestTruncated || retry.RequestBytes != len(large) || !retry.RequestFiltered {
		t.Fatalf("missing retried attempt: %+v", retry)
	}
	if last.State != "received" || last.Attempt != 2 || last.Usage == nil || !last.Usage.Known || last.Usage.OutputTokens != 1 {
		t.Fatalf("unexpected last attempt: %+v", last)
	}
	first, err := api.ReadModelLog(ctx, "test", "parent", retry.ID)
	if err != nil || first.Final != "" || first.Request != logHidden || first.Response != `{"error":"rate limit"}` {
		t.Fatal("retry lost its error or inherited another attempt's final text")
	}
	detail, err := api.ReadModelLog(ctx, "test", "parent", last.ID)
	if err != nil || detail.Final != "ok" || detail.Response != `{"content":"ok"}` {
		t.Fatal("incorrect final text")
	}

	// Cross the pause boundary in each direction while a response is
	// streaming. A request begun while paused must not appear on resume.
	for _, pauseAtStart := range []bool{false, true} {
		if err := api.SetModelLogsPaused(ctx, "test", "parent", pauseAtStart); err != nil {
			t.Fatal(err)
		}
		stream, err := m.Stream(ctx, &model.Request{})
		if err != nil {
			t.Fatal(err)
		}
		if e, err := stream.Recv(); err != nil || e.Type != model.EventTextDelta {
			t.Fatalf("first event: %s, %v", e.Type, err)
		}
		if err := api.SetModelLogsPaused(ctx, "test", "parent", !pauseAtStart); err != nil {
			t.Fatal(err)
		}
		if _, err := model.Collect(stream, nil); err != nil {
			t.Fatal(err)
		}
		_ = stream.Close()
		after, err := api.ListModelLogs(ctx, "test", "parent")
		if err != nil || len(after.Calls) != 2 || after.Calls[0].ID != last.ID {
			t.Fatalf("call crossed the pause boundary (initially paused=%t): %v", pauseAtStart, err)
		}
	}
}

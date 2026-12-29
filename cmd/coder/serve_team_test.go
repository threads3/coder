package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
)

func TestTeamRoutes(t *testing.T) {
	id := "task-" + strings.Repeat("a", 24)
	thread := url.PathEscape(t3.ServiceThreadID(id))
	base := "/coder/v1/tasks/" + id
	core := "/v1/threads/" + thread
	for _, test := range []struct {
		method, path string
		cap          team.Capability
	}{
		{"GET", base, team.View}, {"GET", base + "/reply-stream?thread_id=" + thread, team.View},
		{"GET", base + "/logs?thread_id=" + thread, team.Inspect},
		{"POST", base + "/logs/clear", team.Own}, {"POST", base + "/archive", team.Own},
		{"GET", base + "/files/out.csv", team.View}, {"POST", base + "/bundle", team.View},
		{"POST", base + "/revise", team.Work}, {"POST", base + "/brief", team.Work},
		{"GET", core + "/entries", team.View}, {"GET", core + "/entries/stream", team.View},
		{"POST", core + "/resume", team.Decide}, {"POST", core + "/reconcile", team.Decide},
		{"DELETE", core + "/runs/abc", team.Decide},
		{"GET", base + "/logs?thread_id=other", team.Deny},
		{"GET", base + "/reply-stream?thread_id=other", team.Deny},
		{"GET", base + "/publication", team.Deny}, {"POST", base + "/approval-mode", team.Deny},
		{"POST", base + "/branch", team.Deny}, {"POST", base + "/archive%2Ffoo", team.Deny},
		{"GET", base + "/files/%2e%2e/secret", team.Deny},
		{"GET", base + "%2Flogs", team.Deny}, {"GET", base + "/%6cogs", team.Deny},
		{"POST", core + "/runs", team.Deny}, {"GET", core + "%2Fentries", team.Deny},
		{"GET", core + "/entries/../runs", team.Deny}, {"GET", core + "/runs/other", team.Deny},
		{"GET", "/v1/threads/local%2Foperator%2F" + id + "-other/entries", team.Deny},
		{"GET", "/v1/threads/other%2Foperator%2F" + id, team.Deny},
		{"POST", "/coder/v1/projects/inspect", team.Deny},
		{"POST", "/coder/v1/scan", team.Deny}, {"GET", "/coder/v1/workers", team.Deny},
		{"GET", "/v1/threads", team.Deny}, {"GET", "/coder/v1/models", team.Deny},
		{"GET", "/coder/v1/targets", team.Deny}, {"GET", "/coder/v1/projects", team.Deny},
		{"GET", "/coder/v1/operations", team.Deny}, {"POST", "/coder/v1/projects/transfer", team.Deny},
	} {
		route := teamRoute(httptest.NewRequest(test.method, test.path, nil))
		if route.Capability != test.cap || test.cap != team.Deny && route.Task != id {
			t.Errorf("%s %s: got %+v, want capability %d", test.method, test.path, route, test.cap)
		}
	}
}

type teamTestBrowser struct {
	t                              *testing.T
	origin, clientID, tag, account string
	client                         *http.Client
}

func testBrowser(t *testing.T, origin, char string) *teamTestBrowser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &teamTestBrowser{t: t, origin: origin, clientID: strings.Repeat(char, 64), client: &http.Client{Jar: jar, Timeout: 25 * time.Second}}
}

// Keep test failure output free of secrets, cookies and response payloads.
func (b *teamTestBrowser) call(path string, body any, status int, out any) []byte {
	b.t.Helper()
	verb := "GET"
	if body != nil {
		verb = "POST"
	}
	raw, err := json.Marshal(body)
	if err != nil {
		b.t.Fatal(err)
	}
	req, err := http.NewRequest(verb, b.origin+path, bytes.NewReader(raw))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("X-Coder-Client", b.clientID)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if b.account != "" {
		req.Header.Set("X-Coder-Account", b.account)
		req.Header.Set("X-Coder-Device", b.clientID)
	}
	if b.tag != "" {
		req.Header.Set("X-Coder-Session", b.tag)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", b.origin)
	}
	res, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err = io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	if res.StatusCode != status {
		var issue struct{ Code string }
		_ = json.Unmarshal(raw, &issue)
		b.t.Fatalf("%s %s returned %d (%s), want %d", verb, path, res.StatusCode, issue.Code, status)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			b.t.Fatal(err)
		}
	}
	return raw
}

func (b *teamTestBrowser) activate(link, login string) {
	b.t.Helper()
	_, code, ok := strings.Cut(strings.TrimSpace(link), "#join=")
	if !ok {
		b.t.Fatal("missing invitation")
	}
	var preview struct{ Login string }
	b.call("/coder/team/invitation", map[string]string{"code": code}, 200, &preview)
	if preview.Login != login {
		b.t.Fatal("wrong username for invitation")
	}
	b.call("/coder/team/activate", map[string]string{"code": code, "password": "fixture-password"}, 200, nil)
	b.call("/coder/team/invitation", map[string]string{"code": code}, 400, nil)
	var info struct{ Session string }
	b.call("/coder/team/session", nil, 200, &info)
	if info.Session == "" {
		b.t.Fatal("missing session tag")
	}
	b.tag = info.Session
}

func startTestTeam(t *testing.T, home string) {
	t.Helper()
	var output lockedBuffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- teamCommand(ctx, []string{"serve", "--home", home, "--workers", "1", "--model", "openai:fixture"}, io.Discard, &output)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != 130 {
				t.Errorf("team service exited %d: %s", code, output.String())
			}
		case <-time.After(25 * time.Second):
			t.Error("team shutdown timed out")
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(output.String(), "team service listening") {
		select {
		case <-done:
			t.Fatal(output.String())
		case <-time.After(20 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("team service startup timed out")
			}
		}
	}
	if _, err := os.Stat(filepath.Join(home, "threads3", "sessions", "service", "operator-token")); !os.IsNotExist(err) {
		t.Fatal("team listener created a bearer file")
	}
}

// Exercise the real command, control plane and worker against an isolated
// model endpoint. An administrator does not inherit a private conversation.
func TestTeamCommandIsolation(t *testing.T) {
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	root := coderTestRoot(t)
	t.Setenv("CODER_HOME", filepath.Join(root, "personal"))
	t.Setenv("THREADS3_CONFIG_DIR", filepath.Join(root, "config"))
	sock, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + sock.Addr().String()
	sock.Close()
	home := filepath.Join(root, "team")
	var output lockedBuffer
	if code := teamCommand(t.Context(), []string{"init", "--home", home, "--origin", origin}, &output, &output); code != 0 {
		t.Fatal(output.String())
	}
	link, err := os.ReadFile(team.InvitePath(home, "admin"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "#join=") {
		t.Fatal("invitation must not be printed")
	}
	startTestTeam(t, home)
	admin := testBrowser(t, origin, "a")
	member := testBrowser(t, origin, "b")
	viewer := testBrowser(t, origin, "c")
	admin.activate(string(link), "admin")
	for _, item := range []struct {
		browser     *teamTestBrowser
		login, role string
	}{
		{member, "author", team.Member}, {viewer, "reader", team.Viewer},
	} {
		var invite struct{ Invite string }
		admin.call("/coder/team/invite", map[string]string{"login": item.login, "role": item.role}, 200, &invite)
		item.browser.activate(invite.Invite, item.login)
	}
	const path = "/coder/v1/tasks"
	const intake = path + "/intake"
	key := strings.Repeat("f", 32)
	receipt := map[string]string{"request_id": key}
	for _, field := range []string{"repo", "clone_url", "approval_mode", "model", "browser_preset", "issue_url"} {
		member.call(intake, map[string]string{"request_id": key, "prompt": "private fixture", field: "forbidden"}, 403, nil)
	}
	viewer.call(intake, receipt, 403, nil)
	member.call("/coder/team/members", nil, 403, nil)
	admin.call("/coder/v1/workers", nil, 403, nil)
	admin.call("/coder/v1/projects/inspect", map[string]string{"repo": root}, 403, nil)
	var upload serviceUploadResponse
	member.call("/coder/v1/uploads", map[string]string{"name": "source.txt", "content_base64": "SGVsbG8K"}, 200, &upload)
	input := serviceIntakeRequest{RequestID: key, Prompt: "private fixture", Uploads: []serviceUploadResponse{upload}}
	admin.call(intake, input, 403, nil)
	var started serviceIntakeResponse
	member.call(intake, input, 201, &started)
	if !teamTaskID.MatchString(started.TaskID) || started.ApprovalMode != "ask" {
		t.Fatal("unexpected intake")
	}
	member.call(intake, input, 200, nil)
	admin.call(intake+"/receipt", receipt, 404, nil)
	var other serviceIntakeResponse
	admin.call(intake, serviceIntakeRequest{RequestID: key, Prompt: "different request"}, 201, &other)
	if other.TaskID == started.TaskID || other.TaskID == "" {
		t.Fatal("intake keys crossed accounts")
	}
	var list serviceTasksResponse
	raw := admin.call(path, nil, 200, &list)
	if len(list.Tasks) != 1 || bytes.Contains(raw, []byte(started.TaskID)) || bytes.Contains(raw, []byte("private fixture")) {
		t.Fatal("private task leaked into inventory")
	}
	detail := path + "/" + started.TaskID
	core := "/v1/threads/" + url.PathEscape(started.Thread)
	admin.call(detail, nil, 404, nil)
	admin.call(core+"/entries", nil, 404, nil)
	var d serviceTaskDetailResponse
	member.call(detail, nil, 200, &d)
	if d.Team == nil || !d.Team.Mine || d.Team.Sharing != team.Private || d.ApprovalModeControl {
		t.Fatal("not a private team task")
	}
	access := *d.Team
	change := func(mode string) {
		t.Helper()
		member.call("/coder/team/share", map[string]any{"task_id": started.TaskID, "revision": access.Revision, "sharing": mode}, 200, &access)
	}
	change(team.Read)
	// On an existing shared server the same login can work privately.
	// A different view of the same account is not a second authority.
	const personal = "/spaces/personal"
	const notes = "/coder/v1/memories"
	admin.call(notes, nil, 403, nil)
	member.call(notes, nil, 403, nil)
	member.call(intake, serviceIntakeRequest{RequestID: strings.Repeat("4", 32), Prompt: "shared", Memory: "use"}, 400, nil)
	member.call(personal+notes, map[string]any{"action": "save", "base_revision": 0, "title": "Format", "text": "Member-only format"}, 200, nil)
	if data := admin.call(personal+notes, nil, 200, nil); bytes.Contains(data, []byte("Member-only")) {
		t.Fatal("admin read another member's private book")
	}
	// A shared task may be visible to this account but cannot be bound to a personal book.
	member.call(personal+notes+"?task_id="+started.TaskID+"&thread_id="+url.QueryEscape(started.Thread), nil, 404, nil)
	viewer.call(personal+intake, receipt, 403, nil)
	admin.call(personal+"/coder/team/members", nil, 403, nil)
	member.call(personal+detail, nil, 404, nil)
	member.call(personal+core+"/entries", nil, 404, nil)
	member.call(personal+intake+"/receipt", receipt, 404, nil)
	var privateUpload serviceUploadResponse
	member.call(personal+"/coder/v1/uploads", map[string]string{"name": "mine.txt", "content_base64": "SGVsbG8K"}, 200, &privateUpload)
	privateInput := serviceIntakeRequest{RequestID: strings.Repeat("c", 32), Prompt: "notes only for me", Uploads: []serviceUploadResponse{privateUpload}}
	member.call(intake, privateInput, 403, nil)
	privateInput.RequestID = key
	privateInput.Memory = "use"
	var mine serviceIntakeResponse
	member.call(personal+intake, privateInput, 201, &mine)
	if mine.TaskID == started.TaskID || !teamTaskID.MatchString(mine.TaskID) {
		t.Fatal("the same admission key must be independent across spaces")
	}
	member.call(personal+intake, privateInput, 200, nil)
	privatePath := path + "/" + mine.TaskID
	personalNotes := personal + notes + "?task_id=" + mine.TaskID + "&thread_id=" + url.QueryEscape(mine.Thread)
	var book t3.MemoryView
	member.call(personalNotes, nil, 200, &book)
	if book.Session == nil || !book.Session.Enabled || len(book.Items) != 1 || book.Items[0].Text != "Member-only format" {
		t.Fatal("personal task did not use its owner's book")
	}
	admin.call(personalNotes, nil, 404, nil)
	member.call(personal+privatePath, nil, 200, nil)
	member.call(privatePath, nil, 404, nil)
	admin.call(personal+privatePath, nil, 404, nil)
	viewer.call(personal+privatePath, nil, 404, nil)
	sharePrivate := map[string]any{"task_id": mine.TaskID, "revision": 1, "sharing": team.Edit}
	member.call("/coder/team/share", sharePrivate, 404, nil)
	member.call(personal+"/coder/team/share", sharePrivate, 403, nil)
	for _, check := range []struct{ prefix, want, hidden string }{{"", started.TaskID, mine.TaskID}, {personal, mine.TaskID, started.TaskID}} {
		for _, suffix := range []string{"", "/intake/receipt"} {
			var body any
			if suffix != "" {
				body = receipt
			}
			data := member.call(check.prefix+path+suffix, body, 200, nil)
			if !bytes.Contains(data, []byte(check.want)) || bytes.Contains(data, []byte(check.hidden)) {
				t.Fatal("task list or intake receipt crossed spaces")
			}
		}
	}
	viewer.call(detail, nil, 200, &d)
	if d.Team.Mine || d.Team.Approve || d.Team.Write || d.Team.Manage {
		t.Fatal("read-only task has elevated rights")
	}
	admin.call(detail+"/revise", map[string]string{"prompt": "no"}, 403, nil)
	admin.call(core+"/resume", map[string]bool{"background": true}, 403, nil)
	change(team.Edit)
	admin.call(detail, nil, 200, &d)
	if !d.Team.Write || !d.Team.Approve || d.Team.Manage || d.Team.Mine {
		t.Fatal("wrong editor capabilities")
	}
	admin.call(core+"/resume", map[string]any{"agent": other.TaskID, "background": true}, 400, nil)
	admin.call(detail+"/logs?thread_id="+url.QueryEscape(started.Thread), nil, 403, nil)
	admin.call(detail+"/archive", struct{}{}, 403, nil)
	admin.call(detail+"/approval-mode", map[string]string{"approval_mode": "yolo"}, 403, nil)
	viewer.call(detail+"/revise", map[string]string{"prompt": "no"}, 403, nil)
	viewer.call(core+"/resume", map[string]bool{"background": true}, 403, nil)
	if first := d.TeamAuthors[started.OperatorMessageID]; first.Mine || first.Login != "author" {
		t.Fatal("a collaborator should see the original author's name")
	}
	revision := serviceReviseRequest{Prompt: "new instruction", Thread: started.Thread, Key: key}
	var revised, another serviceReviseResponse
	admin.call(detail+"/revise", revision, 202, &revised)
	member.call(detail+"/revise/receipt", map[string]string{"thread_id": started.Thread, "idempotency_key": key}, 404, nil)
	member.call(detail+"/revise", revision, 202, &another)
	if revised.MessageID == another.MessageID || revised.MessageID == "" || another.MessageID == started.OperatorMessageID {
		t.Fatal("revision keys crossed accounts or opening messages")
	}
	member.call(detail, nil, 200, &d)
	if d.TeamAuthors[revised.MessageID].Mine || !d.TeamAuthors[another.MessageID].Mine || d.TeamAuthors[revised.MessageID].Login != "admin" {
		t.Fatal("collaboration lost operator attribution")
	}
	member.call(detail+"/operator-messages/"+revised.MessageID+"/cancel", struct{}{}, 403, nil)
	admin.call(detail+"/operator-messages/"+another.MessageID+"/edit", struct{}{}, 403, nil)
	change(team.Private)
	admin.call(detail, nil, 404, nil)
	viewer.call(detail, nil, 404, nil)
	viewer.call(core+"/entries", nil, 404, nil)
	raw = admin.call("/coder/team/events", nil, 200, nil)
	if bytes.Contains(raw, []byte("private fixture")) || bytes.Contains(raw, []byte("fixture-password")) || !bytes.Contains(raw, []byte("task.share.private")) {
		t.Fatal("bad audit data")
	}
}

// Use the same account on two teams, including a task on an independently
// configured child. Test access to the result, not just the space listing.
func TestTeamAccountSpaces(t *testing.T) {
	root := coderTestRoot(t)
	home := filepath.Join(root, "team")
	t.Setenv("CODER_HOME", filepath.Join(root, "local"))
	t.Setenv("THREADS3_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("OPENAI_API_KEY", "not-the-child-key")
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1/v1")
	sock, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + sock.Addr().String()
	sock.Close()
	var msg bytes.Buffer
	cmd := func(args ...string) {
		t.Helper()
		if teamCommand(t.Context(), args, &msg, &msg) != 0 || strings.Contains(msg.String(), "#join=") {
			t.Fatal("could not provision team with private invitation")
		}
	}
	cmd("init", "--home", home, "--name", "Main", "--origin", origin)
	cmd("add-space", "--home", home, "--name", "Projects")
	children, err := os.ReadDir(filepath.Join(home, "spaces"))
	if err != nil || len(children) != 1 {
		t.Fatal("missing team")
	}
	id := children[0].Name()
	mount := "/spaces/" + id
	child := filepath.Join(home, "spaces", id)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer child-key" {
			t.Error("child did not use its own credential")
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+`{"id":"test","model":"fixture","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello from the child."},"finish_reason":null}]}`+"\n\ndata: "+`{"id":"test","model":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	cfg := t3.ModelConfig{Providers: map[string]t3.ModelProviderConfig{"openai": {BaseURL: provider.URL + "/v1", APIKey: "child-key"}}}
	if err := t3.WriteModelConfig(filepath.Join(child, "threads3"), cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "identity.json"), []byte(`{"origin":"`+origin+`","password":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	startTestTeam(t, home)
	b := testBrowser(t, origin, "b")
	const account = "/coder/account/"
	const teamAPI = "/coder/team/"
	const service = "/coder/v1/service"
	const tasks = "/coder/v1/tasks"
	var s struct {
		Session string
		Spaces  []spaceEntry
	}
	b.call(account+"register", map[string]string{"login": "owner", "password": "owner-password"}, 200, nil)
	b.call(account+"session", nil, 200, &s)
	if s.Session == "" || len(s.Spaces) > 0 {
		t.Fatal("unexpected membership at registration")
	}
	b.account = s.Session
	enter := func(dir, mount string) string {
		t.Helper()
		b.tag = ""
		b.call(mount+service, nil, 401, nil)
		invite, err := os.ReadFile(team.InvitePath(dir, "admin"))
		if err != nil {
			t.Fatal(err)
		}
		_, code, _ := strings.Cut(strings.TrimSpace(string(invite)), "#join=")
		b.call(mount+teamAPI+"account", map[string]string{"action": "accept", "code": code}, 200, nil)
		var info struct {
			Session string
			User    team.Account
		}
		b.call(mount+teamAPI+"session", nil, 200, &info)
		if info.Session == "" || info.User.Role != team.Admin {
			t.Fatal("could not activate administrator")
		}
		return info.Session
	}
	main := enter(home, "")
	other := enter(child, mount)
	b.call(account+"session", nil, 200, &s)
	if len(s.Spaces) != 2 || s.Spaces[0].Name != "Main" || s.Spaces[1].ID != id {
		t.Fatal("missing team memberships")
	}
	b.tag = other
	var model struct {
		Model      string `json:"default_model"`
		NeedsSetup bool   `json:"model_setup_required"`
	}
	b.call(mount+service, nil, 200, &model)
	if model.Model != "openai:fixture" || model.NeedsSetup {
		t.Fatal("child did not use the pinned model")
	}
	var created serviceIntakeResponse
	b.call(mount+tasks+"/intake", serviceIntakeRequest{RequestID: strings.Repeat("b", 32), Prompt: "Say hello"}, 201, &created)
	if !teamTaskID.MatchString(created.TaskID) || created.ApprovalMode != "ask" {
		t.Fatal("wrong task or policy")
	}
	thread := "/v1/threads/" + url.PathEscape(created.Thread)
	deadline := time.Now().Add(20 * time.Second)
	for {
		var runs struct{ Runs []struct{ Status string } }
		b.call(mount+thread+"/runs", nil, 200, &runs)
		if len(runs.Runs) != 0 && runs.Runs[0].Status == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no completed run from the isolated worker: %+v", runs)
		}
		time.Sleep(80 * time.Millisecond)
	}
	entries := thread + "/entries?from=0&limit=80"
	if !bytes.Contains(b.call(mount+entries, nil, 200, nil), []byte("Hello from the child.")) {
		t.Fatal("missing reply in completed task")
	}
	b.tag = main
	b.call(tasks+"/"+created.TaskID, nil, 404, nil)
	b.call(entries, nil, 404, nil)
	b.call(mount+service, nil, 401, nil)
	b.call(service, nil, 200, nil)
	b.call(account+"logout", struct{}{}, 200, nil)
	b.call(service, nil, 401, nil)
	b.tag = other
	b.call(mount+entries, nil, 401, nil)
}

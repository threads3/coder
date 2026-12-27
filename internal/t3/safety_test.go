package t3

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// safetyFixture is the same offline OpenAI transport fixture used by the
// interactive tests, with the launch-time policy snapshot exposed as an input.
// The fixture keeps provider access local while still exercising the real
// adapter assembly path rather than constructing a code.Agent by hand.
func safetyFixture(t *testing.T, workdir string, policy json.RawMessage, mode string, handle func(http.ResponseWriter, *http.Request, modelRequest)) *session {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		handle(w, r, req)
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")
	s, err := Open(Config{Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:initial", ApprovalMode: mode, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s.(*session)
}

// requestText decodes the textual portions of the OpenAI fixture request. The
// wire struct stores message content as raw JSON, so fmt rendering would only
// show byte slices and cannot be used to assert tool-result content.
func requestText(req modelRequest) string {
	var out strings.Builder
	for _, message := range req.Messages {
		var text string
		if err := json.Unmarshal(message.Content, &text); err == nil {
			out.WriteString(text)
		} else {
			out.Write(message.Content)
		}
		out.WriteByte('\n')
	}
	return out.String()
}

func TestSensitiveFileApprovalCanBeAnsweredAfterReopen(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, ".ENV"), []byte("TOKEN=workspace-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	s := safetyFixture(t, workdir, nil, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch requests.Add(1) {
		case 1:
			sseTool(w, "read-env", "read_file", `{"path":".ENV"}`)
		case 2:
			// Approval must have allowed the real file read. This assertion also
			// proves that the durable filesystem approval resumed the original
			// tool call rather than starting a substitute prompt.
			if !strings.Contains(requestText(req), "workspace-secret") {
				t.Errorf("approved read did not reach the model: %+v", req.Messages)
			}
			sseReply(w, map[string]any{"content": "finished"}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "safety-sensitive", "inspect the environment", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != NeedsApproval {
		t.Fatalf("initial status = %s, want needs_approval", result.Status)
	}

	var events []Event
	query, err := s.Resume(t.Context(), "safety-sensitive", "", func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if query.Status != NeedsApproval || len(events) != 1 || !strings.HasPrefix(events[0].ApprovalKey, "deep/fs-approval/") {
		t.Fatalf("filesystem approval was not resumable: status=%s events=%+v", query.Status, events)
	}

	answers, err := json.Marshal(map[string]any{events[0].ApprovalKey: map[string]any{"type": "approve"}})
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Resume(t.Context(), "safety-sensitive", string(answers), func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != Completed {
		t.Fatalf("resumed status = %s, want completed (reason %q)", resumed.Status, resumed.Reason)
	}
	if requests.Load() != 2 {
		t.Fatalf("model requests = %d, want 2", requests.Load())
	}
}

func TestUserFileRuleCanOverrideSensitiveFilePrompt(t *testing.T) {
	workdir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, "fixtures"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "fixtures", ".env"), []byte("TOKEN=fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := json.RawMessage(`{"version":1,"file_rules":[{"decision":"allow","operations":["read"],"paths":["fixtures/**"]}]}`)
	var requests atomic.Int32
	s := safetyFixture(t, workdir, policy, "auto", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		if requests.Add(1) == 1 {
			sseTool(w, "read-env", "read_file", `{"path":"fixtures/.env"}`)
		} else {
			sseReply(w, map[string]any{"content": "finished"}, "stop")
		}
	})
	result, err := s.Run(t.Context(), "safety-override", "read the explicit fixture", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != Completed {
		t.Fatalf("status = %s, want completed; explicit allow was overridden by the built-in prompt", result.Status)
	}
	envPath := filepath.Join(workdir, "fixtures", ".env")
	if slicesContains(s.a.Env.Sandbox.DenyRead, envPath) {
		t.Fatalf("explicit read allow did not suppress shell read hiding: %v", s.a.Env.Sandbox.DenyRead)
	}
	if !slicesContains(s.a.Env.Sandbox.DenyWrite, envPath) {
		t.Fatalf("read-only allow unexpectedly exposed shell writes: %v", s.a.Env.Sandbox.DenyWrite)
	}
}

func TestUserToolRuleDeniesCommandWithoutApproval(t *testing.T) {
	policy := json.RawMessage(`{"version":1,"tool_rules":[{"tool":"bash","decision":"deny"}]}`)
	var requests atomic.Int32
	s := safetyFixture(t, t.TempDir(), policy, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if requests.Add(1) == 1 {
			sseTool(w, "run-echo", "bash", `{"command":"echo hello"}`)
			return
		}
		if !strings.Contains(requestText(req), "denied by policy") {
			t.Errorf("denied bash result did not reach the model: %+v", req.Messages)
		}
		sseReply(w, map[string]any{"content": "finished"}, "stop")
	})
	result, err := s.Run(t.Context(), "safety-tool-rule", "run a command", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != Blocked || result.Reason != "result_unverified" || result.Text == "finished" {
		t.Fatalf("status = %s, want unverified (reason %q)", result.Status, result.Reason)
	}
	if len(result.ToolCalls) == 0 || !result.ToolCalls[0].IsError {
		t.Fatalf("bash call was not recorded as a denied tool error: %+v", result.ToolCalls)
	}
}

func TestSafetyInstallHidesCredentialPathsFromShellSandbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	envFile := filepath.Join(workdir, ".env")
	if err := os.WriteFile(envFile, []byte("TOKEN=fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A literal directory rule is also compiled into the shell sandbox. Shells
	// cannot answer filesystem approval prompts, so ask/deny file rules are
	// fail-closed there; broad wildcard rules remain enforced by file tools.
	policy := json.RawMessage(`{"version":1,"file_rules":[{"decision":"deny","operations":["read","write"],"paths":["secrets/**"]}]}`)
	s := safetyFixture(t, workdir, policy, "auto", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		t.Error("model invocation is unexpected for sandbox construction")
		http.Error(w, "unexpected", http.StatusBadRequest)
	})
	for _, path := range []string{envFile, filepath.Join(home, ".ssh"), filepath.Join(workdir, "secrets")} {
		if !slicesContains(s.a.Env.Sandbox.DenyRead, path) || !slicesContains(s.a.Env.Sandbox.DenyWrite, path) {
			t.Errorf("sandbox does not hide %s: read=%v write=%v", path, s.a.Env.Sandbox.DenyRead, s.a.Env.Sandbox.DenyWrite)
		}
	}
}

func TestSafetyShadowRootMirrorsShellFileRestrictions(t *testing.T) {
	workdir := t.TempDir()
	shadow := t.TempDir()
	for _, root := range []string{workdir, shadow} {
		if err := os.MkdirAll(filepath.Join(root, "secrets"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "secrets", "token.txt"), []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("model invocation is unexpected for sandbox construction")
		http.Error(w, "unexpected", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")
	policy := json.RawMessage(`{"version":1,"file_rules":[{"decision":"deny","operations":["read","write"],"paths":["secrets/**"]}]}`)
	sess, err := Open(Config{Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:initial", ApprovalMode: "auto", Policy: policy, SafetyShadowRoots: []string{shadow}})
	if err != nil {
		t.Fatal(err)
	}
	s := sess.(*session)
	t.Cleanup(func() { _ = s.Close() })
	for _, path := range []string{filepath.Join(shadow, "secrets"), filepath.Join(shadow, ".env")} {
		if !slicesContains(s.a.Env.Sandbox.DenyRead, path) || !slicesContains(s.a.Env.Sandbox.DenyWrite, path) {
			t.Errorf("shadow sandbox does not hide %s: read=%v write=%v", path, s.a.Env.Sandbox.DenyRead, s.a.Env.Sandbox.DenyWrite)
		}
	}
}

func TestSensitiveFileRulesTreatWorkspaceNameAsLiteral(t *testing.T) {
	base := t.TempDir()
	// Workspace names are attacker-controlled input to glob permission rules in
	// the sense that a repository may be cloned into any directory. Both glob
	// metacharacters and Unix backslashes must therefore remain literal when the
	// rule reaches file-tool matching and shell sandbox compilation.
	cases := []struct{ name, thread string }{
		{"repo[x]", "safety-glob-workdir-brackets"},
		{`repo\name`, "safety-glob-workdir-backslash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.name
			workdir := filepath.Join(base, name)
			if err := os.Mkdir(workdir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workdir, ".env"), []byte("TOKEN=fixture\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			s := safetyFixture(t, workdir, nil, "auto", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
				sseTool(w, "read-env", "read_file", `{"path":".env"}`)
			})
			result, err := s.Run(t.Context(), tc.thread, "inspect the environment", func(Event) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != NeedsApproval {
				t.Fatalf("status = %s, want needs_approval; workspace glob metacharacters disabled the sensitive-file rule", result.Status)
			}
		})
	}
}

func TestShellCompilationDoesNotLetBroadAllowExposeProtectedChild(t *testing.T) {
	workdir := t.TempDir()
	fixtures := filepath.Join(workdir, "fixtures")
	if err := os.MkdirAll(fixtures, 0o755); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(fixtures, ".env")
	if err := os.WriteFile(envFile, []byte("TOKEN=fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The more specific ask intentionally comes first, so file tools pause for
	// the child even though a later broad rule allows the parent. Shell sandbox
	// compilation must not turn that broad parent into a read exception that
	// re-binds the protected child underneath it.
	policy := json.RawMessage(`{"version":1,"file_rules":[
		{"decision":"ask","operations":["read"],"paths":["fixtures/.env"]},
		{"decision":"allow","operations":["read"],"paths":["fixtures/**"]}
	]}`)
	s := safetyFixture(t, workdir, policy, "auto", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		t.Error("model invocation is unexpected for sandbox construction")
		http.Error(w, "unexpected", http.StatusBadRequest)
	})
	if slicesContains(s.a.Env.Sandbox.AllowRead, fixtures) {
		t.Fatalf("broad allow became a shell read exception over a protected child: %v", s.a.Env.Sandbox.AllowRead)
	}
	if !slicesContains(s.a.Env.Sandbox.DenyRead, envFile) {
		t.Fatalf("protected child missing from shell read denials: %v", s.a.Env.Sandbox.DenyRead)
	}
}

func TestFileDenyOmitsAutomaticRepositoryInstructions(t *testing.T) {
	workdir := t.TempDir()
	marker := "automatic-context-secret-marker"
	if err := os.WriteFile(filepath.Join(workdir, "AGENTS.md"), []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := json.RawMessage(`{"version":1,"file_rules":[{"decision":"deny","operations":["read"],"paths":["AGENTS.md"]}]}`)
	s := safetyFixture(t, workdir, policy, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if strings.Contains(requestText(req), marker) {
			t.Errorf("denied repository instructions reached the automatic prompt")
		}
		sseReply(w, map[string]any{"content": "Answer without reading files"}, "stop")
	})
	result, err := s.Run(t.Context(), "safety-context-deny", "answer without reading files", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != Completed {
		t.Fatalf("status = %s, want completed (reason %q)", result.Status, result.Reason)
	}
}

func TestUnreadableWorkspaceDirectoryDoesNotBlockReadOnlyStartup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read permission-bit directories")
	}
	workdir := t.TempDir()
	locked := filepath.Join(workdir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	s := safetyFixture(t, workdir, nil, "plan", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		t.Error("model invocation is unexpected for startup construction")
		http.Error(w, "unexpected", http.StatusBadRequest)
	})
	if !slicesContains(s.a.Env.Sandbox.DenyRead, locked) || !slicesContains(s.a.Env.Sandbox.DenyWrite, locked) {
		t.Fatalf("unscannable directory was not hidden fail-closed: read=%v write=%v", s.a.Env.Sandbox.DenyRead, s.a.Env.Sandbox.DenyWrite)
	}
}

func slicesContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

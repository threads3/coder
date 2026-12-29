package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/threads3/coder/internal/team"
)

// Use the actual operator gate, team handlers, independent SQLite stores and
// workers. Never attach the host token to a managed-account request.
func TestMountedSpaces(t *testing.T) {
	const token = "fixture-local-operator"
	const path = "/coder/v1/spaces"
	const client = "/coder/console/"
	const service = "/coder/v1/service"
	const directory = "/coder/v1/tasks"
	const username = "owner"
	root := coderTestRoot(t)
	t.Setenv("CODER_HOME", root)
	t.Setenv("THREADS3_CONFIG_DIR", filepath.Join(root, "threads3"))
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_API_KEY", "not-for-teams")
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/personal-only")
	server := httptest.NewUnstartedServer(nil)
	addr := server.Listener.Addr().String()
	origin := "http://" + addr
	hub := newSpaceHub(t.Context(), root, addr, io.Discard)
	server.Config.Handler = hub.wrap(http.NotFoundHandler(), token)
	server.Start()
	stop := sync.OnceFunc(func() {
		server.Close()
		hub.close()
	})
	defer stop()

	// Local operator calls require the canonical browser origin even for a
	// legitimate token. A team session alone is never an operator login.
	op := func(endpoint string, payload any, want int, alter func(*http.Request)) []byte {
		t.Helper()
		method := "GET"
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if payload != nil {
			method = "POST"
		}
		req, err := http.NewRequest(method, origin+endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if alter != nil {
			alter(req)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s %s status %d want %d (%v)", method, endpoint, res.StatusCode, want, err)
		}
		for _, secret := range []string{"fixture-password", "not-for-teams", "dedicated-key", token} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("credential in response")
			}
		}
		return raw
	}
	op(path, nil, 401, func(r *http.Request) { r.Header.Del("Authorization") })
	op(path, nil, 403, func(r *http.Request) { r.Host = "other.example" })
	op(path, nil, 403, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	op(path, map[string]string{}, 403, func(r *http.Request) { r.Header.Set("Origin", "https://other.example") })
	op(path+"?key=x", nil, 403, nil)
	if _, err := os.Stat(hub.root); !os.IsNotExist(err) {
		t.Fatal("opening the picker should not initialize team data")
	}
	for _, id := range []string{"..", "%2f", "", "abc", strings.Repeat("A", 32)} {
		op(path, spaceSetup{ID: id, Name: "bad", Login: username, Password: "fixture-password"}, 400, nil)
	}
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	setup := spaceSetup{ID: idA, Name: "Alpha", Login: username, Password: "fixture-password-A"}
	bad := setup
	bad.Projects = []string{"https://user:pass@example.org/private.git"}
	op(path, bad, 400, nil)
	bad = setup
	bad.Password = "short"
	op(path, bad, 400, nil)
	op(path, setup, 201, nil)
	op(path, setup, 409, nil)
	setup.ID, setup.Name = idB, "alpha"
	op(path, setup, 409, nil)
	setup.Name, setup.Password = "Beta", "fixture-password-B"
	op(path, setup, 201, nil)
	mountA, mountB := "/spaces/"+idA, "/spaces/"+idB
	b := testBrowser(t, origin, "a")
	b.call(path, nil, 401, nil)
	b.call(mountA+service, nil, 401, nil)
	op(mountA+service, nil, 403, func(r *http.Request) { r.Header.Set("X-Coder-Client", b.clientID) })
	for _, endpoint := range []string{"/spaces/unknown" + service, "/spaces/%61" + idA[1:] + service, "/spaces/" + idA + "%2fcoder/v1/service"} {
		b.call(endpoint, nil, 404, nil)
	}
	if !bytes.Contains(b.call(mountA+client, nil, 200, nil), []byte("data-space=\""+idA+"\"")) {
		t.Fatal("missing server-authored mount")
	}
	login := func(mount, password string, want int) string {
		t.Helper()
		b.tag = ""
		b.call(mount+"/coder/team/login", map[string]string{"login": username, "password": "fixture-password-" + password}, want, nil)
		if want != 200 {
			return ""
		}
		var info struct{ Session string }
		b.call(mount+"/coder/team/session", nil, 200, &info)
		if info.Session == "" {
			t.Fatal("missing session")
		}
		b.tag = info.Session
		return info.Session
	}
	tagA := login(mountA, "A", 200)
	b.call(mountA+path, nil, 403, nil)
	b.call(mountA+"/spaces/personal"+service, nil, 403, nil)
	b.call(mountB+service, nil, 401, nil)
	var info struct {
		Model string `json:"default_model"`
		Setup bool   `json:"model_setup_required"`
	}
	b.call(mountA+service, nil, 200, &info)
	if !info.Setup || info.Model != "" {
		t.Fatal("a new team inherited operator model configuration")
	}
	config := map[string]string{"id": idA, "model": "openai:space-a", "api_key": "dedicated-key", "base_url": "http://not-loopback.example/v1"}
	op(path+"/model", config, 400, nil)
	config["base_url"] = provider.URL + "/v1"
	op(path+"/model", config, 200, nil)
	b.call(mountA+service, nil, 200, &info)
	if info.Setup || info.Model != "openai:space-a" {
		t.Fatal("own model not available")
	}
	var invite struct{ Invite string }
	b.call(mountA+"/coder/team/invite", map[string]string{"login": "reader", "role": team.Viewer}, 200, &invite)
	if !strings.HasPrefix(invite.Invite, origin+mountA+client+"#join=") {
		t.Fatal("invitation does not identify its team")
	}
	_, code, _ := strings.Cut(invite.Invite, "#join=")
	reader := testBrowser(t, origin, "b")
	reader.call(mountB+"/coder/team/invitation", map[string]string{"code": code}, 400, nil)
	// Use the same cookie jar, login name and browser identifier for both.
	// Server-assigned session tags and cookie paths must still be distinct.
	login(mountB, "A", 401)
	tagB := login(mountB, "B", 200)
	if tagA == tagB {
		t.Fatal("sessions not isolated")
	}
	b.tag = tagA
	b.call(mountB+service, nil, 401, nil)
	input := serviceIntakeRequest{RequestID: strings.Repeat("a", 32), Prompt: "Alpha task"}
	var task serviceIntakeResponse
	b.call(mountA+directory+"/intake", input, 201, &task)
	if !teamTaskID.MatchString(task.TaskID) {
		t.Fatal("no task")
	}
	b.call(mountA+"/coder/team/share", map[string]any{"task_id": task.TaskID, "sharing": "read", "revision": 1}, 200, nil)
	b.tag = tagB
	info.Model = ""
	b.call(mountB+service, nil, 200, &info)
	if !info.Setup || info.Model != "" {
		t.Fatal("model configuration crossed teams")
	}
	b.call(mountB+directory+"/"+task.TaskID, nil, 404, nil)
	b.call(mountB+directory+"/intake/receipt", map[string]string{"request_id": input.RequestID}, 404, nil)
	if bytes.Contains(b.call(mountB+directory, nil, 200, nil), []byte(task.TaskID)) {
		t.Fatal("task inventory crossed teams")
	}
	b.call(mountB+"/coder/team/logout", struct{}{}, 200, nil)
	b.tag = tagA
	b.call(mountA+directory+"/"+task.TaskID, nil, 200, nil)
	var index struct {
		Spaces []spaceEntry `json:"spaces"`
	}
	if json.Unmarshal(op(path, nil, 200, nil), &index) != nil || len(index.Spaces) != 2 || index.Spaces[0].Name != "Alpha" || index.Spaces[1].Name != "Beta" {
		t.Fatal("invalid catalog")
	}
	// Stop accepting traffic before re-opening the store. Sessions do not
	// survive restart, while tasks and model choices do.
	stop()
	// A reset link must return to its original mount, never to the
	// operator login or a newly created standalone service.
	dir := filepath.Join(root, "spaces", idA)
	var diagnostics bytes.Buffer
	if code := teamCommand(t.Context(), []string{"recover", "--home", dir, "--account", username}, &diagnostics, &diagnostics); code != 0 ||
		!strings.Contains(diagnostics.String(), "coder serve") || strings.Contains(diagnostics.String(), "#join=") {
		t.Fatal("expected recovery on the original Coder host")
	}
	link, err := os.ReadFile(team.InvitePath(dir, username))
	if err != nil || !bytes.HasPrefix(link, []byte(origin+mountA+client+"#join=")) {
		t.Fatal("incorrect space on recovery link")
	}
	diagnostics.Reset()
	// A single stale directory should remain visible but cannot be
	// entered or hide healthy spaces.
	missing := strings.Repeat("e", 32)
	if err := os.Mkdir(filepath.Join(root, "spaces", missing), 0700); err != nil {
		t.Fatal(err)
	}
	reopened := newSpaceHub(t.Context(), root, addr, &diagnostics)
	defer reopened.close()
	if len(reopened.spaces) != 2 || reopened.spaces[idA] == nil || reopened.spaces[idA].entry().Model != "openai:space-a" {
		t.Fatalf("reopen failed: %s", diagnostics.String())
	}
	if len(reopened.entries()) != 3 || !reopened.unavailable[missing].Unavailable || reopened.spaces[missing] != nil {
		t.Fatal("unavailable space not recorded separately")
	}
	if _, err := os.Stat(filepath.Join(root, "threads3", "sessions", "models.json")); !os.IsNotExist(err) {
		t.Fatal("personal model config changed")
	}
}

func TestSpaceDirectoryRejectsSymlink(t *testing.T) {
	root := coderTestRoot(t)
	target := coderTestRoot(t)
	if err := os.Symlink(target, filepath.Join(root, "spaces")); err != nil {
		t.Skip(err)
	}
	hub := newSpaceHub(context.Background(), root, "127.0.0.1:7788", io.Discard)
	defer hub.close()
	if err := hub.privateRoot(true); err == nil {
		t.Fatal("symlink accepted")
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/workspace"
)

func TestProjectFolders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "Projects", "小工具")
	state := filepath.Join(home, "Projects", "State")
	for _, name := range []string{root, filepath.Join(root, "src"), filepath.Join(root, ".keys"), state, filepath.Join(home, ".hidden"), filepath.Join(home, ".git")} {
		if err := os.MkdirAll(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".git", "private.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("must not be returned"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, ".hidden"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(home, "outside")); err != nil {
		t.Fatal(err)
	}
	api := serviceControl{state: state}.handler("operator", http.NotFoundHandler())
	const route = "/coder/v1/projects/folders"
	if agentRoute("POST", &url.URL{Path: route}) {
		t.Fatal("paired devices must never browse operator directories")
	}
	request := func(token, addr, data string, want int) projectFolderPage {
		t.Helper()
		r := httptest.NewRequest("POST", route, strings.NewReader(data))
		r.RemoteAddr = addr
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body)
		}
		var page projectFolderPage
		if want == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("not a valid uncached directory", w.Body)
			}
		}
		return page
	}
	const local = "127.0.0.1:5126"
	request("wrong", local, "{}", 401)
	request("operator", "192.0.2.1:8443", "{}", 403)
	request("operator", local, "{\"path\":\"/\"}", 400)
	first := request("operator", local, "{}", 200)
	if first.Path != home || !reflect.DeepEqual(first.Folders, []string{"Projects"}) || first.Git {
		t.Fatalf("unexpected home entry: %+v", first)
	}
	parent := request("operator", local, "{\"parts\":[\"Projects\"]}", 200)
	if !reflect.DeepEqual(parent.Folders, []string{"小工具"}) {
		t.Fatalf("state directory was listed: %+v", parent)
	}
	if _, err := listProjectFolders(home, home, nil); err == nil {
		t.Fatal("service state cannot be used as the folder root")
	}
	page := request("operator", "[::1]:3333", "{\"parts\":[\"Projects\",\"小工具\"]}", 200)
	if page.Path != root || !reflect.DeepEqual(page.Folders, []string{"src"}) || !page.Git || page.Truncated {
		t.Fatalf("unexpected repository: %+v", page)
	}
	for _, path := range [][]string{{"outside"}, {"Projects", "小工具", "link"}, {"."}, {".."}, {"/"}, {"Projects/小工具"},
		{"Projects", ".."}, {"Projects", "State"}, {".hidden"}, {"Projects", "小工具", "private.txt"}, {"c:\\tmp"}, {"foo\nbar"}} {
		data, _ := json.Marshal(map[string]any{"parts": path})
		request("operator", local, string(data), 404)
	}
}

func TestProjectFolderRecency(t *testing.T) {
	state := t.TempDir()
	id := "task-recency"
	dir := filepath.Join(state, "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	w := workspace.Workspace{ID: id, Repository: t.TempDir(), Path: filepath.Join(dir, "worktree"), Base: "base"}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	when := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(dir, "workspace.json"), when, when); err != nil {
		t.Fatal(err)
	}
	rows, err := workspace.List(state)
	if err != nil || len(rows) != 1 {
		t.Fatalf("listing revised workspace: %v, %d rows", err, len(rows))
	}
	if got := summarizeServiceTask(rows[0], true).RecordUpdatedMS; got != when.UnixMilli() {
		t.Fatalf("record update got %d, want %d", got, when.UnixMilli())
	}
}

func TestProjectFolderLimit(t *testing.T) {
	home := t.TempDir()
	for n := range maxProjectFolders + 1 {
		if err := os.Mkdir(filepath.Join(home, fmt.Sprint(n)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	page, err := listProjectFolders(home, "", nil)
	if err != nil || !page.Truncated || len(page.Folders) != maxProjectFolders {
		t.Fatalf("got %d folders, truncated %v, error %v", len(page.Folders), page.Truncated, err)
	}
}

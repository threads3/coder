package gitproject

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func textFile(body string) *File { return &File{Data: []byte(body)} }
func fixture(t *testing.T, seed Tree) Checkout {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "local project")
	if err := Seed(t.Context(), dir, seed); err != nil {
		t.Fatal(err)
	}
	co, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return co
}
func runGit(t *testing.T, co Checkout, args ...string) string {
	t.Helper()
	out, err := git(t.Context(), co.Root, args...)
	if err != nil {
		t.Fatalf("git %q: %v", args, err)
	}
	return out
}
func put(t *testing.T, co Checkout, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(co.Root, name), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}
func capture(t *testing.T, co Checkout, extra ...string) Capture {
	t.Helper()
	c, err := Working(t.Context(), co, extra, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestContinuingAfterDeletion(t *testing.T) {
	co := fixture(t, Tree{"kept": textFile("keep"), "edited": textFile("old")})
	if err := os.Remove(filepath.Join(co.Root, "edited")); err != nil {
		t.Fatal(err)
	}
	put(t, co, "returned", "changed locally")
	put(t, co, "unrelated", "private")
	index := runGit(t, co, "ls-files", "--stage")
	snapshot, err := Continuing(t.Context(), co, map[string]bool{"edited": true, "returned": true, "absent": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(snapshot.Files.Names(), []string{"kept", "returned"}) || string(snapshot.Files["returned"].Data) != "changed locally" || runGit(t, co, "ls-files", "--stage") != index {
		t.Fatal("deleted file restored, unselected path included or index changed")
	}
}

func TestProjectRoundTrip(t *testing.T) {
	ctx := t.Context()
	co := fixture(t, Tree{
		".gitignore": textFile("log/\n*.tmp\n"), ".gitattributes": textFile("*.md text eol=crlf\n"),
		"read me.md": textFile("old\n"), "src/待删除.txt": textFile("bye\n"), "keep": textFile("original\n"),
		"tool": {Data: []byte("#!/bin/sh\nexit 0\n"), Executable: true}, "raw.bin": {Data: []byte{0, 255, 1}},
	})
	put(t, co, "read me.md", "stage\n")
	runGit(t, co, "add", "read me.md")
	put(t, co, "read me.md", "half\n\nmiddle\n\nend\n")
	put(t, co, "scratch.tmp", "ignored")
	put(t, co, ".env", "not allowed")
	put(t, co, "extra.txt", "include me")
	put(t, co, "local.txt", "unselected")
	put(t, co, "to-remove", "staged addition")
	runGit(t, co, "add", "to-remove")
	if err := os.Remove(filepath.Join(co.Root, "src/待删除.txt")); err != nil {
		t.Fatal(err)
	}
	indexBefore := runGit(t, co, "ls-files", "--stage")
	preview := capture(t, co)
	if !slices.Equal(preview.Untracked, []string{"extra.txt", "local.txt"}) || preview.Omitted != 1 {
		t.Fatalf("choices=%v omitted=%v", preview.Untracked, preview.Omitted)
	}
	if _, err := Working(ctx, co, []string{"scratch.tmp"}, nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("ignored selected: %v", err)
	}
	c := capture(t, co, "extra.txt")
	if c.Files["local.txt"] != nil || c.Files[".env"] != nil || c.Files["src/待删除.txt"] != nil || c.Files["scratch.tmp"] != nil || !c.Files["tool"].Executable {
		t.Fatal(c.Files.Names())
	}
	remote := fixture(t, c.Files)
	if err := CheckFiles(ctx, remote.Root, c.Files, nil); err != nil {
		t.Fatal(err)
	}
	put(t, remote, "read me.md", "half\n\nmiddle\n\nend on host\n")
	put(t, remote, "raw.bin", string([]byte{1, 0, 255, 2}))
	put(t, remote, "新 文件.md", "result\n")
	if err := os.Remove(filepath.Join(remote.Root, "to-remove")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(remote.Root, "tool"), 0644); err != nil {
		t.Fatal(err)
	}
	returned := capture(t, remote, "新 文件.md")
	put(t, co, "keep", "unrelated\n")
	put(t, co, "read me.md", "half + my changes\n\nmiddle\n\nend\n")
	plan, err := Review(ctx, co, c.Files, returned.Files, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Conflicts != 0 || len(plan.Entries) != 5 || !strings.Contains(plan.Preview, "+end on host") || strings.Contains(plan.Preview, "GIT binary patch") {
		t.Fatalf("%+v %q", plan.Entries, plan.Preview)
	}
	if !bytes.Contains(plan.Patch, []byte("GIT binary patch")) {
		t.Fatal("binary change missing")
	}
	if err := plan.Apply(ctx); err != nil {
		t.Fatalf("apply: %v\n%s", err, plan.Patch)
	}
	after := capture(t, co, "extra.txt", "新 文件.md")
	if !after.Files["read me.md"].Equal(textFile("half + my changes\n\nmiddle\n\nend on host\n")) || !after.Files["keep"].Equal(textFile("unrelated\n")) {
		t.Fatal("lost local work")
	}
	if !after.Files["raw.bin"].Equal(returned.Files["raw.bin"]) || after.Files["tool"].Executable || after.Files["to-remove"] != nil || after.Files["新 文件.md"] == nil {
		t.Fatal("wrong result")
	}
	if runGit(t, co, "ls-files", "--stage") != indexBefore || runGit(t, co, "rev-parse", "HEAD") != co.Head {
		t.Fatal("changed operator index or HEAD")
	}
	if err := plan.Apply(ctx); !errors.Is(err, ErrChanged) {
		t.Fatalf("stale replay: %v", err)
	}
}

func TestConflictsAndDriftDoNotWrite(t *testing.T) {
	for _, step := range []string{"same-line", "deleted-locally", "created-locally", "ignored", "branch", "index", "during-review", "symlink", "policy"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			seed := Tree{"a.txt": textFile("one\n"), "b.txt": textFile("two\n"), ".gitignore": textFile("*.tmp\n")}
			co := fixture(t, seed)
			result, err := seed.Overlay(Tree{"a.txt": textFile("new\n"), "b.txt": textFile("changed\n"), "out.txt": textFile("also new\n")})
			if err != nil {
				t.Fatal(err)
			}
			var allow Allow
			switch step {
			case "same-line":
				put(t, co, "a.txt", "local\n")
			case "deleted-locally":
				if err := os.Remove(filepath.Join(co.Root, "a.txt")); err != nil {
					t.Fatal(err)
				}
			case "created-locally":
				put(t, co, "out.txt", "mine")
			case "branch":
				runGit(t, co, "checkout", "-b", "other")
			case "symlink":
				if err := os.Symlink(co.Root, filepath.Join(co.Root, "link")); err != nil {
					t.Skip(err)
				}
				result["link/injected.txt"] = textFile("never")
			case "ignored":
				result["hidden.tmp"] = textFile("never")
			case "policy":
				allow = func(s string) bool { return s != "a.txt" }
			}
			p, err := Review(ctx, co, seed, result, allow)
			switch step {
			case "index", "during-review":
				if err != nil {
					t.Fatal(err)
				}
				if step == "index" {
					put(t, co, "another", "other")
					runGit(t, co, "add", "another")
				} else {
					put(t, co, "a.txt", "newer local\n")
				}
				if !errors.Is(p.Apply(ctx), ErrChanged) {
					t.Fatal("accepted checkout drift")
				}
			case "same-line", "deleted-locally", "created-locally":
				if err != nil || p.Conflicts != 1 || !errors.Is(p.Apply(ctx), ErrConflict) {
					t.Fatalf("expected conflict: %v %+v", err, p.Entries)
				}
			default:
				if err == nil {
					t.Fatal("accepted unsafe review")
				}
			}
			body, err := os.ReadFile(filepath.Join(co.Root, "b.txt"))
			if err != nil || string(body) != "two\n" {
				t.Fatal("partial application")
			}
		})
	}
}

func TestBoundedPortableTrees(t *testing.T) {
	for _, name := range []string{"../escape", ".git/config", ".GiT/index", "a/.git", "a/../b", "dir//b", "a\\b", "/abs", "a\u202etxt", "NUL", "com1.txt", "d/.AWS/credentials", "d/.env", "id_ed25519", ".gitmodules", "GIT~1/HEAD", "git/config.", "folder/.ssh/a", "d/x.key", "foo:bar"} {
		if err := (Tree{name: textFile("bad")}).Validate(); !errors.Is(err, ErrPath) {
			t.Fatalf("accepted %q: %v", name, err)
		}
	}
	for _, pair := range [][2]string{{"f", "F"}, {"f", "Ｆ/b"}, {"Dir/a", "dir/b"}, {"d", "d/f"}, {"é", "e\u0301"}} {
		if err := (Tree{pair[0]: textFile("one"), pair[1]: textFile("two")}).Validate(); !errors.Is(err, ErrPath) {
			t.Fatalf("alias %q: %v", pair, err)
		}
	}
	if err := (Tree{"large": {Data: make([]byte, MaxFile+1)}}).Validate(); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
	if err := (Tree{".github/workflows/check.yml": textFile(""), ".env.example": textFile(""), ".gitignore": textFile("")}).Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := (Tree{}).Overlay(Tree{"never": nil}); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
}

func TestInspectMustSelectRoot(t *testing.T) {
	co := fixture(t, Tree{"src/x": textFile("a")})
	if _, err := Inspect(context.Background(), filepath.Join(co.Root, "src")); !errors.Is(err, ErrRepo) {
		t.Fatal(err)
	}
}

func TestRespectUserIgnores(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n\texcludesFile = ~/exclude-list\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "exclude-list"), []byte("*.private\n"), 0600); err != nil {
		t.Fatal(err)
	}
	co := fixture(t, Tree{"a": textFile("one")})
	put(t, co, "notes.private", "local only")
	put(t, co, "notes.md", "visible")
	r := capture(t, co)
	if !slices.Equal(r.Untracked, []string{"notes.md"}) {
		t.Fatal(r.Untracked)
	}
	if _, err := Working(ctx, co, []string{"notes.private"}, nil); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
	next, _ := r.Files.Overlay(Tree{"notes.private": textFile("host")})
	if _, err := Review(ctx, co, r.Files, next, nil); !errors.Is(err, ErrPath) {
		t.Fatal(err)
	}
}

func TestExplicitWholeFileResolutions(t *testing.T) {
	ctx := t.Context()
	base := Tree{"remove": textFile("before\n"), "keep": textFile("one\n"), "raw.bin": {Data: []byte{0, 1, 2}}}
	co := fixture(t, base)
	put(t, co, "remove", "newer local\n")
	put(t, co, "keep", "written after send\n")
	put(t, co, "raw.bin", string([]byte{0, 2, 9}))
	next := Tree{"keep": textFile("cloud\n"), "raw.bin": {Data: []byte{0, 5, 8}}, "addition": textFile("new\n")}
	p, err := Review(ctx, co, base, next, nil)
	if err != nil || p.Conflicts != 3 || !strings.Contains(p.Preview, "-written after send") || bytes.Contains(p.Patch, []byte("written after send")) || !bytes.Contains(p.Patch, []byte("-one")) {
		t.Fatalf("unsafe conflict preview: %v %s", err, p.Preview)
	}
	for _, choices := range []map[string]string{
		{"keep": "cloud"},
		{"keep": "cloud", "raw.bin": "local", "remove": "cloud", "addition": "local"},
		{"keep": "cloud", "other": "local", "remove": "cloud"},
		{"keep": "mine", "raw.bin": "local", "remove": "cloud"},
	} {
		if _, err := p.Resolve(ctx, choices); !errors.Is(err, ErrConflict) {
			t.Fatal(choices, err)
		}
	}
	plan, err := p.Resolve(ctx, map[string]string{"keep": "local", "raw.bin": "cloud", "remove": "cloud"})
	if err != nil || plan.Conflicts != 0 || len(plan.Entries) != 3 || !slices.Equal(plan.Kept, []string{"keep"}) || strings.Contains(plan.Preview, "written after send") {
		t.Fatal(plan, err)
	}
	if !errors.Is(p.Apply(ctx), ErrConflict) {
		t.Fatal("initial plan mutated")
	}
	if err = plan.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	result := capture(t, co, "addition")
	if result.Files["remove"] != nil || !result.Files["keep"].Equal(textFile("written after send\n")) || !result.Files["raw.bin"].Equal(next["raw.bin"]) || !result.Files["addition"].Equal(next["addition"]) {
		t.Fatal("resolution differs from review")
	}
}

func TestApplyRespectsReviewedBytes(t *testing.T) {
	ctx := t.Context()
	base := Tree{"a.txt": textFile("one\r\ntwo\r\n"), ".gitattributes": textFile("*.txt text eol=crlf ident\n")}
	co := fixture(t, base)
	// Use a normal operator checkout, without the worker's attributes.
	if err := os.Remove(filepath.Join(co.GitDir, "info", "attributes")); err != nil {
		t.Fatal(err)
	}
	next := Tree{"a.txt": textFile("a\r\ntwo\r\n"), "b.txt": textFile("new\n$Id$\n"), ".gitattributes": base[".gitattributes"]}
	p, err := Review(ctx, co, base, next, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Apply(ctx); err != nil {
		t.Fatalf("cannot apply exactly what was shown: %v", err)
	}
	local := capture(t, co, "b.txt")
	if local.Files.Digest() != next.Digest() {
		t.Fatal("checkout conversion changed the patch")
	}
}

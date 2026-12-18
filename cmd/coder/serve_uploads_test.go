package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeUploadName(t *testing.T) {
	valid := []string{"weekly.csv", "数据 表.xlsx", "notes (final).txt"}
	for _, name := range valid {
		if got, err := sanitizeUploadName(name); err != nil || got != name {
			t.Errorf("sanitizeUploadName(%q) = %q, %v; want passthrough", name, got, err)
		}
	}
	invalid := []string{"", "  ", "../escape.csv", "a/b.csv", "a\\b.csv", ".hidden", string(make([]byte, 200))}
	for _, name := range invalid {
		if _, err := sanitizeUploadName(name); err == nil {
			t.Errorf("sanitizeUploadName(%q) unexpectedly accepted", name)
		}
	}
}

func TestCopyStagedUploadsIntoWorkspace(t *testing.T) {
	state := t.TempDir()
	workspace := t.TempDir()

	// Stage one upload the way the handler does.
	id := "abc12345"
	dir := filepath.Join(serviceUploadsDir(state), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("day,received,solved\nMon,100,80\n")
	if err := os.WriteFile(filepath.Join(dir, "weekly.csv"), content, 0o600); err != nil {
		t.Fatal(err)
	}

	names, err := copyStagedUploadsIntoWorkspace(state, workspace, []string{id})
	if err != nil {
		t.Fatalf("copy staged uploads: %v", err)
	}
	if len(names) != 1 || names[0] != "weekly.csv" {
		t.Fatalf("names = %v, want [weekly.csv]", names)
	}
	copied, err := os.ReadFile(filepath.Join(workspace, "weekly.csv"))
	if err != nil {
		t.Fatalf("read copied file: %v", err)
	}
	if string(copied) != string(content) {
		t.Fatalf("copied bytes differ: %q vs %q", copied, content)
	}
	// Staging is consumed after copy so single-use materials do not linger.
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("staging dir should be consumed, stat err = %v", err)
	}

	// A second intake retry with the same id must fail honestly rather than
	// silently skipping the operator's materials.
	if _, err := copyStagedUploadsIntoWorkspace(state, workspace, []string{id}); err == nil {
		t.Fatal("reused upload id must fail after consumption")
	}
}

func TestCopyStagedUploadsRefusesCollision(t *testing.T) {
	state := t.TempDir()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "existing.csv"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	id := "deadbeef"
	dir := filepath.Join(serviceUploadsDir(state), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "existing.csv"), []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyStagedUploadsIntoWorkspace(state, workspace, []string{id}); err == nil {
		t.Fatal("name collision must fail rather than overwrite workspace content")
	}
	// The original file is untouched because the copy failed before writing.
	content, _ := os.ReadFile(filepath.Join(workspace, "existing.csv"))
	if string(content) != "original" {
		t.Fatalf("collision must not overwrite: got %q", content)
	}
}

func TestUploadBase64RoundTrip(t *testing.T) {
	raw := []byte{0x00, 0xff, 0x42, 'c', 's', 'v'}
	encoded := base64.StdEncoding.EncodeToString(raw)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || strings.Compare(string(decoded), string(raw)) != 0 {
		t.Fatalf("round trip mismatch: %v", err)
	}
}

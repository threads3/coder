package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	invalid := []string{"", "  ", "../escape.csv", "a/b.csv", "a\\b.csv", ".hidden", "bad\nname", string(make([]byte, 200))}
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
	id := "abc12345abc12345"
	dir := filepath.Join(serviceUploadsDir(state), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("day,received,solved\nMon,100,80\n")
	if err := os.WriteFile(filepath.Join(dir, "weekly.csv"), content, 0o600); err != nil {
		t.Fatal(err)
	}

	names, err := copyStagedUploadsIntoWorkspace(state, workspace, []serviceUploadResponse{{ID: id}})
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
	if _, err := copyStagedUploadsIntoWorkspace(state, workspace, []serviceUploadResponse{{ID: id}}); err == nil {
		t.Fatal("reused upload id must fail after consumption")
	}
}

func TestCopyStagedUploadsRefusesCollision(t *testing.T) {
	state := t.TempDir()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "existing.csv"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	id := "deadbeefdeadbeef"
	dir := filepath.Join(serviceUploadsDir(state), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "existing.csv"), []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyStagedUploadsIntoWorkspace(state, workspace, []serviceUploadResponse{{ID: id}}); err == nil {
		t.Fatal("name collision must fail rather than overwrite workspace content")
	}
	// The original file is untouched because the copy failed before writing.
	content, _ := os.ReadFile(filepath.Join(workspace, "existing.csv"))
	if string(content) != "original" {
		t.Fatalf("collision must not overwrite: got %q", content)
	}
}

func TestUploadRequestLimits(t *testing.T) {
	c := serviceControl{state: t.TempDir()}
	for _, size := range []int{0, serviceUploadMaxBytes, serviceUploadMaxBytes + 1} {
		raw := bytes.Repeat([]byte{0x42}, size)
		data, err := json.Marshal(serviceUploadRequest{Name: "数据.csv", ContentBase64: base64.StdEncoding.EncodeToString(raw)})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		c.uploadIntakeFile(rec, httptest.NewRequest(http.MethodPost, "/coder/v1/uploads", bytes.NewReader(data)))
		if size != serviceUploadMaxBytes {
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("size %d: status %d", size, rec.Code)
			}
			continue
		}
		var got serviceUploadResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Size != size {
			t.Fatalf("upload at limit: %d %s", rec.Code, rec.Body.String())
		}
		path, _, err := stagedUpload(c.state, got.ID)
		if err != nil {
			t.Fatal(err)
		}
		if content, err := os.ReadFile(path); err != nil || !bytes.Equal(content, raw) {
			t.Fatalf("staged bytes differ: %v", err)
		}
		if decodeServiceJSON(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data)), &serviceUploadRequest{}) {
			t.Fatal("unrelated endpoints must keep their smaller limit")
		}
	}
}

func TestAttachmentBatchRollsBackOnFailure(t *testing.T) {
	state, workspace := t.TempDir(), t.TempDir()
	id := "0123456789abcdef"
	dir := filepath.Join(serviceUploadsDir(state), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "report.csv")
	if err := os.WriteFile(source, []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"", ".", "..", strings.Repeat("x", 16), id} {
		if _, err := copyStagedUploadsIntoWorkspace(state, workspace, []serviceUploadResponse{{ID: id}, {ID: invalid}}); err == nil {
			t.Fatalf("accepted invalid or duplicate attachment %q", invalid)
		}
		if _, err := os.Stat(filepath.Join(workspace, "report.csv")); !os.IsNotExist(err) {
			t.Fatalf("partial copy after failure: %v", err)
		}
		if _, err := os.Stat(source); err != nil {
			t.Fatal(err)
		}
	}
}

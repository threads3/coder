package main

// Staged intake attachments (C23). The general-agent first step for document
// work is handing over a file, not naming a Git repository. Operators stage
// small files before task creation; intake copies them into the fresh
// workspace root and the opening prompt names them explicitly, so the model
// never has to guess the materials exist and the operator sees exactly what
// was referenced.

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	serviceUploadMaxBytes  = 2 << 20 // 2 MiB per file: documents and data, not media archives
	serviceUploadMaxCount  = 8
	serviceUploadNameLimit = 120
)

type serviceUploadRequest struct {
	Name          string `json:"name"`
	ContentBase64 string `json:"content_base64"`
}

type serviceUploadResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int    `json:"size"`
}

// sanitizeUploadName confines the staged file to a bare basename. Anything
// with path separators, drive letters, or control characters is rejected
// outright rather than massaged: ambiguous names becoming different files
// inside the workspace would be a quiet integrity failure.
func sanitizeUploadName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > serviceUploadNameLimit {
		return "", errors.New("file name is empty or too long")
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 || trimmed != filepath.Base(trimmed) || strings.ContainsAny(trimmed, "\\/\x00") || strings.HasPrefix(trimmed, ".") {
		return "", fmt.Errorf("file name %q must be a plain name without path separators", trimmed)
	}
	return trimmed, nil
}

func serviceUploadsDir(state string) string {
	return filepath.Join(state, "uploads")
}

func (c serviceControl) uploadIntakeFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("upload requires POST"))
		return
	}
	var request serviceUploadRequest
	// Base64 expands the file by roughly a third. Allow bounded space for
	// the JSON envelope and escaped filename without raising other API limits.
	limit := base64.StdEncoding.EncodedLen(serviceUploadMaxBytes) + 2048
	if !decodeServiceJSONLimit(w, r, &request, int64(limit)) {
		return
	}
	name, err := sanitizeUploadName(request.Name)
	if err != nil {
		writeServiceFieldError(w, http.StatusBadRequest, "file", "upload_name_invalid", err.Error())
		return
	}
	content, err := base64.StdEncoding.DecodeString(request.ContentBase64)
	if err != nil {
		writeServiceFieldError(w, http.StatusBadRequest, "file", "upload_encoding_invalid", "content_base64 is not valid base64")
		return
	}
	if len(content) == 0 {
		writeServiceFieldError(w, http.StatusBadRequest, "file", "upload_empty", "empty files carry no information; attach a non-empty file")
		return
	}
	if len(content) > serviceUploadMaxBytes {
		writeServiceFieldError(w, http.StatusBadRequest, "file", "upload_too_large", fmt.Sprintf("file exceeds the %d MiB per-file limit", serviceUploadMaxBytes>>20))
		return
	}
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("allocate upload id: %w", err))
		return
	}
	id := hex.EncodeToString(idBytes)
	dir := filepath.Join(serviceUploadsDir(c.state), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("create upload staging dir: %w", err))
		return
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("stage upload bytes: %w", err))
		return
	}
	writeServiceJSON(w, http.StatusOK, serviceUploadResponse{ID: id, Name: name, Size: len(content)})
}

// stagedUpload resolves an upload id back to its staged file, verifying the
// directory layout rather than trusting the id as a path fragment.
func stagedUpload(state, id string) (string, string, error) {
	if len(id) != 16 {
		return "", "", errors.New("invalid upload id")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", "", errors.New("invalid upload id")
	}
	dir := filepath.Join(serviceUploadsDir(state), id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", fmt.Errorf("staged upload %s is unavailable: %w", id, err)
	}
	if len(entries) != 1 || !entries[0].Type().IsRegular() {
		return "", "", fmt.Errorf("staged upload %s is corrupt (expected exactly one file)", id)
	}
	return filepath.Join(dir, entries[0].Name()), entries[0].Name(), nil
}

// copyStagedUploadsIntoWorkspace materializes the operator's attachments at
// the workspace root. Copy-then-clean keeps staging idempotent for retries
// while ensuring consumed single-use materials do not linger in the state
// directory beyond the intake that referenced them.
func copyStagedUploadsIntoWorkspace(state, workspacePath string, uploadIDs []string) (names []string, err error) {
	if len(uploadIDs) > serviceUploadMaxCount {
		return nil, fmt.Errorf("at most %d attachments per task", serviceUploadMaxCount)
	}
	names = make([]string, 0, len(uploadIDs))
	created := make([]string, 0, len(uploadIDs))
	defer func() {
		if err != nil {
			for _, target := range created {
				_ = os.Remove(target)
			}
		}
	}()
	for _, id := range uploadIDs {
		source, name, err := stagedUpload(state, id)
		if err != nil {
			return nil, err
		}
		content, err := os.ReadFile(source)
		if err != nil {
			return nil, fmt.Errorf("read staged upload %s: %w", name, err)
		}
		target := filepath.Join(workspacePath, name)
		file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("workspace already contains a file named %s; rename the attachment", name)
		}
		if err != nil {
			return nil, fmt.Errorf("create attachment %s: %w", name, err)
		}
		created = append(created, target)
		_, writeErr := file.Write(content)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return nil, fmt.Errorf("copy attachment %s into workspace: %w", name, err)
		}
		names = append(names, name)
	}
	for _, id := range uploadIDs {
		_ = os.RemoveAll(filepath.Join(serviceUploadsDir(state), id))
	}
	return names, nil
}

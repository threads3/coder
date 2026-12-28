package main

// Staged intake attachments (C23). The general-agent first step for document
// work is handing over a file, not naming a Git repository. Operators stage
// small files before task creation; intake copies them into the fresh
// workspace root and the opening prompt names them explicitly, so the model
// never has to guess the materials exist and the operator sees exactly what
// was referenced.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/threads3/coder/internal/safety"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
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
	ID     string `json:"id"`
	Name   string `json:"name"`
	Size   int    `json:"size"`
	Digest string `json:"sha256"`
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

// Common credential and browser-profile names should never leave the local
// service as paired attachments. This is a filename check, not a content scan.
func allowedAgentFile(name string) bool {
	clean, err := sanitizeUploadName(name)
	if err != nil || clean != name || safety.SensitiveWorkspaceFile(name) {
		return false
	}
	switch strings.ToLower(name) {
	case "credentials", "credentials.json", "cookies", "cookies.sqlite", "login data", "operator-token":
		return false
	}
	return true
}

func validateUploadManifest(req serviceIntakeRequest, paired bool) error {
	if len(req.Uploads) > 0 && len(req.UploadIDs) > 0 || len(req.Uploads)+len(req.UploadIDs) > serviceUploadMaxCount {
		return errors.New("invalid attachment list")
	}
	names := make(map[string]bool)
	ids := make(map[string]bool)
	for _, entry := range req.Uploads {
		name, err := sanitizeUploadName(entry.Name)
		if err != nil || name != entry.Name || names[name] || paired && !allowedAgentFile(name) {
			return errors.New("invalid or repeated attachment name")
		}
		if len(entry.ID) != 16 || strings.Trim(entry.ID, "0123456789abcdef") != "" || ids[entry.ID] ||
			entry.Size <= 0 || entry.Size > serviceUploadMaxBytes ||
			len(entry.Digest) != sha256.Size*2 || strings.Trim(entry.Digest, "0123456789abcdef") != "" {
			return errors.New("invalid attachment metadata")
		}
		names[name], ids[entry.ID] = true, true
	}
	return nil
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
	if (c.team != nil || r.Context().Value(pairedDeviceKey{}) == true) && !allowedAgentFile(name) {
		writeServiceFieldError(w, 400, "file", "protected_attachment", "remove the protected attachment before sending")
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
	if c.team != nil {
		me, ok := team.Actor(r.Context())
		if !ok || c.team.RecordUpload(r.Context(), me, id) != nil {
			_ = os.RemoveAll(dir)
			writeServiceError(w, 403, errors.New("cannot register account upload"))
			return
		}
	}
	digest := sha256.Sum256(content)
	writeServiceJSON(w, http.StatusOK, serviceUploadResponse{ID: id, Name: name, Size: len(content), Digest: hex.EncodeToString(digest[:])})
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
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", "", errors.New("staged attachment unavailable")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", fmt.Errorf("staged upload %s is unavailable: %w", id, err)
	}
	if len(entries) != 1 || !entries[0].Type().IsRegular() {
		return "", "", fmt.Errorf("staged upload %s is corrupt (expected exactly one file)", id)
	}
	name, err := sanitizeUploadName(entries[0].Name())
	if err != nil || name != entries[0].Name() {
		return "", "", errors.New("invalid staged filename")
	}
	return filepath.Join(dir, name), name, nil
}

// copyStagedUploadsIntoWorkspace materializes the operator's attachments at
// the workspace root. Copy-then-clean keeps staging idempotent for retries
// while ensuring consumed single-use materials do not linger in the state
// directory beyond the intake that referenced them.
func copyStagedUploadsIntoWorkspace(state, workspacePath string, uploads []serviceUploadResponse) (names []string, err error) {
	if len(uploads) > serviceUploadMaxCount {
		return nil, fmt.Errorf("at most %d attachments per task", serviceUploadMaxCount)
	}
	names = make([]string, 0, len(uploads))
	created := make([]string, 0, len(uploads))
	defer func() {
		if err != nil {
			for _, target := range created {
				_ = os.Remove(target)
			}
		}
	}()
	for _, entry := range uploads {
		source, name, err := stagedUpload(state, entry.ID)
		if err != nil {
			return nil, err
		}
		fileIn, err := os.Open(source)
		if err != nil {
			return nil, fmt.Errorf("open staged upload %s: %w", name, err)
		}
		content, readErr := io.ReadAll(io.LimitReader(fileIn, serviceUploadMaxBytes+1))
		if err := errors.Join(readErr, fileIn.Close()); err != nil {
			return nil, fmt.Errorf("read staged upload %s: %w", name, err)
		}
		if len(content) == 0 || len(content) > serviceUploadMaxBytes {
			return nil, errors.New("invalid staged attachment size")
		}
		if entry.Digest != "" {
			digest := sha256.Sum256(content)
			if entry.Name != name || entry.Size != len(content) || hex.EncodeToString(digest[:]) != entry.Digest {
				return nil, errors.New("attachment changed after upload")
			}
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
	for _, upload := range uploads {
		_ = os.RemoveAll(filepath.Join(serviceUploadsDir(state), upload.ID))
	}
	return names, nil
}

// Compare only the bounded inputs in the accepted manifest. A missing,
// unreadable or replaced file needs review, even if the patch is empty.
// These are the workspace copies, never paths on the submitting computer.
func serviceInputReview(item workspace.Workspace) []string {
	if len(item.InputDigests) == 0 {
		return nil
	}
	root, err := os.OpenRoot(item.Path)
	if err != nil {
		return item.InputFiles
	}
	defer root.Close()
	var review []string
	for _, name := range item.InputFiles {
		if !inputMatches(root, name, item.InputDigests[name]) {
			review = append(review, name)
		}
	}
	return review
}

func inputMatches(root *os.Root, name, want string) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > serviceUploadMaxBytes {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(file, serviceUploadMaxBytes+1))
	return err == nil && n == info.Size() && hex.EncodeToString(sum.Sum(nil)) == want
}

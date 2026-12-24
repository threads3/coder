package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	bundleMaxBytes = 32 << 20
	bundleMaxFiles = 50
)

type bundleFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type bundleManifest struct {
	Files    []bundleFile `json:"files"`
	Omitted  int          `json:"omitted"`
	MaxFiles int          `json:"max_files"`
	MaxBytes int64        `json:"max_bytes"`
	Revision string       `json:"revision"`
}

type bundleSelection struct {
	Revision string   `json:"revision"`
	Paths    []string `json:"paths"`
}

// A ZIP may be unpacked on a different operating system. Keep the original
// path in the archive. Normalize only for checking aliases and unsafe names.
func bundleKey(name string) string {
	return cases.Fold().String(norm.NFKC.String(name))
}

func portableOutputPath(name string) bool {
	if !serviceFilePath(name) || len(name) > 1024 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		normalized := bundleKey(part)
		if len(part) > 255 || strings.HasPrefix(normalized, ".") || strings.HasSuffix(normalized, ".") ||
			strings.TrimSpace(normalized) != normalized || strings.ContainsAny(normalized, "\\/<>:\"|?*") ||
			strings.IndexFunc(normalized, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
			return false
		}
		base, _, _ := strings.Cut(normalized, ".")
		switch strings.TrimSpace(base) {
		case "aux", "nul", "con", "prn", "conin$", "conout$", "clock$":
			return false
		}
		if len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) && base[3] >= '0' && base[3] <= '9' {
			return false
		}
	}
	return true
}

// Remove both sides of a file/file or file/directory alias. Never resolve
// a collision by silently renaming a file or choosing one of the two.
func bundlePaths(item workspace.Workspace, names []string) []string {
	listed := make(map[string]int)
	for _, name := range item.InputFiles {
		listed[bundleKey(name)]++
	}
	directories := make(map[string]bool)
	for _, name := range names {
		if !portableOutputPath(name) {
			continue
		}
		key := bundleKey(name)
		listed[key]++
		for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
			directories[dir] = true
		}
	}
	allowed := t3.AutomaticFileRead(item.Path, item.Policy)
	var result []string
	for _, name := range names {
		if !portableOutputPath(name) || !allowed(name) {
			continue
		}
		key := bundleKey(name)
		if listed[key] != 1 || directories[key] {
			continue
		}
		conflict := false
		for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
			if listed[dir] > 0 {
				conflict = true
				break
			}
		}
		if !conflict {
			result = append(result, name)
		}
	}
	return result
}

func prepareBundle(ctx context.Context, item workspace.Workspace, ref, turn string, patch servicePatchSummary) (bundleManifest, map[string]workspace.SnapshotOutput, error) {
	names := bundlePaths(item, patch.FileNames)
	tree, outputs, err := item.SnapshotOutputs(ctx, ref, names)
	if err != nil {
		return bundleManifest{}, nil, err
	}
	plan := bundleManifest{Files: []bundleFile{}, MaxBytes: bundleMaxBytes, MaxFiles: bundleMaxFiles}
	for _, name := range names {
		if file, ok := outputs[name]; ok {
			plan.Files = append(plan.Files, bundleFile{Path: name, Size: file.Size})
		}
	}
	plan.Omitted = patch.Files - len(plan.Files)
	// Recompute this binding on POST. Neither the tree nor a ref is accepted
	// from the client. A ref change with identical byte counts still expires it.
	record, err := json.Marshal([]any{item.ID, item.Thread, turn, tree, plan})
	if err != nil {
		return bundleManifest{}, nil, err
	}
	sum := sha256.Sum256(record)
	plan.Revision = hex.EncodeToString(sum[:])
	return plan, outputs, nil
}

func (s bundleSelection) valid(outputs map[string]workspace.SnapshotOutput) bool {
	if len(s.Paths) == 0 || len(s.Paths) > bundleMaxFiles {
		return false
	}
	visited := make(map[string]bool)
	var size int64
	for _, name := range s.Paths {
		file, ok := outputs[name]
		if !ok || visited[name] || file.Size < 0 || file.Size > bundleMaxBytes-size {
			return false
		}
		visited[name] = true
		size += file.Size
	}
	return true
}

// Finish the full, bounded ZIP before sending a success header. A vanished
// blob or cancelled read must not leave a plausible but partial download.
func encodeBundle(ctx context.Context, paths []string, outputs map[string]workspace.SnapshotOutput) ([]byte, error) {
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, name := range paths {
		content, err := outputs[name].Read(ctx)
		if err != nil {
			return nil, err
		}
		entry, err := archive.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err = io.WriteString(entry, content); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func (c serviceControl) outputBundle(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	query := r.URL.Query()
	turn := query.Get("turn")
	if turn == "" || len(turn) > 512 || len(query["turn"]) != 1 {
		writeServiceError(w, http.StatusBadRequest, errors.New("invalid saved turn"))
		return
	}
	var selection bundleSelection
	if r.Method == http.MethodPost && !decodeServiceJSONLimit(w, r, &selection, 128<<10) {
		return
	}
	item, err := workspace.Open(ctx, c.state, id)
	if err != nil || item.InPlace || item.Thread == "" {
		writeServiceError(w, http.StatusNotFound, errors.New("no local task with saved outputs"))
		return
	}
	ref, _, err := c.fileSnapshot(ctx, item, turn)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, err)
		return
	}
	patch := readServiceArtifactSummary(c.state, id).Patch
	plan, outputs, err := prepareBundle(ctx, item, ref, turn, patch)
	if err != nil || !patch.Available {
		writeServiceError(w, http.StatusConflict, errors.New("saved outputs unavailable"))
		return
	}
	if r.Method != http.MethodPost {
		writeServiceJSON(w, http.StatusOK, plan)
		return
	}
	if selection.Revision != plan.Revision {
		writeServiceError(w, http.StatusConflict, errors.New("file list changed, review the saved outputs again"))
		return
	}
	if !selection.valid(outputs) {
		writeServiceError(w, http.StatusBadRequest, errors.New("invalid selection or bundle limit exceeded"))
		return
	}
	data, err := encodeBundle(ctx, selection.Paths, outputs)
	if err != nil {
		writeServiceError(w, http.StatusConflict, errors.New("saved outputs unavailable"))
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\"coder-files.zip\"")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

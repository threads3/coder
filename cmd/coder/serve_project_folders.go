package main

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This is a local operator action, never an agent or paired-device tool. The
// UI requests one directory only after a click. No recursive search, file
// names, Git commands, or arbitrary absolute paths on this endpoint.
func (c serviceControl) projectFolders(w http.ResponseWriter, r *http.Request) {
	if r.Context().Value(pairedDeviceKey{}) == true || validateLoopbackAddr(r.RemoteAddr) != nil {
		writeServiceError(w, http.StatusForbidden, errors.New("local operator required"))
		return
	}
	var req struct {
		Parts []string `json:"parts"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 8192) {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || filepath.Dir(home) == filepath.Clean(home) {
		writeServiceError(w, http.StatusNotFound, errors.New("home directory unavailable"))
		return
	}
	page, err := listProjectFolders(home, c.state, req.Parts)
	if err != nil {
		writeServiceError(w, http.StatusNotFound, errors.New("folder unavailable"))
		return
	}
	writeServiceJSON(w, http.StatusOK, page)
}

const maxProjectFolders = 256

type projectFolderPage struct {
	Path      string   `json:"path"`
	Folders   []string `json:"folders"`
	Git       bool     `json:"git"`
	Truncated bool     `json:"truncated"`
}

func visibleFolderPart(name string) bool {
	return name != "" && name[0] != '.' && filepath.IsLocal(name) && utf8.ValidString(name) &&
		!strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func listProjectFolders(home, state string, parts []string) (projectFolderPage, error) {
	var page projectFolderPage
	if len(parts) > 64 {
		return page, fs.ErrInvalid
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return page, err
	}
	defer func() { _ = root.Close() }()
	stateInfo, _ := os.Stat(state)
	if base, err := root.Stat("."); err != nil || os.SameFile(base, stateInfo) {
		return page, fs.ErrInvalid
	}
	for _, part := range parts {
		if !visibleFolderPart(part) {
			return page, fs.ErrInvalid
		}
		before, err := root.Lstat(part)
		if err != nil || !before.IsDir() || os.SameFile(before, stateInfo) {
			return page, fs.ErrInvalid
		}
		// Narrow the root one component at a time. A concurrent replacement
		// must not turn the checked directory into a link to a hidden sibling.
		next, err := root.OpenRoot(part)
		if err != nil {
			return page, err
		}
		_ = root.Close()
		root = next
		if after, err := root.Stat("."); err != nil || !os.SameFile(before, after) {
			return page, fs.ErrInvalid
		}
	}
	dir, err := root.Open(".")
	if err != nil {
		return page, err
	}
	defer dir.Close()
	page.Path = filepath.Join(home, filepath.Join(parts...))
	page.Folders = []string{}
	// Home is the starting location, not a selection. It can itself have
	// Git metadata (for dotfiles, for example). Opening the browser must
	// never inspect it or offer the whole home as the default project.
	if len(parts) > 0 {
		if meta, err := root.Lstat(".git"); err == nil {
			page.Git = meta.IsDir() || meta.Mode().IsRegular()
		}
	}
	// Bound both reads (including non-directory entries) and response size.
	// Manual entry stays available for larger or out-of-tree repositories.
	const limit = 4096
	entries, err := dir.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return page, err
	}
	page.Truncated = len(entries) > limit
	for _, entry := range entries[:min(len(entries), limit)] {
		if !entry.IsDir() || !visibleFolderPart(entry.Name()) || filepath.Join(page.Path, entry.Name()) == filepath.Clean(state) {
			continue
		}
		if len(page.Folders) == maxProjectFolders {
			page.Truncated = true
			break
		}
		page.Folders = append(page.Folders, entry.Name())
	}
	slices.Sort(page.Folders)
	return page, nil
}

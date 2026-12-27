// Package gitproject moves a reviewed Git working tree across a paired link.
// Only regular file contents, executable bits and relative names cross the
// link. Git history, config, remotes and credential helpers stay on the owner.
package gitproject

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/threads3/coder/internal/safety"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	MaxFiles = 10000
	MaxBytes = 64 << 20
	MaxFile  = 16 << 20
	MaxNames = 2 << 20
)

var (
	ErrLimit    = errors.New("project exceeds transfer limits")
	ErrPath     = errors.New("project contains unsupported paths, links, submodules or unresolved changes")
	ErrChanged  = errors.New("checkout or reviewed version changed")
	ErrRepo     = errors.New("select the root folder of a Git project with a commit")
	ErrConflict = errors.New("local and returned changes conflict")
)

type File struct {
	Data       []byte `json:"data"`
	Executable bool   `json:"executable,omitempty"`
}

func (f *File) Equal(other *File) bool {
	if f == nil || other == nil {
		return f == other
	}
	return f.Executable == other.Executable && bytes.Equal(f.Data, other.Data)
}

// A nil entry is a deletion and is only legal in a delta.
type Tree map[string]*File

func (t Tree) Names() []string { return slices.Sorted(maps.Keys(t)) }

func (t Tree) Digest() string {
	h := sha256.New()
	for _, name := range t.Names() {
		file := t[name]
		fmt.Fprintf(h, "%d:%s", len(name), name)
		if file == nil {
			h.Write([]byte("-"))
			continue
		}
		fmt.Fprintf(h, "%t:%d:", file.Executable, len(file.Data))
		h.Write(file.Data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (t Tree) Size() int {
	size := 0
	for _, f := range t {
		if f != nil {
			size += len(f.Data)
		}
	}
	return size
}

func Diff(base, result Tree) Tree {
	d := Tree{}
	for name, old := range base {
		if !old.Equal(result[name]) {
			d[name] = result[name]
		}
	}
	for name, current := range result {
		if base[name] == nil {
			d[name] = current
		}
	}
	return d
}

// Overlay never interprets a peer-supplied path as an OS path. It verifies
// the entire resulting tree, including aliases spanning unchanged directories.
func (t Tree) Overlay(delta Tree) (Tree, error) {
	if len(delta) > 2*MaxFiles {
		return nil, ErrLimit
	}
	next := maps.Clone(t)
	for name, f := range delta {
		if f == nil {
			if next[name] == nil {
				return nil, ErrChanged
			}
			delete(next, name)
		} else {
			next[name] = f
		}
	}
	return next, next.Validate()
}

func portableKey(name string) string {
	return cases.Fold().String(norm.NFKC.String(name))
}

// Filter credentials by name before opening the file, including in a
// committed tree. Path rules supplied by the task are applied separately.
func Protected(name string) bool {
	key := portableKey(name)
	if safety.SensitiveWorkspaceFile(key) {
		return true
	}
	for part := range strings.SplitSeq(key, "/") {
		switch part {
		case ".ssh", ".aws", ".gnupg", ".kube", ".docker", ".config", ".gitconfig",
			"credentials", "credentials.json", "cookies", "cookies.sqlite", "login data", "operator-token":
			return true
		}
	}
	return false
}

func validName(name string) bool {
	if name == "" || len(name) > 1024 || !utf8.ValidString(name) || !filepath.IsLocal(name) || strings.Contains(name, "\\") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		n := portableKey(part)
		if len(part) > 255 || n == "" || n == ".git" || n == "git~1" || n == ".gitmodules" || strings.HasSuffix(n, ".") ||
			strings.TrimSpace(n) != n || strings.ContainsAny(n, "\\/:<>\"|?*") ||
			strings.IndexFunc(n, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
			return false
		}
		base, _, _ := strings.Cut(n, ".")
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

func (t Tree) Validate() error {
	if len(t) > MaxFiles || t.Size() > MaxBytes {
		return ErrLimit
	}
	seen := map[string]string{}
	names := 0
	for name, f := range t {
		names += len(name)
		if names > MaxNames || f != nil && len(f.Data) > MaxFile {
			return ErrLimit
		}
		if f == nil || !validName(name) || Protected(name) {
			return ErrPath
		}
		for current := name; current != "."; current = path.Dir(current) {
			key := portableKey(current)
			if prior := seen[key]; (prior != "" && prior != current) || (current != name && t[current] != nil) {
				return ErrPath
			}
			seen[key] = current
		}
	}
	return nil
}

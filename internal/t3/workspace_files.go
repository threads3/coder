package t3

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/threads3/coder/internal/safety"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/tool"
)

type workspaceFiles struct {
	workdir     string
	permissions []deep.Permission
	rules       []policy.Rule
	hidden      []string
}

// Respect the engine's hidden roots as well as the task's own file rules.
// Composite tools do not need exceptions for reading an internal skills tree.
func (f workspaceFiles) forCall(c tool.Call) workspaceFiles {
	f.hidden = c.HiddenPaths
	return f
}

func workspaceBaseName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, "/\\:\x00\r\n") && !safety.SensitiveWorkspaceFile(name)
}

// File permissions can pause a single ordinary file tool. A composite tool
// cannot assume that approval for one operation also covers the others. Fail
// closed when a constituent file operation has a separate ask or deny rule.
func (f workspaceFiles) allowed(name string, op deep.Operation) bool {
	if !workspaceBaseName(name) {
		return false
	}
	return f.allowedPath(name, op)
}

// Callers validate the relative path and pin each directory before reading.
// The permission check always uses the full path, not just the basename.
func (f workspaceFiles) allowedPath(name string, op deep.Operation) bool {
	full := filepath.ToSlash(filepath.Join(f.workdir, name))
	for _, hidden := range f.hidden {
		if isWithin(hidden, filepath.FromSlash(full)) {
			return false
		}
	}
	if firstPermissionVerdict(f.permissions, op, full) == permissionAskOrDeny {
		return false
	}
	spec := tool.Spec{Name: "read_file", Effect: tool.EffectReadOnly}
	if op == deep.OpWrite {
		spec = tool.Spec{Name: "write_file", Effect: tool.EffectWorkspaceWrite}
	}
	return policy.Evaluate(policy.Config{Mode: policy.ModeAutoEdit, Rules: f.rules}, spec, nil, policy.Env{}) == policy.DecisionAllow
}

// readBytes is shared by tools that require a bounded snapshot. Recheck
// identity on the open descriptor and bound reads even if the file grows.
func (f workspaceFiles) readBytes(root *os.Root, name string, limit int) ([]byte, error) {
	if !f.allowed(name, deep.OpRead) {
		return nil, errors.New("file policy requires a separate read or denies access")
	}
	return f.readRegular(root, name, limit)
}

func (f workspaceFiles) readRegular(root *os.Root, name string, limit int) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, errors.New("expected a regular file within the size limit, no symlinks")
	}
	for _, hidden := range f.hidden {
		if st, err := os.Stat(hidden); err == nil && os.SameFile(info, st) {
			return nil, errors.New("file is not accessible")
		}
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("file changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return raw, nil
}

// Contract snapshots can refer to a nested project file. Other composite
// tools (for example page exports) keep their single-directory contract.
func contractPath(name string) bool {
	if !filepath.IsLocal(name) || filepath.ToSlash(filepath.Clean(name)) != name ||
		strings.Count(name, "/") > 32 || safety.SensitiveWorkspaceFile(name) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if !workspaceBaseName(part) {
			return false
		}
	}
	return true
}

func (f workspaceFiles) snapshotBytes(root *os.Root, name string, limit int) ([]byte, error) {
	if !contractPath(name) || !f.allowedPath(name, deep.OpRead) {
		return nil, errors.New("use a readable workspace file")
	}
	dir := root
	for {
		part, rest, ok := strings.Cut(name, "/")
		if !ok {
			return f.readRegular(dir, name, limit)
		}
		info, err := dir.Lstat(part)
		if err != nil || !info.IsDir() {
			return nil, errors.New("expected a regular directory without symlinks")
		}
		dir, err = dir.OpenRoot(part)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		if current, err := dir.Stat("."); err != nil || !os.SameFile(info, current) {
			return nil, errors.New("directory changed while opening")
		}
		name = rest
	}
}

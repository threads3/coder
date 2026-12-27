package gitproject

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Capture contains both the original commit and the exact tree sent to
// the agent. Index changes are reviewed as their final working copy. The
// index itself never moves and untracked files require individual opt-in.
type Capture struct {
	Checkout  Checkout
	Base      Tree
	BaseTree  string // Optional synchronized working tree relative to the local HEAD.
	Files     Tree
	Untracked []string
	Omitted   int
	Index     string
}

func index(ctx context.Context, dir string) ([]string, string, error) {
	raw, err := git(ctx, dir, "ls-files", "-t", "--stage", "-z")
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256([]byte(raw))
	var tracked []string
	for row := range strings.SplitSeq(raw, "\x00") {
		if row == "" {
			continue
		}
		meta, name, ok := strings.Cut(row, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || fields[0] != "H" || fields[3] != "0" ||
			(fields[1] != "100644" && fields[1] != "100755") || !validName(name) {
			return nil, "", ErrPath
		}
		tracked = append(tracked, name)
		if len(tracked) > MaxFiles {
			return nil, "", ErrLimit
		}
	}
	return tracked, hex.EncodeToString(sum[:]), nil
}

func readRegular(root *os.Root, name string) (*File, error) {
	local := filepath.FromSlash(name)
	for dir := filepath.Dir(local); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if os.IsNotExist(err) {
			continue // Still inspect higher ancestors for links.
		}
		if err != nil || !info.IsDir() {
			return nil, ErrPath
		}
	}
	info, err := root.Lstat(local)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrPath
	}
	if info.Size() > MaxFile {
		return nil, ErrLimit
	}
	in, err := root.Open(local)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, ErrChanged
	}
	data, err := io.ReadAll(io.LimitReader(in, MaxFile+1))
	end, statErr := in.Stat()
	if err != nil || statErr != nil || int64(len(data)) != info.Size() || !info.ModTime().Equal(end.ModTime()) || info.Mode() != end.Mode() {
		return nil, ErrChanged
	}
	return &File{Data: data, Executable: info.Mode()&0100 != 0}, nil
}

// Consult the user's configured excludes file without importing their Git
// hooks, filters or external helpers into the commands that touch files.
func ignoreCommand(ctx context.Context, root string, args ...string) (*exec.Cmd, error) {
	cfg := command(ctx, root, "config", "--path", "--get", "core.excludesFile")
	cfg.Env = slices.DeleteFunc(cfg.Env, func(s string) bool {
		return strings.HasPrefix(s, "GIT_CONFIG_GLOBAL=") || strings.HasPrefix(s, "GIT_CONFIG_NOSYSTEM=")
	})
	value, err := run(cfg, 4096)
	var exit *exec.ExitError
	if err == nil {
		args = append([]string{"-c", "core.excludesFile=" + strings.TrimSuffix(string(value), "\n")}, args...)
	} else if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return nil, ErrPath
	}
	return command(ctx, root, args...), nil
}

func untrackedFiles(ctx context.Context, root string) (string, error) {
	cmd, err := ignoreCommand(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	data, err := run(cmd, listLimit)
	return string(data), err
}

// Working reads neither ignored untracked files nor the contents of an
// unselected file. Re-check the index and checkout identity around the scan.
func Working(ctx context.Context, co Checkout, extra []string, allow Allow) (Capture, error) {
	return working(ctx, co, extra, nil, allow)
}

// Continuing reads the current tracked checkout plus only untracked paths
// already reviewed on this handoff. A deleted extra stays absent. New,
// unrelated untracked files are not automatically copied into a task.
func Continuing(ctx context.Context, co Checkout, reviewed map[string]bool, allow Allow) (Capture, error) {
	return working(ctx, co, nil, reviewed, allow)
}

func working(ctx context.Context, co Checkout, extra []string, reviewed map[string]bool, allow Allow) (Capture, error) {
	var result Capture
	result.Checkout = co
	tracked, idx, err := index(ctx, co.Root)
	if err != nil {
		return result, err
	}
	result.Index = idx
	base, hidden, err := ReadTree(ctx, co.Root, co.Head, allow)
	if err != nil {
		return result, err
	}
	result.Base = base
	result.Omitted = hidden
	result.Files = Tree{}
	root, err := os.OpenRoot(co.Root)
	if err != nil {
		return result, err
	}
	defer root.Close()
	untracked, err := untrackedFiles(ctx, co.Root)
	if err != nil {
		return result, err
	}
	selected := map[string]bool{}
	for _, name := range extra {
		selected[name] = true
	}
	if len(extra) != len(selected) {
		return result, ErrPath
	}
	trackedCount := len(tracked)
	for name := range strings.SplitSeq(untracked, "\x00") {
		if name == "" {
			continue
		}
		if !validName(name) || !allowed(name, allow) {
			result.Omitted++
			continue
		}
		info, err := root.Lstat(filepath.FromSlash(name))
		if err != nil || !info.Mode().IsRegular() || info.Size() > MaxFile {
			result.Omitted++
			continue
		}
		result.Untracked = append(result.Untracked, name)
		if len(result.Untracked) > MaxFiles {
			return result, ErrLimit
		}
		if selected[name] || reviewed[name] {
			tracked = append(tracked, name)
			delete(selected, name)
		}
	}
	if len(selected) > 0 {
		return result, ErrChanged
	}
	size := 0
	for i, name := range tracked {
		if !allowed(name, allow) {
			continue
		}
		f, err := readRegular(root, name)
		if err != nil {
			return result, err
		}
		if f == nil {
			// A tracked deletion is a valid part of the reviewed snapshot,
			// even if this file was previously changed on the other host.
			// An extra that disappeared during the scan needs a new preview.
			if i >= trackedCount {
				return result, ErrChanged
			}
			continue
		}
		size += len(f.Data)
		if size > MaxBytes {
			return result, ErrLimit
		}
		result.Files[name] = f
	}
	if err = result.Files.Validate(); err != nil {
		return result, err
	}
	again, err := Inspect(ctx, co.Root)
	if err != nil || again != co {
		return result, ErrChanged
	}
	_, after, err := index(ctx, co.Root)
	if err != nil || idx != after {
		return result, ErrChanged
	}
	return result, nil
}

// For a saved task, return to the original checkout. Its own uncommitted
// files are not part of the task. The original task changes join the remote
// edits in the final three-way review against the last synchronized tree
// or, before any handoff, the task's creation commit.
func Saved(ctx context.Context, co Checkout, dir, base, tree, ref string, allow Allow) (Capture, error) {
	var r Capture
	if !validOID(base) {
		return r, ErrRepo
	}
	if err := command(ctx, co.Root, "merge-base", "--is-ancestor", base, co.Head).Run(); err != nil {
		return r, ErrChanged
	}
	r.Checkout = co
	var err error
	if tree != "" {
		if !validOID(tree) {
			return r, ErrChanged
		}
		r.BaseTree = tree
		base = tree
	}
	r.Base, _, err = ReadTree(ctx, dir, base, allow)
	if err != nil {
		return r, err
	}
	r.Files, r.Omitted, err = ReadTree(ctx, dir, ref, allow)
	return r, err
}

// CheckFiles prevents a dirty or unsaved task checkout from being passed
// off as a saved turn. Ignored files and policy-denied bytes stay out.
func CheckFiles(ctx context.Context, dir string, saved Tree, allow Allow) error {
	co, err := Inspect(ctx, dir)
	if err != nil {
		return err
	}
	names, err := untrackedFiles(ctx, dir)
	if err != nil {
		return err
	}
	var extra []string
	for n := range strings.SplitSeq(names, "\x00") {
		if n != "" && allowed(n, allow) {
			extra = append(extra, n)
		}
	}
	live, err := Working(ctx, co, extra, allow)
	if err != nil {
		return err
	}
	if live.Files.Digest() != saved.Digest() {
		return ErrChanged
	}
	return nil
}

func ignored(ctx context.Context, root string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	cmd, err := ignoreCommand(ctx, root, "check-ignore", "-z", "--stdin")
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(strings.Join(names, "\x00") + "\x00")
	out, err := run(cmd, listLimit)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
		return nil
	}
	return ErrPath
}

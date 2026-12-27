package gitproject

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type Entry struct {
	Path       string `json:"path"`
	Status     string `json:"status"`
	Size       int    `json:"size"`
	Executable bool   `json:"executable,omitempty"`
	Binary     bool   `json:"binary,omitempty"`
	Merged     bool   `json:"merged,omitempty"`
	Conflict   bool   `json:"conflict,omitempty"`
	Replace    bool   `json:"replace,omitempty"`
}

func Describe(name string, old, f *File) Entry {
	e := Entry{Path: name, Binary: binaryFile(old) || binaryFile(f)}
	if f != nil {
		e.Size = len(f.Data)
		e.Executable = f.Executable
	}
	switch {
	case old.Equal(f):
		e.Status = "unchanged"
	case old == nil:
		e.Status = "added"
	case f == nil:
		e.Status = "deleted"
	default:
		e.Status = "modified"
	}
	return e
}

func binaryFile(f *File) bool {
	return f != nil && (bytes.IndexByte(f.Data, 0) >= 0 || !utf8.Valid(f.Data))
}

// Plan contains the exact local preimage, including absence. A patch is
// generated here from verified bytes, never accepted from the other device.
type Plan struct {
	Checkout      Checkout
	Index         string
	Before, After Tree
	Entries       []Entry
	Conflicts     int
	Kept          []string
	Patch         []byte
	Preview       string
	Truncated     bool
}

func combine(ctx context.Context, tmp string, base, local, remote *File) (*File, error) {
	switch {
	case base.Equal(local), local.Equal(remote):
		return remote, nil
	case remote.Equal(base):
		return local, nil
	case base == nil || local == nil || remote == nil:
		return nil, ErrConflict
	}
	mode := remote.Executable
	if remote.Executable == base.Executable {
		mode = local.Executable
	}
	switch {
	case bytes.Equal(base.Data, local.Data), bytes.Equal(local.Data, remote.Data):
		return &File{remote.Data, mode}, nil
	case bytes.Equal(base.Data, remote.Data):
		return &File{local.Data, mode}, nil
	case binaryFile(base) || binaryFile(local) || binaryFile(remote):
		return nil, ErrConflict
	}
	for name, f := range map[string]*File{"current": local, "base": base, "remote": remote} {
		if err := os.WriteFile(filepath.Join(tmp, name), f.Data, 0600); err != nil {
			return nil, err
		}
	}
	data, err := run(command(ctx, tmp, "merge-file", "-p", "--", "current", "base", "remote"), MaxFile)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() <= 127 {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return &File{data, mode}, nil
}

// Current only accepts the original checkout, on its reviewed branch.
func Current(ctx context.Context, original Checkout) (Checkout, error) {
	co, err := Inspect(ctx, original.Root)
	if err != nil || co.GitDir != original.GitDir || co.Branch != original.Branch ||
		(co.Head != original.Head && (co.Branch == "HEAD" || command(ctx, co.Root, "merge-base", "--is-ancestor", original.Head, co.Head).Run() != nil)) {
		return Checkout{}, ErrChanged
	}
	return co, nil
}

// Review compares the returned work with its starting point, then rebases
// only those changes onto today's local files. Unrelated local paths are
// never staged, materialized or restored. A conflict blocks the whole apply.
func Review(ctx context.Context, original Checkout, base, remote Tree, allow Allow) (Plan, error) {
	var p Plan
	co, err := Current(ctx, original)
	if err != nil {
		return p, err
	}
	if err = base.Validate(); err != nil {
		return p, err
	}
	if err = remote.Validate(); err != nil {
		return p, err
	}
	p.Checkout = co
	_, p.Index, err = index(ctx, co.Root)
	if err != nil {
		return p, err
	}
	root, err := os.OpenRoot(co.Root)
	if err != nil {
		return p, err
	}
	defer root.Close()
	tmp, err := os.MkdirTemp("", "coder-git-review-")
	if err != nil {
		return p, err
	}
	defer os.RemoveAll(tmp)
	delta := Diff(base, remote)
	names := delta.Names()
	if err = ignored(ctx, co.Root, names); err != nil {
		return p, err
	}
	p.Before, p.After = Tree{}, Tree{}
	localSize := 0
	for _, name := range names {
		if !allowed(name, allow) {
			return p, ErrPath
		}
		local, err := readRegular(root, name)
		if err != nil {
			return p, err
		}
		if local.Equal(remote[name]) {
			continue
		}
		if local != nil {
			localSize += len(local.Data)
		}
		if localSize > MaxBytes {
			return p, ErrLimit
		}
		combined, err := combine(ctx, tmp, base[name], local, remote[name])
		conflict := errors.Is(err, ErrConflict)
		if err != nil && !conflict {
			return p, err
		}
		if conflict {
			p.Conflicts++
			combined = remote[name]
		}
		if local.Equal(combined) {
			continue
		}
		p.Before[name], p.After[name] = local, combined
		e := Describe(name, local, combined)
		e.Conflict = conflict
		e.Merged = !conflict && !base[name].Equal(local)
		p.Entries = append(p.Entries, e)
	}
	if p.After.Size() > MaxBytes {
		return p, ErrLimit
	}
	if len(p.Entries) == 0 {
		return p, nil
	}
	// The preview compares the actual local and proposed versions. When
	// unresolved, only the original incoming patch is safe to download.
	p.Patch, p.Preview, p.Truncated, err = patch(ctx, p.Before, p.After)
	if err == nil && p.Conflicts != 0 {
		before := Tree{}
		for name := range delta {
			before[name] = base[name]
		}
		p.Patch, _, _, err = patch(ctx, before, delta)
	}
	return p, err
}

// Resolve accepts one explicit whole-file decision per conflict. It cannot
// introduce a new path or substitute bytes supplied by the browser. Keep the
// initial plan immutable so that its proof still covers both alternatives.
func (p Plan) Resolve(ctx context.Context, choices map[string]string) (Plan, error) {
	if p.Conflicts == 0 || len(choices) != p.Conflicts {
		return Plan{}, ErrConflict
	}
	next := Plan{Checkout: p.Checkout, Index: p.Index, Before: Tree{}, After: Tree{}}
	for _, e := range p.Entries {
		if e.Conflict {
			switch choices[e.Path] {
			case "local":
				next.Kept = append(next.Kept, e.Path)
				continue
			case "cloud":
				e.Conflict, e.Replace = false, true
			default:
				return Plan{}, ErrConflict
			}
		}
		next.Before[e.Path], next.After[e.Path] = p.Before[e.Path], p.After[e.Path]
		next.Entries = append(next.Entries, e)
	}
	if len(next.Entries) == 0 {
		return next, nil
	}
	var err error
	next.Patch, next.Preview, next.Truncated, err = patch(ctx, next.Before, next.After)
	return next, err
}

func patch(ctx context.Context, before, after Tree) ([]byte, string, bool, error) {
	tmp, err := os.MkdirTemp("", "coder-git-patch-")
	if err != nil {
		return nil, "", false, err
	}
	defer os.RemoveAll(tmp)
	for prefix, tree := range map[string]Tree{"a": before, "b": after} {
		dir := filepath.Join(tmp, prefix)
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, "", false, err
		}
		for name, file := range tree {
			if file == nil {
				continue
			}
			dest := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
				return nil, "", false, err
			}
			if err := writeNew(dest, file); err != nil {
				return nil, "", false, err
			}
		}
	}
	args := []string{"-c", "core.quotePath=false", "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-prefix", "--no-color"}
	diff := func(binary bool) ([]byte, error) {
		a := args
		if binary {
			a = append(a, "--binary")
		}
		cmd := command(ctx, tmp, append(a, "--", "a", "b")...)
		cmd.Env = append(cmd.Env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(tmp))
		result, err := run(cmd, MaxBytes*3)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(result) > 0 {
			return result, nil
		}
		if err == nil {
			err = ErrChanged
		}
		return nil, err
	}
	raw, err := diff(true)
	if err != nil {
		return nil, "", false, err
	}
	display, err := diff(false)
	const limit = 512 << 10
	return raw, strings.ToValidUTF8(string(display[:min(len(display), limit)]), "�"), len(display) > limit, err
}

func (p Plan) check(ctx context.Context, expected Tree) error {
	digest, err := WorkDigest(ctx, p.Checkout, p.Index, expected.Names())
	if err != nil || digest != expected.Digest() {
		return ErrChanged
	}
	return nil
}

// Apply only writes to the worktree. Neither --index nor --3way is used:
// both stage files. Do all reconciliation in the temporary directory first.
func (p Plan) Apply(ctx context.Context) error {
	if p.Conflicts > 0 {
		return ErrConflict
	}
	if len(p.Entries) == 0 || len(p.Patch) == 0 {
		return ErrChanged
	}
	if err := ignored(ctx, p.Checkout.Root, p.After.Names()); err != nil {
		return err
	}
	// Even a plain git apply can transform line endings, expand Id strings
	// or run a local smudge filter. Point it at throwaway metadata while
	// keeping the checked-out files as the only write destination.
	tmp, err := os.MkdirTemp("", "coder-git-apply-")
	if err != nil {
		return ErrChanged
	}
	defer os.RemoveAll(tmp)
	if err = initLiteral(ctx, tmp); err != nil {
		return ErrChanged
	}
	apply := func(check bool) error {
		if err := p.check(ctx, p.Before); err != nil {
			return err
		}
		args := []string{"--git-dir=" + filepath.Join(tmp, ".git"), "--work-tree=" + p.Checkout.Root, "apply", "--whitespace=nowarn", "--binary", "-p1"}
		if check {
			args = append(args, "--check")
		}
		cmd := command(ctx, p.Checkout.Root, args...)
		cmd.Stdin = bytes.NewReader(p.Patch)
		return cmd.Run()
	}
	if err := apply(true); err != nil {
		return ErrChanged
	}
	if err := apply(false); err != nil {
		return err
	}
	// ErrChanged always means we stopped before executing the write.
	if p.check(ctx, p.After) != nil {
		return errors.New("cannot verify the applied project changes")
	}
	return nil
}

// WorkDigest reconciles an interrupted merge without applying it again.
// Include absent paths in the hash so that deletes are also verified.
func WorkDigest(ctx context.Context, co Checkout, indexHash string, names []string) (string, error) {
	current, err := Inspect(ctx, co.Root)
	if err != nil || current != co {
		return "", ErrChanged
	}
	_, idx, err := index(ctx, co.Root)
	if err != nil || indexHash != idx {
		return "", ErrChanged
	}
	root, err := os.OpenRoot(co.Root)
	if err != nil {
		return "", err
	}
	defer root.Close()
	tree := Tree{}
	size := 0
	for _, n := range names {
		if !validName(n) || Protected(n) {
			return "", ErrPath
		}
		f, err := readRegular(root, n)
		if err != nil {
			return "", err
		}
		if f != nil {
			size += len(f.Data)
		}
		if size > MaxBytes {
			return "", ErrLimit
		}
		tree[n] = f
	}
	return tree.Digest(), nil
}

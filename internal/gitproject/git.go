package gitproject

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Never resolve a remote, invoke a user hook, refresh the operator's index
// or inherit Git's process-global checkout overrides. The only executable
// used here is Git itself. Blob reads bypass textconv and smudge filters.
func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false",
		"-c", "core.attributesFile=" + os.DevNull, "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0"}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "USERPROFILE", "SystemRoot", "TMPDIR", "TMP", "TEMP"} {
		if s := os.Getenv(key); s != "" {
			cmd.Env = append(cmd.Env, key+"="+s)
		}
	}
	return cmd
}

const listLimit = MaxNames + 160*MaxFiles

func run(cmd *exec.Cmd, limit int) ([]byte, error) {
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(out, int64(limit)+1))
	if len(data) > limit {
		err = ErrLimit
	}
	if err != nil {
		_ = cmd.Process.Kill()
	}
	wait := cmd.Wait()
	if err != nil {
		return nil, err
	}
	return data, wait
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	data, err := run(command(ctx, dir, args...), listLimit)
	return strings.TrimSuffix(string(data), "\n"), err
}

// Checkout identifies a single checkout, not every checkout sharing a
// repository. Only the originating service stores this record.
type Checkout struct {
	Root   string `json:"root"`
	GitDir string `json:"git_dir"`
	Head   string `json:"head"`
	Branch string `json:"branch"`
}

func validOID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

func Inspect(ctx context.Context, dir string) (Checkout, error) {
	if !filepath.IsAbs(dir) || !utf8.ValidString(dir) || strings.TrimSpace(dir) != dir || strings.ContainsAny(dir, "\n\r\x00") {
		return Checkout{}, ErrRepo
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Checkout{}, ErrRepo
	}
	top, err := git(ctx, root, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--verify", "HEAD")
	rows := strings.Split(top, "\n")
	if err != nil || len(rows) != 3 || filepath.Clean(rows[0]) != root || !filepath.IsAbs(rows[1]) || !validOID(rows[2]) {
		return Checkout{}, ErrRepo
	}
	branch, err := git(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || !utf8.ValidString(branch) {
		return Checkout{}, ErrRepo
	}
	gitDir := filepath.Clean(rows[1])
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge", "index.lock"} {
		if _, err = os.Lstat(filepath.Join(gitDir, marker)); !os.IsNotExist(err) {
			return Checkout{}, ErrChanged
		}
	}
	return Checkout{Root: root, GitDir: gitDir, Head: rows[2], Branch: branch}, nil
}

type Allow func(string) bool

func allowed(name string, allow Allow) bool {
	return !Protected(name) && (allow == nil || allow(name))
}

// CheckpointTree resolves a per-worktree checkpoint to an immutable object
// ID that can also be read from the operator's main checkout.
func CheckpointTree(ctx context.Context, dir, ref string) (string, error) {
	if !strings.HasPrefix(ref, "refs/") {
		return "", ErrChanged
	}
	oid, err := git(ctx, dir, "rev-parse", "--verify", ref+"^{tree}")
	if err != nil || !validOID(oid) {
		return "", ErrChanged
	}
	return oid, nil
}

// ReadTree accepts an object ID or an internal checkpoint ref. Never pass a
// caller-selected revision. Cap sizes before asking cat-file for blob data.
func ReadTree(ctx context.Context, dir, ref string, allow Allow) (Tree, int, error) {
	if !validOID(ref) && !strings.HasPrefix(ref, "refs/") {
		return nil, 0, ErrRepo
	}
	listing, err := git(ctx, dir, "ls-tree", "--full-tree", "-rlz", ref)
	if err != nil {
		return nil, 0, err
	}
	type entry struct {
		name, oid  string
		size       int
		executable bool
	}
	var entries []entry
	var input strings.Builder
	size, names, omitted := 0, 0, 0
	for record := range strings.SplitSeq(listing, "\x00") {
		if record == "" {
			continue
		}
		header, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 4 || !validOID(fields[2]) || !validName(name) || fields[1] != "blob" ||
			(fields[0] != "100644" && fields[0] != "100755") {
			return nil, 0, ErrPath
		}
		if !allowed(name, allow) {
			omitted++
			continue
		}
		n, err := strconv.Atoi(fields[3])
		if err != nil || n < 0 || n > MaxFile {
			return nil, 0, ErrLimit
		}
		size += n
		names += len(name)
		if size > MaxBytes || names > MaxNames || len(entries) >= MaxFiles {
			return nil, 0, ErrLimit
		}
		entries = append(entries, entry{name, fields[2], n, fields[0] == "100755"})
		input.WriteString(fields[2] + "\n")
	}
	tree := Tree{}
	if len(entries) == 0 {
		return tree, omitted, nil
	}
	cmd := command(ctx, dir, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(input.String())
	data, err := run(cmd, size+100*len(entries))
	if err != nil {
		return nil, 0, err
	}
	for _, e := range entries {
		header, body, ok := bytes.Cut(data, []byte("\n"))
		if !ok || string(header) != e.oid+" blob "+strconv.Itoa(e.size) || len(body) <= e.size || body[e.size] != '\n' {
			return nil, 0, ErrChanged
		}
		tree[e.name] = &File{Data: body[:e.size:e.size], Executable: e.executable}
		data = body[e.size+1:]
	}
	if len(data) != 0 {
		return nil, 0, ErrChanged
	}
	return tree, omitted, tree.Validate()
}

// initLiteral isolates conversion and attribute rules from either operator.
// A shared info/attributes file takes priority over .gitattributes in the tree.
func initLiteral(ctx context.Context, dir string) error {
	if _, err := git(ctx, dir, "init", "--template=", "--initial-branch=main"); err != nil {
		return err
	}
	info := filepath.Join(dir, ".git", "info")
	if err := os.MkdirAll(info, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "attributes"), []byte("* -text -crlf -ident -filter -working-tree-encoding -eol !diff !merge\n"), 0600)
}

// Seed builds a new, worker-owned repository with one synthetic commit.
// Treat the reviewed bytes literally, even for projects using EOL, encoding,
// ident or user-configured filters. Do not copy the operator's .git folder.
func Seed(ctx context.Context, dir string, tree Tree) error {
	if !filepath.IsAbs(dir) || len(tree) == 0 {
		return ErrRepo
	}
	if err := tree.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := initLiteral(ctx, dir); err != nil {
		return err
	}
	for name, file := range tree {
		dest := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := writeNew(dest, file); err != nil {
			return err
		}
	}
	if _, err := git(ctx, dir, "add", "--force", "--all", "--", "."); err != nil {
		return err
	}
	if _, err := git(ctx, dir, "-c", "user.name=coder", "-c", "user.email=coder@localhost", "commit", "-m", "Reviewed project snapshot"); err != nil {
		return err
	}
	co, err := Inspect(ctx, dir)
	if err != nil {
		return err
	}
	saved, omitted, err := ReadTree(ctx, dir, co.Head, nil)
	if err != nil || omitted != 0 || saved.Digest() != tree.Digest() {
		return ErrChanged
	}
	return nil
}

func writeNew(dest string, f *File) error {
	mode := os.FileMode(0644)
	if f.Executable {
		mode = 0755
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = out.Write(f.Data)
	return errors.Join(err, out.Close())
}

package workspace

import (
	"context"
	"errors"
	"os"
	"path"
	"strconv"
	"strings"
)

const snapshotFileLimit = 8 << 20

// SnapshotOutput holds a regular blob chosen by Git, never a caller-supplied
// object id. A later checkout or checkpoint ref update cannot change its bytes.
type SnapshotOutput struct {
	Size        int64
	dir, object string
}

func (f SnapshotOutput) Read(ctx context.Context) (string, error) {
	if f.object == "" || f.Size < 0 || f.Size > snapshotFileLimit {
		return "", os.ErrNotExist
	}
	data, err := runGit(ctx, f.dir, true, "--no-replace-objects", "cat-file", "blob", f.object)
	if err != nil || int64(len(data)) != f.Size {
		return "", os.ErrNotExist
	}
	return data, nil
}

// SnapshotOutputs intersects the task manifest with the selected saved tree.
// Files that had not changed from the base at that turn are not outputs.
// Resolve once before splitting the argument list for platform limits.
func (w Workspace) SnapshotOutputs(ctx context.Context, ref string, names []string) (string, map[string]SnapshotOutput, error) {
	if w.InPlace || !strings.HasPrefix(ref, "refs/") || !validGitObjectID(w.Base) {
		return "", nil, os.ErrNotExist
	}
	tree, err := gitOffline(ctx, w.Path, "--no-replace-objects", "rev-parse", "--verify", ref+"^{tree}")
	if err != nil || !validGitObjectID(tree) {
		return "", nil, os.ErrNotExist
	}
	outputs := make(map[string]SnapshotOutput)
	for len(names) > 0 {
		n, size := 0, 0
		for n < len(names) {
			name := names[n]
			if len(name) > 4096 || name == "" || name == "." || name == ".." || path.Clean(name) != name ||
				strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
				return "", nil, os.ErrInvalid
			}
			for part := range strings.SplitSeq(name, "/") {
				if strings.EqualFold(part, ".git") {
					return "", nil, os.ErrInvalid
				}
			}
			if size+len(name)+3 > 8192 {
				break
			}
			size += len(name) + 3
			n++
		}
		current, err := snapshotEntries(ctx, w.Path, tree, names[:n])
		if err != nil {
			return "", nil, err
		}
		base, err := snapshotEntries(ctx, w.Path, w.Base, names[:n])
		if err != nil {
			return "", nil, err
		}
		for _, name := range names[:n] {
			if file, ok := current[name]; ok && base[name].object != file.object && file.Size <= snapshotFileLimit {
				outputs[name] = file
			}
		}
		names = names[n:]
	}
	return tree, outputs, nil
}

func snapshotEntries(ctx context.Context, dir, object string, names []string) (map[string]SnapshotOutput, error) {
	args := []string{"--no-replace-objects", "--literal-pathspecs", "ls-tree", "-zl", object, "--"}
	data, err := runGit(ctx, dir, true, append(args, names...)...)
	if err != nil {
		return nil, err
	}
	result := make(map[string]SnapshotOutput)
	for line := range strings.SplitSeq(data, "\x00") {
		if line == "" {
			continue
		}
		meta, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || !validGitObjectID(fields[2]) {
			return nil, errors.New("malformed Git tree entry")
		}
		if fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			continue
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || size < 0 {
			return nil, errors.New("invalid Git blob size")
		}
		result[name] = SnapshotOutput{Size: size, dir: dir, object: fields[2]}
	}
	return result, nil
}

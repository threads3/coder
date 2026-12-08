package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func populateSubmodules(ctx context.Context, source, target string) error {
	if _, err := os.Stat(filepath.Join(target, ".gitmodules")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	config, err := gitOffline(ctx, target, "config", "--null", "--no-includes", "--file", ".gitmodules", "--list")
	if err != nil {
		return err
	}
	index, err := gitOffline(ctx, target, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	links := map[string]string{}
	for entry := range strings.SplitSeq(index, "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		if oid, ok := strings.CutPrefix(meta, "160000 "); ok {
			links[path], _, _ = strings.Cut(oid, " ")
		}
	}
	for entry := range strings.SplitSeq(config, "\x00") {
		key, path, _ := strings.Cut(entry, "\n")
		oid, linked := links[path]
		if !strings.HasPrefix(key, "submodule.") || !strings.HasSuffix(key, ".path") || !linked {
			continue
		}
		localPath, err := filepath.Localize(path)
		if err != nil {
			return fmt.Errorf("invalid submodule path %q: %w", path, err)
		}
		src, dst := filepath.Join(source, localPath), filepath.Join(target, localPath)
		if _, err := os.Lstat(filepath.Join(src, ".git")); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		gitdir, err := gitOffline(ctx, src, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return err
		}
		if _, err := gitOffline(ctx, target, "clone", "--origin", "origin", "--no-checkout", "--no-hardlinks", "--no-recurse-submodules", "--", gitdir, dst); err != nil {
			return fmt.Errorf("populate submodule %q from the source checkout: %w", path, err)
		}
		if _, err := gitOffline(ctx, dst, "remote", "remove", "origin"); err != nil {
			return fmt.Errorf("remove local clone remote for submodule %q: %w", path, err)
		}
		if _, err := gitOffline(ctx, dst, "checkout", "--detach", "--no-recurse-submodules", oid, "--"); err != nil {
			return fmt.Errorf("check out recorded commit for submodule %q: %w", path, err)
		}
		if err := populateSubmodules(ctx, src, dst); err != nil {
			return err
		}
	}
	return nil
}

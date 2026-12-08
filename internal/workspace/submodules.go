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
	config, err := git(ctx, target, "config", "--null", "--no-includes", "--file", ".gitmodules", "--list")
	if err != nil {
		return err
	}
	index, err := git(ctx, target, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	links := map[string]bool{}
	for entry := range strings.SplitSeq(index, "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		if strings.HasPrefix(meta, "160000 ") {
			links[path] = true
		}
	}
	for entry := range strings.SplitSeq(config, "\x00") {
		key, path, _ := strings.Cut(entry, "\n")
		if !strings.HasPrefix(key, "submodule.") || !strings.HasSuffix(key, ".path") || !links[path] {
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
		gitdir, err := git(ctx, src, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return err
		}
		url := strings.TrimSuffix(key, ".path") + ".url=" + gitdir
		if _, err := git(ctx, target, "-c", "submodule.recurse=false", "-c", url,
			"submodule", "update", "--init", "--no-fetch", "--checkout", "--", path); err != nil {
			return fmt.Errorf("populate submodule %q from the source checkout: %w", path, err)
		}
		if err := populateSubmodules(ctx, src, dst); err != nil {
			return err
		}
	}
	return nil
}

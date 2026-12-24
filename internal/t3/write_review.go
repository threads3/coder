package t3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/threads3/coder/internal/safety"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/tool"
	"github.com/threads3/threads3/tools/coding"
)

const reviewLimit = 512 << 10

// WriteCondition binds both sides of a review to the actual workspace path.
// Only these fingerprints are added to the answer. The old document is never
// copied into the durable thread, tool result or next model request.
type WriteCondition struct {
	Path   string `json:"path"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type WriteReview struct {
	Condition    WriteCondition `json:"condition"`
	Original     string         `json:"original"`
	Proposed     string         `json:"proposed"`
	Replacements int            `json:"replacements,omitempty"`
}

var (
	errReviewPath      = errors.New("choose a regular file inside this task workspace")
	errReviewPolicy    = errors.New("automatic preview is disabled for this file")
	errReviewSize      = errors.New("review requires UTF-8 text up to 512 KiB on each side")
	errReviewArgs      = errors.New("check the file path and proposed text")
	errReviewMissing   = errors.New("the text to replace was not found")
	errReviewAmbiguous = errors.New("the text matches more than once")
)

func reviewTarget(workdir, name string, policy json.RawMessage) (string, error) {
	if !filepath.IsAbs(workdir) || name == "" || strings.TrimSpace(name) != name ||
		strings.ContainsAny(name, "\\\x00\r\n") || !utf8.ValidString(name) {
		return "", errReviewPath
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." || strings.EqualFold(part, ".git") {
			return "", errReviewPath
		}
	}
	rel := filepath.FromSlash(name)
	if filepath.IsAbs(rel) {
		var err error
		rel, err = filepath.Rel(workdir, rel)
		if err != nil {
			return "", errReviewPath
		}
	}
	rel = filepath.Clean(rel)
	if !filepath.IsLocal(rel) || rel == "." || strings.Contains(rel, ":") || strings.HasSuffix(name, "/") {
		return "", errReviewPath
	}
	if safety.SensitiveWorkspaceFile(rel) {
		return "", errReviewPolicy
	}
	p, err := loadSafetyPolicy(policy)
	if err != nil {
		return "", errReviewPolicy
	}
	rules, err := userFilePermissions(workdir, p)
	full := filepath.ToSlash(filepath.Join(workdir, rel))
	if err != nil || firstPermissionVerdict(rules, deep.OpRead, full) == permissionAskOrDeny {
		return "", errReviewPolicy
	}
	return filepath.ToSlash(rel), nil
}

// A missing file and an empty file are different conditions. Never follow
// links or treat a permissions error as evidence of absence.
func reviewBytes(workdir, rel string) ([]byte, bool, error) {
	root, err := os.OpenRoot(workdir)
	if err != nil {
		return nil, false, errReviewPath
	}
	defer root.Close()
	name := ""
	for part := range strings.SplitSeq(rel, "/") {
		name = filepath.Join(name, part)
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, false, errReviewPath
		}
		if filepath.ToSlash(name) != rel {
			if !info.IsDir() {
				return nil, false, errReviewPath
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return nil, false, errReviewPath
		}
		if info.Size() > reviewLimit {
			return nil, false, errReviewSize
		}
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, false, errReviewPath
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, errReviewPath
	}
	b, err := io.ReadAll(io.LimitReader(f, reviewLimit+1))
	if err != nil {
		return nil, false, errReviewPath
	}
	if len(b) > reviewLimit || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, false, errReviewSize
	}
	return b, true, nil
}

func reviewDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// PreviewWrite is shared by the operator endpoint and the execution check.
// Use the same edit implementation as the framework's coding dialect.
func PreviewWrite(workdir string, policy json.RawMessage, name string, raw json.RawMessage) (WriteReview, error) {
	var in struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
		Old     *string `json:"old_string"`
		New     *string `json:"new_string"`
		All     bool    `json:"replace_all"`
	}
	if (name != deep.ToolWriteFile && name != deep.ToolEditFile) || json.Unmarshal(raw, &in) != nil {
		return WriteReview{}, errReviewArgs
	}
	path, err := reviewTarget(workdir, in.Path, policy)
	if err != nil {
		return WriteReview{}, err
	}
	before, exists, err := reviewBytes(workdir, path)
	if err != nil {
		return WriteReview{}, err
	}
	review := WriteReview{Condition: WriteCondition{Path: path, Before: "absent"}, Original: string(before)}
	if exists {
		review.Condition.Before = reviewDigest(before)
	}
	var after []byte
	switch name {
	case deep.ToolWriteFile:
		if in.Content == nil {
			return WriteReview{}, errReviewArgs
		}
		after = []byte(*in.Content)
	case deep.ToolEditFile:
		if in.Old == nil || *in.Old == "" || in.New == nil {
			return WriteReview{}, errReviewArgs
		}
		n := bytes.Count(before, []byte(*in.Old))
		if n == 0 {
			return WriteReview{}, errReviewMissing
		}
		if n > 1 && !in.All {
			return WriteReview{}, errReviewAmbiguous
		}
		// Reject expansion before allocating the output of ReplaceAll.
		if int64(len(before))+int64(n)*int64(len(*in.New)-len(*in.Old)) > reviewLimit {
			return WriteReview{}, errReviewSize
		}
		var failure *tool.Result
		after, review.Replacements, failure = coding.ApplyEdit(before, path, *in.Old, *in.New, in.All)
		if failure != nil {
			return WriteReview{}, errReviewArgs
		}
	}
	if len(after) > reviewLimit || bytes.IndexByte(after, 0) >= 0 {
		return WriteReview{}, errReviewSize
	}
	review.Condition.After = reviewDigest(after)
	review.Proposed = string(after)
	return review, nil
}

// Check the approved state inside the tool attempt, including after queueing.
// This detects stale reviews. It cannot lock out an unrelated writer racing
// the filesystem operation that follows.
func writeApprovalChecks(policy json.RawMessage) map[string]deep.ApprovalCheck {
	check := func(name string) deep.ApprovalCheck {
		return func(_ context.Context, call tool.Call, raw json.RawMessage) error {
			var expected WriteCondition
			if json.Unmarshal(raw, &expected) != nil || expected.Path == "" || expected.Before == "" || expected.After == "" {
				return errors.New("invalid write review")
			}
			current, err := PreviewWrite(call.Workdir, policy, name, call.Input)
			if err != nil || current.Condition != expected {
				return errors.New("file or proposed change no longer matches the review. No write was made. Read the current file and ask for a new review")
			}
			return nil
		}
	}
	return map[string]deep.ApprovalCheck{
		deep.ToolWriteFile: check(deep.ToolWriteFile),
		deep.ToolEditFile:  check(deep.ToolEditFile),
	}
}

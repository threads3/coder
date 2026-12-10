// Package safety defines coder's user-configurable coding safety policy.
//
// The package intentionally contains only the serializable schema and its
// validation. Conversion to threads3 policy rules and filesystem permissions
// lives in internal/t3 so the rest of the product does not depend on the
// framework's experimental coding-agent packages.
package safety

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Version is the only policy schema version currently understood. Keeping an
// explicit version in the durable task snapshot lets future versions reject or
// migrate old semantics deliberately instead of silently changing the safety
// posture of a resumed task.
const Version = 1

// Policy is the complete user-configurable portion of coder's safety policy.
// Rules from multiple files concatenate in file order. Tool rules use the
// framework's deny > ask > allow precedence. File rules are ordered: the first
// matching rule decides, and coder's built-in sensitive-file rules are appended
// after all user rules. A user rule can therefore explicitly override a
// built-in prompt for a path it trusts.
type Policy struct {
	SchemaVersion int        `json:"version,omitempty"`
	ToolRules     []ToolRule `json:"tool_rules,omitempty"`
	FileRules     []FileRule `json:"file_rules,omitempty"`
}

// ToolRule is one tool/policy-class decision. Tool accepts the same glob
// syntax as threads3 policy rules, including classified forms such as
// "bash:git_discard". Commands are meaningful only for allow rules because
// the framework uses them as conservative command-prefix allowances.
type ToolRule struct {
	Tool     string   `json:"tool"`
	Decision string   `json:"decision"`
	Commands []string `json:"commands,omitempty"`
}

// FileRule is one workspace-relative filesystem permission rule. Paths use
// slash-separated globs; "**" spans directories. Rules are matched in order by
// the framework's filesystem middleware.
type FileRule struct {
	Decision   string   `json:"decision"`
	Operations []string `json:"operations"`
	Paths      []string `json:"paths"`
}

// Empty reports whether the policy contains no user-configured rules. Empty
// policies are omitted from workspace.json rather than serialized as noise.
func (p Policy) Empty() bool { return len(p.ToolRules) == 0 && len(p.FileRules) == 0 }

// Parse decodes and validates one serialized policy. Unknown fields are
// rejected because a typo in a security policy must never be ignored.
func Parse(raw json.RawMessage) (Policy, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Policy{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return Policy{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Policy{}, errors.New("policy contains trailing JSON data")
	}
	return p, p.Validate()
}

// Validate rejects malformed or meaningless rules before they are persisted in
// a task. Validation is deliberately strict: policy files are security
// configuration, and silently accepting an ineffective rule is worse than
// failing startup with a useful error.
func (p Policy) Validate() error {
	if p.SchemaVersion != 0 && p.SchemaVersion != Version {
		return fmt.Errorf("unsupported policy version %d", p.SchemaVersion)
	}
	for i, r := range p.ToolRules {
		where := fmt.Sprintf("tool_rules[%d]", i)
		if strings.TrimSpace(r.Tool) == "" {
			return fmt.Errorf("%s: tool is required", where)
		}
		if err := validDecision(r.Decision); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if len(r.Commands) != 0 && r.Decision != "allow" {
			return fmt.Errorf("%s: commands are only valid with decision allow", where)
		}
		for j, command := range r.Commands {
			if strings.TrimSpace(command) == "" {
				return fmt.Errorf("%s.commands[%d]: command is empty", where, j)
			}
		}
	}
	for i, r := range p.FileRules {
		where := fmt.Sprintf("file_rules[%d]", i)
		if err := validDecision(r.Decision); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if len(r.Operations) == 0 {
			return fmt.Errorf("%s: at least one operation is required", where)
		}
		seenOps := map[string]bool{}
		for j, op := range r.Operations {
			if op != "read" && op != "write" {
				return fmt.Errorf("%s.operations[%d]: unsupported operation %q (want read or write)", where, j, op)
			}
			if seenOps[op] {
				return fmt.Errorf("%s.operations[%d]: duplicate operation %q", where, j, op)
			}
			seenOps[op] = true
		}
		if len(r.Paths) == 0 {
			return fmt.Errorf("%s: at least one path is required", where)
		}
		for j, pth := range r.Paths {
			if err := validWorkspacePath(pth); err != nil {
				return fmt.Errorf("%s.paths[%d]: %w", where, j, err)
			}
		}
	}
	return nil
}

func validDecision(decision string) error {
	switch decision {
	case "allow", "ask", "deny":
		return nil
	default:
		return fmt.Errorf("unsupported decision %q (want allow, ask or deny)", decision)
	}
}

// validWorkspacePath keeps policy paths inside the task workspace. Absolute
// host paths are rejected rather than normalized because a task policy must be
// portable across the fresh worktrees used for evaluation and resume.
func validWorkspacePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return errors.New("path is empty")
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return fmt.Errorf("path %q must be relative to the workspace", p)
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if part == ".." {
			return fmt.Errorf("path %q must not contain parent directory segments", p)
		}
	}
	return nil
}

// LoadFile reads one JSON policy file.
func LoadFile(path string) (Policy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, err
	}
	p, err := Parse(raw)
	if err != nil {
		return Policy{}, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Merge appends rule lists in order. The version is carried only when every
// input is valid; the merged snapshot is always written with the current
// schema version by Snapshot.
func Merge(policies ...Policy) Policy {
	var out Policy
	for _, p := range policies {
		out.ToolRules = append(out.ToolRules, p.ToolRules...)
		out.FileRules = append(out.FileRules, p.FileRules...)
	}
	return out
}

// Snapshot returns the canonical durable form stored in workspace.json. The
// version is explicit there so a future coder binary knows which semantics the
// original launch approved.
func Snapshot(p Policy) (json.RawMessage, error) {
	if p.Empty() {
		return nil, nil
	}
	p.SchemaVersion = Version
	return json.Marshal(p)
}

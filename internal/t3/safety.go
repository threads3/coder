package t3

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/threads3/coder/internal/safety"
	"github.com/threads3/threads3/backend"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/tools/coding"
	"github.com/threads3/threads3/x/code"
)

// loadSafetyPolicy parses the exact policy snapshot carried by a task. The
// snapshot is intentionally not a path: resume must reproduce the launch-time
// rules even when the user later edits their default policy file.
func loadSafetyPolicy(raw json.RawMessage) (safety.Policy, error) {
	p, err := safety.Parse(raw)
	if err != nil {
		return safety.Policy{}, fmt.Errorf("task safety policy: %w", err)
	}
	return p, nil
}

// AutomaticFileRead compiles the stored file policy once for a list of
// workspace-relative paths. Callers still enforce their own path, symlink
// and size limits before exposing a file to the operator.
func AutomaticFileRead(workdir string, raw json.RawMessage) func(string) bool {
	return automaticFileAccess(workdir, raw, false)
}

// ProjectFileAccess checks the local policy before a project review reads or
// proposes writing paths, including paths newly introduced by another host.
func ProjectFileAccess(workdir string, raw json.RawMessage) func(string) bool {
	return automaticFileAccess(workdir, raw, true)
}

func automaticFileAccess(workdir string, raw json.RawMessage, write bool) func(string) bool {
	p, err := loadSafetyPolicy(raw)
	if err != nil {
		return func(string) bool { return false }
	}
	rules, err := userFilePermissions(workdir, p)
	return func(rel string) bool {
		if err != nil || !filepath.IsLocal(rel) || safety.SensitiveWorkspaceFile(rel) {
			return false
		}
		full := filepath.ToSlash(filepath.Join(workdir, rel))
		return firstPermissionVerdict(rules, deep.OpRead, full) != permissionAskOrDeny && (!write || firstPermissionVerdict(rules, deep.OpWrite, full) != permissionAskOrDeny)
	}
}

// toolPolicyRules converts product JSON rules to the framework's policy rule
// form. Validation normally happens when the file is loaded, but conversion is
// still total so a hand-edited durable task record fails explicitly rather than
// silently dropping a safety rule.
func toolPolicyRules(p safety.Policy) ([]policy.Rule, error) {
	out := make([]policy.Rule, 0, len(p.ToolRules))
	for i, r := range p.ToolRules {
		rule := policy.Rule{Tool: r.Tool, Command: append([]string(nil), r.Commands...)}
		switch r.Decision {
		case "allow":
			rule.Decision = policy.DecisionAllow
		case "ask":
			rule.Decision = policy.DecisionAsk
		case "deny":
			rule.Decision = policy.DecisionDeny
		default:
			return nil, fmt.Errorf("tool_rules[%d]: unsupported decision %q", i, r.Decision)
		}
		out = append(out, rule)
	}
	return out, nil
}

// escapeGlobLiteral quotes the glob metacharacters in one literal path. User
// policy paths are intentional globs, but the workspace root is not: a checkout
// named "repo[x]" or "a*b" must not change the meaning of every security rule
// constructed under it. The framework's matcher is slash-path based, so this
// escaping is portable across supported operating systems.
func escapeGlobLiteral(literal string) string {
	var out strings.Builder
	for _, r := range literal {
		switch r {
		case '\\', '*', '?', '[':
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

// workspacePermissionPattern maps a workspace-relative policy glob onto the
// absolute virtual path used by deep's workspace backend. The model-facing
// coding dialect hides this distinction, but permission evaluation happens on
// backend paths after relative input has been joined to the workdir.
func workspacePermissionPattern(workdir, rel string) string {
	root := strings.TrimSuffix(escapeGlobLiteral(filepath.ToSlash(filepath.Clean(workdir))), "/")
	rel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel))), "./")
	return root + "/" + rel
}

// userFilePermissions converts only the caller-configured file rules. Keeping
// this layer separate lets the shell sandbox compile user rules without turning
// coder's broad built-in sensitive-file prompt into an unconditional shell
// denial that an explicit user allow could never override.
func userFilePermissions(workdir string, p safety.Policy) ([]deep.Permission, error) {
	out := make([]deep.Permission, 0, len(p.FileRules))
	for i, r := range p.FileRules {
		perm := deep.Permission{}
		switch r.Decision {
		case "allow":
		case "ask":
			perm.Ask = true
		case "deny":
			perm.Deny = true
		default:
			return nil, fmt.Errorf("file_rules[%d]: unsupported decision %q", i, r.Decision)
		}
		for _, op := range r.Operations {
			switch op {
			case "read":
				perm.Operations = append(perm.Operations, deep.OpRead)
			case "write":
				perm.Operations = append(perm.Operations, deep.OpWrite)
			default:
				return nil, fmt.Errorf("file_rules[%d]: unsupported operation %q", i, op)
			}
		}
		for _, path := range r.Paths {
			perm.Paths = append(perm.Paths, workspacePermissionPattern(workdir, path))
		}
		out = append(out, perm)
	}
	return out, nil
}

// caseInsensitiveGlob rewrites the literal ASCII letters in a glob segment as
// character classes. Sensitive-file protection is convention-based rather than
// a user-authored include pattern, so `.ENV` and `.env` should receive the same
// treatment on case-sensitive filesystems. Glob metacharacters are preserved.
func caseInsensitiveGlob(pattern string) string {
	var out strings.Builder
	for _, r := range pattern {
		if r >= 'a' && r <= 'z' {
			out.WriteByte('[')
			out.WriteRune(r)
			out.WriteByte(byte(r - 'a' + 'A'))
			out.WriteByte(']')
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// builtinSensitiveFilePermissions asks before exposing common credential files
// through file tools. The broad rules use recursive globs so they apply both at
// the repository root and in nested project directories. Example/template env
// files are explicitly allowed first because they are intended to be committed
// documentation rather than secret material.
func builtinSensitiveFilePermissions(workdir string) []deep.Permission {
	pattern := func(rel string) string { return workspacePermissionPattern(workdir, caseInsensitiveGlob(rel)) }
	examples := []string{
		pattern(".env.example"), pattern("**/.env.example"),
		pattern(".env.sample"), pattern("**/.env.sample"),
		pattern(".env.template"), pattern("**/.env.template"),
	}
	sensitive := []string{
		pattern(".env"), pattern("**/.env"),
		pattern(".env.*"), pattern("**/.env.*"),
		pattern("*.pem"), pattern("**/*.pem"),
		pattern("*.key"), pattern("**/*.key"),
		pattern("*.p12"), pattern("**/*.p12"),
		pattern("*.pfx"), pattern("**/*.pfx"),
		pattern("id_rsa"), pattern("**/id_rsa"),
		pattern("id_dsa"), pattern("**/id_dsa"),
		pattern("id_ecdsa"), pattern("**/id_ecdsa"),
		pattern("id_ed25519"), pattern("**/id_ed25519"),
		pattern(".netrc"), pattern("**/.netrc"),
		pattern(".npmrc"), pattern("**/.npmrc"),
		pattern(".pypirc"), pattern("**/.pypirc"),
		pattern(".git-credentials"), pattern("**/.git-credentials"),
		pattern(".aws/credentials"), pattern("**/.aws/credentials"),
		pattern(".kube/config"), pattern("**/.kube/config"),
		pattern(".docker/config.json"), pattern("**/.docker/config.json"),
	}
	return []deep.Permission{
		deep.Allow(deep.ReadWrite, examples...),
		deep.AskFor(deep.ReadWrite, sensitive...),
	}
}

type sensitiveScan struct {
	files       []string
	blockedDirs []string
}

// sensitiveWorkspaceFiles scans the checkout for existing files whose names
// match coder's built-in credential heuristics. Shell commands cannot pause for
// filesystem approval, so existing matches are hidden from the OS sandbox
// instead. Dependency and VCS directories are skipped for the same reason the
// search tools skip them: they are not project-authored configuration and make
// the scan proportional to dependency size rather than repository size.
//
// A directory that cannot be listed is reported separately rather than merely
// skipped. Unix execute-without-read directories can still let a shell open a
// known filename inside them, so treating "unscannable" as "empty" would create
// a credential-shaped hole in the shell layer. Startup remains non-blocking:
// the caller hides that directory instead of aborting the whole task.
func sensitiveWorkspaceFiles(root string) (sensitiveScan, error) {
	ignored := map[string]bool{}
	for _, dir := range backend.IgnoredDirs {
		ignored[dir] = true
	}
	var scan sensitiveScan
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrPermission) && path != root {
				if entry != nil && entry.IsDir() {
					scan.blockedDirs = append(scan.blockedDirs, path)
					return filepath.SkipDir
				}
				return nil
			}
			return err
		}
		if entry.IsDir() {
			if path != root && ignored[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if safety.SensitiveWorkspaceFile(rel) {
			scan.files = append(scan.files, path)
		}
		return nil
	})
	return scan, err
}

// permissionPatternMatches mirrors deep's filesystem permission matching. The
// framework does not export that helper; duplicating the small matcher here is
// safer than treating "no match" as permission to expose a scanned credential
// file. A trailing /** also matches the directory itself, and ** spans any
// number of intermediate path segments.
func permissionPatternMatches(pattern, p string) bool {
	pattern = backend.Clean(pattern)
	p = backend.Clean(p)
	if strings.HasSuffix(pattern, "/**") && p == strings.TrimSuffix(pattern, "/**") {
		return true
	}
	return coding.MatchGlob(strings.TrimPrefix(pattern, "/"), strings.TrimPrefix(p, "/"))
}

type permissionVerdict int

const (
	permissionNoMatch permissionVerdict = iota
	permissionAllow
	permissionAskOrDeny
)

// firstPermissionVerdict applies the filesystem rules' first-match semantics
// for one operation. Unlike the boolean helpers built around it, this keeps
// "no rule matched" distinct from an explicit allow: automatic startup context
// uses the framework's default-allow behavior, while shell hiding must fail
// closed unless an explicit rule allows the exact operation.
func firstPermissionVerdict(rules []deep.Permission, op deep.Operation, p string) permissionVerdict {
	for _, rule := range rules {
		if !slices.Contains(rule.Operations, op) {
			continue
		}
		for _, pattern := range rule.Paths {
			if permissionPatternMatches(pattern, p) {
				if rule.Deny || rule.Ask {
					return permissionAskOrDeny
				}
				return permissionAllow
			}
		}
	}
	return permissionNoMatch
}

// firstMatchAllows reports whether the first matching rule explicitly allows
// the operation. No match is false because shell hiding must fail closed.
func firstMatchAllows(rules []deep.Permission, op deep.Operation, p string) bool {
	return firstPermissionVerdict(rules, op, p) == permissionAllow
}

// filterAutomaticContext removes repository instruction files that the task's
// file rules do not allow to be read. These files are loaded into the prompt by
// x/code before any model or file-tool call, so a permission gate inside the
// tool cannot protect them. Startup cannot pause for a human answer either;
// ask and deny therefore both mean omit the file, while the framework's
// default-allow behavior is preserved when no rule matches.
func filterAutomaticContext(env *code.Environment, rules []deep.Permission) {
	if len(env.ContextFiles) == 0 {
		return
	}
	kept := make([]string, 0, len(env.ContextFiles))
	for _, path := range env.ContextFiles {
		if firstPermissionVerdict(rules, deep.OpRead, filepath.ToSlash(path)) != permissionAskOrDeny {
			kept = append(kept, path)
		}
	}
	env.ContextFiles = kept
}

// hostCredentialPaths returns standard per-user credential locations that a
// coding shell has no legitimate need to read. Reads outside the workspace are
// otherwise visible to sandboxed commands in workspace-write mode; hiding these
// locations closes the common `cat ~/.ssh/id_rsa` and cloud-credential escape
// paths without making ordinary compiler/runtime files unavailable.
func hostCredentialPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	rel := []string{
		".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker",
		".password-store", ".netrc", ".git-credentials",
		filepath.Join(".config", "gcloud"), filepath.Join(".config", "gh"),
		filepath.Join(".config", "hub"), filepath.Join(".config", "sops"),
		filepath.Join(".config", "age"),
	}
	out := make([]string, 0, len(rel))
	for _, r := range rel {
		out = append(out, filepath.Join(home, r))
	}
	return out
}

func appendUnique(paths []string, more ...string) []string {
	for _, path := range more {
		if path != "" && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// installShellSafetyForRoot mirrors workspace-relative file restrictions onto
// one shell-visible tree. Shell commands cannot pause for filesystem approval,
// so ask/deny rules that have a literal shell interpretation become denials
// there. An allow rule still cannot be represented as an exception without
// risking a broad parent re-bind that exposes a separately protected child in
// bubblewrap; shell enforcement therefore remains stricter than file tools in
// that overlapping-rule case. Built-in sensitive-file handling scans this root
// as well: copying a checkout must never copy a hole in credential protection.
func installShellSafetyForRoot(env *code.Environment, root string, userPermissions []deep.Permission) error {
	permissions := append(append([]deep.Permission(nil), userPermissions...), builtinSensitiveFilePermissions(root)...)
	var restrictive []deep.Permission
	for _, rule := range userPermissions {
		if rule.Deny || rule.Ask {
			restrictive = append(restrictive, rule)
		}
	}
	shell, _ := deep.ShellRules(restrictive)
	env.Sandbox.DenyRead = appendUnique(env.Sandbox.DenyRead, shell.DenyRead...)
	env.Sandbox.AllowRead = appendUnique(env.Sandbox.AllowRead, shell.AllowRead...)
	env.Sandbox.DenyWrite = appendUnique(env.Sandbox.DenyWrite, shell.DenyWrite...)

	sensitive, err := sensitiveWorkspaceFiles(root)
	if err != nil {
		return fmt.Errorf("scan credential files under %s: %w", root, err)
	}
	hideFromShell := func(path string) {
		virtual := filepath.ToSlash(path)
		if !firstMatchAllows(permissions, deep.OpRead, virtual) {
			env.Sandbox.DenyRead = appendUnique(env.Sandbox.DenyRead, path)
		}
		if !firstMatchAllows(permissions, deep.OpWrite, virtual) {
			env.Sandbox.DenyWrite = appendUnique(env.Sandbox.DenyWrite, path)
		}
	}
	for _, sensitivePath := range sensitive.files {
		hideFromShell(sensitivePath)
	}
	for _, blockedDir := range sensitive.blockedDirs {
		hideFromShell(blockedDir)
	}
	return nil
}

// installSafetyPolicy wires the task policy into both enforcement layers:
// framework filesystem permissions for file tools, and sandbox path denials for
// shell commands. The two layers are complementary. File permissions can ask a
// human; OS sandbox rules cannot, so restrictive shell rules fail closed.
// Shadow roots are shell-readable copies of the same checkout (currently the
// eval baseline). They do not participate in file-tool permission because file
// tools are confined to the real workspace, but their shell rules must mirror
// the workspace exactly; otherwise copying the tree would bypass the policy.
func installSafetyPolicy(env *code.Environment, raw json.RawMessage, shadowRoots []string) ([]deep.Permission, error) {
	p, err := loadSafetyPolicy(raw)
	if err != nil {
		return nil, err
	}
	userPermissions, err := userFilePermissions(env.Workdir, p)
	if err != nil {
		return nil, err
	}
	permissions := append(append([]deep.Permission(nil), userPermissions...), builtinSensitiveFilePermissions(env.Workdir)...)
	filterAutomaticContext(env, permissions)
	if err := installShellSafetyForRoot(env, env.Workdir, userPermissions); err != nil {
		return nil, err
	}
	for _, root := range shadowRoots {
		shadowPermissions, err := userFilePermissions(root, p)
		if err != nil {
			return nil, err
		}
		if err := installShellSafetyForRoot(env, root, shadowPermissions); err != nil {
			return nil, err
		}
	}

	hostCredentials := hostCredentialPaths()
	env.Sandbox.DenyRead = appendUnique(env.Sandbox.DenyRead, hostCredentials...)
	env.Sandbox.DenyWrite = appendUnique(env.Sandbox.DenyWrite, hostCredentials...)
	return permissions, nil
}

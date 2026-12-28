package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// repeatedStringFlag collects one flag occurrence per value. Unlike a
// comma-split string, repetition preserves commas inside paths and makes the
// CLI shape explicit in --help output.
type repeatedStringFlag []string

func (f *repeatedStringFlag) String() string { return strings.Join(*f, ",") }
func (f *repeatedStringFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// sandboxFlags is the shared user-facing surface for networked shell
// execution. It is deliberately separate from approval-mode flags: approval
// decides whether a command may run, while these settings decide what the
// sandboxed process can reach once approved.
type sandboxFlags struct {
	network *bool
	roots   repeatedStringFlag
}

func addSandboxFlags(flags *flag.FlagSet) *sandboxFlags {
	out := &sandboxFlags{}
	out.network = flags.Bool("sandbox-network", false, "allow sandboxed shell commands to use outbound network")
	flags.Var(&out.roots, "sandbox-read-root", "additional host toolchain directory readable in an auto or networked sandbox (repeatable)")
	return out
}

// config validates and canonicalizes the explicit read grants. Missing or
// relative paths are rejected rather than silently ignored because a read-restricted
// sandbox otherwise fails later in ways that look like dependency or compiler
// bugs. Canonicalizing symlinked toolchain roots is also required for the
// framework's mount comparison logic to apply the exact host path.
func (f *sandboxFlags) config() (bool, []string, error) {
	if f == nil || len(f.roots) == 0 {
		return f != nil && *f.network, nil, nil
	}
	roots := make([]string, 0, len(f.roots))
	for _, raw := range f.roots {
		root := strings.TrimSpace(raw)
		if root == "" {
			return false, nil, fmt.Errorf("sandbox read root must not be empty")
		}
		if !filepath.IsAbs(root) {
			return false, nil, fmt.Errorf("sandbox read root %q must be absolute", raw)
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			return false, nil, fmt.Errorf("sandbox read root %q: %w", raw, err)
		}
		st, err := os.Stat(resolved)
		if err != nil {
			return false, nil, fmt.Errorf("sandbox read root %q: %w", raw, err)
		}
		if !st.IsDir() {
			return false, nil, fmt.Errorf("sandbox read root %q must be a directory", raw)
		}
		roots = append(roots, resolved)
	}
	return *f.network, roots, nil
}

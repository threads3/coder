package main

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/threads3/coder/internal/workspace"
)

func TestSandboxFlagsValidateAndCanonicalizeReadRoots(t *testing.T) {
	root := coderTestRoot(t)
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	sandbox := addSandboxFlags(flags)
	if err := flags.Parse([]string{"--sandbox-network", "--sandbox-read-root", root, "--sandbox-read-root", root}); err != nil {
		t.Fatal(err)
	}
	network, roots, err := sandbox.config()
	if err != nil {
		t.Fatal(err)
	}
	if !network {
		t.Fatal("sandbox network flag not preserved")
	}
	if !reflect.DeepEqual(roots, []string{canonical, canonical}) {
		t.Fatalf("read roots %v, want repeated canonical %q", roots, canonical)
	}
}

func TestSandboxFlagsRejectAmbiguousReadRoots(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"relative", []string{"--sandbox-read-root", "relative/toolchain"}},
		{"missing", []string{"--sandbox-read-root", filepath.Join(coderTestRoot(t), "missing")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			sandbox := addSandboxFlags(flags)
			if err := flags.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			if _, _, err := sandbox.config(); err == nil {
				t.Fatalf("invalid read root accepted: %v", tc.args)
			}
		})
	}
	// A regular file is not a useful toolchain root. Rejecting it here keeps a
	// mistyped single-file path from being silently dropped by mount setup.
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	sandbox := addSandboxFlags(flags)
	file := filepath.Join(coderTestRoot(t), "file")
	if err := flags.Parse([]string{"--sandbox-read-root", file}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sandbox.config(); err == nil {
		t.Fatal("regular file accepted as sandbox read root")
	}
}

func TestTaskConfigPreservesSandboxNetworkPolicy(t *testing.T) {
	w := workspace.Workspace{
		Path:             "worktree",
		SandboxNetwork:   true,
		SandboxReadRoots: []string{"/toolchain"},
	}
	cfg, err := taskConfig(coderTestRoot(t), w)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SandboxNetwork || !reflect.DeepEqual(cfg.SandboxReadRoots, w.SandboxReadRoots) {
		t.Fatalf("sandbox config %+v", cfg)
	}
	// Resume owns an independent copy of the launch-time root list. Sharing the
	// backing array would let one reconstructed session mutate another session's
	// recorded filesystem posture.
	cfg.SandboxReadRoots[0] = "/mutated"
	if w.SandboxReadRoots[0] != "/toolchain" {
		t.Fatalf("workspace read root mutated to %q", w.SandboxReadRoots[0])
	}
}

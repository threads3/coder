package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/threads3/coder/internal/safety"
)

// policyFilesFlag collects repeated --policy flags. Unlike model names, file
// paths may legitimately contain commas, so this flag intentionally does not
// split values; repetition is the only unambiguous form.
type policyFilesFlag []string

func (p *policyFilesFlag) String() string { return strings.Join(*p, ",") }

func (p *policyFilesFlag) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("policy path is empty")
	}
	*p = append(*p, value)
	return nil
}

// policyFlags groups safety-policy inputs shared by normal runs and eval.
// Explicit files are loaded before the user default because file permissions are
// first-match ordered: a deliberately selected project/policy file must be able
// to specialize the broad user default. Repeated explicit files keep their
// command-line order, and the merged result is preserved as a stable audit
// snapshot in the task record.
type policyFlags struct{ files policyFilesFlag }

func addPolicyFlags(flags *flag.FlagSet) *policyFlags {
	p := &policyFlags{}
	flags.Var(&p.files, "policy", "JSON safety policy file; repeat to layer rules before the user default")
	return p
}

// snapshot resolves the launch-time policy into canonical JSON. The user
// default lives beside coder's state directory because that directory is already
// user-owned configuration/state. Project policy files are never implicit: a
// repository can be hostile input, so users must opt in with --policy.
func (p *policyFlags) snapshot(state string) (json.RawMessage, error) {
	var policies []safety.Policy
	for _, path := range p.files {
		loaded, err := safety.LoadFile(path)
		if err != nil {
			return nil, err
		}
		policies = append(policies, loaded)
	}
	userPath := filepath.Join(state, "policy.json")
	if _, err := os.Stat(userPath); err == nil {
		user, err := safety.LoadFile(userPath)
		if err != nil {
			return nil, err
		}
		policies = append(policies, user)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect user safety policy %s: %w", userPath, err)
	}
	return safety.Snapshot(safety.Merge(policies...))
}

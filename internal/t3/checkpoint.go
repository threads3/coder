package t3

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/x/code"
)

func CreateCheckpoint(ctx context.Context, dir string) (string, error) {
	if err := checkGitEnvironment(); err != nil {
		return "", err
	}
	cp, err := code.CreateCheckpoint(ctx, dir, "before coder task")
	if err != nil {
		return "", err
	}
	return cp.ID, nil
}

func RestoreCheckpoint(ctx context.Context, cfg Config, thread, id string) error {
	if err := checkGitEnvironment(); err != nil {
		return err
	}
	store, closeStore, err := configuredThreadStore(cfg)
	if err != nil {
		return err
	}
	if closeStore != nil {
		defer closeStore()
	}
	// Restore must inspect the same backend that execution used. In particular
	// a service-backed task can otherwise appear to have no pending effects in
	// an empty legacy JSONL store, which would make rollback look safer than it
	// actually is.
	env, err := code.Prepare(code.Config{Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: code.ModeAsk, SessionStore: store})
	if err != nil {
		return err
	}
	states, err := restoreThreadStates(ctx, env.Store, cfg.Workdir, thread, store != nil)
	if err != nil {
		return err
	}
	for _, state := range states {
		if len(state.effects) != 0 {
			return errors.New("cannot restore while a tool effect requires reconciliation")
		}
		for key := range state.awaits {
			if !strings.HasPrefix(key, "agent/input/") {
				return errors.New("cannot restore while the task is waiting for an answer")
			}
		}
	}
	return code.UndoCheckpoint(ctx, cfg.Workdir, id)
}

// restoreThreadStates returns every conversation whose durable workspace
// binding can be endangered by a checkout rollback. Legacy per-project JSONL
// stores are physically single-workspace and historically inspect only the
// recorded active thread. Shared service stores are different: REST can create
// additional threads for the same workspace agent, so inspecting only the CLI
// thread would miss a paused approval whose writes are about to be discarded.
func restoreThreadStates(ctx context.Context, store log.Store, workdir, recorded string, shared bool) ([]threadState, error) {
	threads := []string{recorded}
	if shared {
		infos, err := store.List(ctx)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{recorded: true}
		for _, info := range infos {
			if seen[info.Header.ID] {
				continue
			}
			wd := info.Header.Meta["workdir"]
			if wd != "" && filepath.Clean(wd) == filepath.Clean(workdir) {
				threads = append(threads, info.Header.ID)
				seen[info.Header.ID] = true
			}
		}
	}
	states := make([]threadState, 0, len(threads))
	for _, id := range threads {
		state, err := readThread(ctx, store, id)
		if err != nil {
			if errors.Is(err, log.ErrNotFound) {
				continue
			}
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

func checkGitEnvironment() error {
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY"} {
		if os.Getenv(key) != "" {
			return errors.New("checkpoint requires an unmodified Git environment: unset " + key)
		}
	}
	return nil
}

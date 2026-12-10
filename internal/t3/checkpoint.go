package t3

import (
	"context"
	"errors"
	"os"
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
	state, err := readThread(ctx, env.Store, thread)
	if err != nil && !errors.Is(err, log.ErrNotFound) {
		return err
	}
	if len(state.effects) != 0 {
		return errors.New("cannot restore while a tool effect requires reconciliation")
	}
	for key := range state.awaits {
		if !strings.HasPrefix(key, "agent/input/") {
			return errors.New("cannot restore while the task is waiting for an answer")
		}
	}
	return code.UndoCheckpoint(ctx, cfg.Workdir, id)
}

func checkGitEnvironment() error {
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY"} {
		if os.Getenv(key) != "" {
			return errors.New("checkpoint requires an unmodified Git environment: unset " + key)
		}
	}
	return nil
}

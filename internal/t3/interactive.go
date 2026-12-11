package t3

import (
	"context"
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/x/code/tui"
)

type terminal struct {
	tea.Model
	running, cancelledTurn, cancelledSession, quitting bool
	threadErr                                          error
}

type turnEvent struct{ msg tea.Msg }

func (s *session) Interactive(ctx context.Context, thread string) error {
	m, err := s.interactiveModel(ctx, thread)
	if err != nil {
		return err
	}
	final, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	return interactiveError(final, err)
}

func (s *session) interactiveModel(ctx context.Context, thread string) (tea.Model, error) {
	if thread != "" {
		// A task already has a thread ID, but the TUI needs a log to check
		// approval-mode compatibility. The metadata agent must be the same
		// durable workspace identity used when that thread is later exported
		// through a service: x/serve routes existing threads by this value, so
		// hard-coding the terminal default would make task threads unreachable
		// by their registered task agent after the TUI created the empty log.
		agentName := s.cfg.AgentName
		if agentName == "" {
			agentName = "coder"
		}
		h, err := s.a.Env.Store.Create(ctx, log.Header{ID: thread, Meta: map[string]string{
			"agent": agentName, "thread": thread, "workdir": s.a.Env.Workdir,
		}})
		switch {
		case err == nil:
			if err := h.Close(); err != nil {
				return nil, fmt.Errorf("initialize interactive thread %q: %w", thread, err)
			}
		case !errors.Is(err, log.ErrExists):
			return nil, fmt.Errorf("initialize interactive thread %q: %w", thread, err)
		}
	}
	t := &terminal{}
	cfg := s.interactiveConfig(thread)
	if save := s.cfg.OnThreadChange; save != nil {
		cfg.OnThreadChange = func(id string) {
			if err := save(id); err != nil {
				t.threadErr = fmt.Errorf("persist active thread %q: %w", id, err)
			}
		}
	}
	// The framework lets host commands replace same-named built-ins. Registering
	// help directly keeps product-specific help authoritative without scraping
	// the rendered editor or rewriting the user's draft before submission.
	cfg.Commands = map[string]func(string) string{
		"help": func(string) string {
			return "/model [spec] /compact /cost /approve-mode [plan|ask|auto|yolo] /undo /tree /fork [id]\n" +
				"editing: arrows/ctrl+a/e/u/k/w edit text; shift/alt+enter inserts a newline; pgup/pgdn or mouse wheel scrolls output"
		},
	}
	t.Model = tui.New(cfg)
	return t, nil
}

func interactiveError(final tea.Model, err error) error {
	if t, ok := final.(*terminal); err == nil && ok {
		if t.threadErr != nil {
			return t.threadErr
		}
		if t.cancelledSession {
			return context.Canceled
		}
	}
	return err
}

func (t *terminal) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		ctrlC := key.Mod&tea.ModCtrl != 0 && (key.Code == 'c' || key.Code == 'C')
		switch {
		case t.running && (ctrlC || key.Code == tea.KeyEscape):
			if !t.cancelledTurn {
				// Escape cancels the upstream turn without abandoning its stream.
				t.Model, _ = t.Model.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			}
			t.cancelledTurn, t.cancelledSession = true, true
			t.quitting = t.quitting || ctrlC
			return t, nil
		case ctrlC:
			return t, tea.Quit
		case t.quitting:
			return t, nil
		}
	}
	event, fromTurn := msg.(turnEvent)
	if fromTurn {
		msg = event.msg
	}
	var cmd tea.Cmd
	t.Model, cmd = t.Model.Update(msg)
	if t.threadErr != nil {
		return t, tea.Quit
	}
	// The pinned TUI emits commands only to wait for the turn or to quit.
	// Tag stream reads so a keypress returning no command doesn't end the turn.
	if cmd != nil {
		if !t.running {
			t.cancelledTurn = false
		}
		t.running = true
		return t, func() tea.Msg { return turnEvent{msg: cmd()} }
	}
	if fromTurn {
		t.running = false
		if t.quitting {
			return t, tea.Quit
		}
	}
	return t, nil
}

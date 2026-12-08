package t3

import (
	"context"
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/x/code"
	"github.com/threads3/threads3/x/code/tui"
)

const (
	helpCommand = "coder-help"
	statusStart = "\n\x1b[7m "
	editorStart = "\n> "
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
		// A task already has a thread ID, but the TUI needs a log to check approval-mode compatibility.
		h, err := s.a.Env.Store.Create(ctx, log.Header{ID: thread, Meta: map[string]string{
			"agent": "coder", "thread": thread, "workdir": s.a.Env.Workdir,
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
	cfg.Commands = map[string]func(string) string{
		helpCommand: func(string) string {
			return "/model [spec] /compact /cost /approve-mode [plan|ask|auto|yolo] /undo /tree /fork [id]"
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
		case key.Code == tea.KeyEnter:
			t.routeHelp()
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

func (t *terminal) routeHelp() {
	// The pinned TUI doesn't expose the draft or override its built-in help.
	// Read only the editor and route /help through its extension dispatcher.
	content := t.Model.View().Content
	_, end, ok := statusBounds(content)
	if !ok {
		return
	}
	draft := content[end+len(editorStart):]
	cmd, ok := code.ParseCommand(draft)
	if !ok || cmd.Name != "help" {
		return
	}
	for range draft {
		t.Model, _ = t.Model.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	t.Model, _ = t.Model.Update(tea.KeyPressMsg{Text: "/" + helpCommand})
}

func (t *terminal) View() tea.View {
	view := t.Model.View()
	if t.cancelledTurn {
		if start, end, ok := statusBounds(view.Content); ok {
			view.Content = view.Content[:start] + statusStart + "cancelled \x1b[m" + view.Content[end:]
		}
	}
	return view
}

func statusBounds(content string) (start, end int, ok bool) {
	// x/code/tui renders the reversed status line immediately before its editor.
	start = strings.LastIndex(content, statusStart)
	if start < 0 {
		return 0, 0, false
	}
	offset := start + len(statusStart)
	n := strings.IndexByte(content[offset:], '\n')
	if n < 0 {
		return 0, 0, false
	}
	end = offset + n
	return start, end, strings.HasPrefix(content[end:], editorStart)
}

package t3

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/threads3/threads3/x/code/tui"
)

type terminal struct {
	tea.Model
	running, cancelledTurn, cancelledSession, quitting bool
}

type turnEvent struct{ msg tea.Msg }

func (s *session) Interactive(ctx context.Context, thread string) error {
	final, err := tea.NewProgram(s.interactiveModel(thread), tea.WithContext(ctx)).Run()
	return interactiveError(final, err)
}

func (s *session) interactiveModel(thread string) tea.Model {
	return &terminal{Model: tui.New(s.interactiveConfig(thread))}
}

func interactiveError(final tea.Model, err error) error {
	if t, ok := final.(*terminal); err == nil && ok && t.cancelledSession {
		return context.Canceled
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

func (t *terminal) View() tea.View {
	view := t.Model.View()
	// The pinned TUI advertises the setter even when SetApprovalMode is nil.
	view.Content = strings.ReplaceAll(view.Content, "/cost /approve-mode [plan|ask|auto|yolo] /undo", "/cost /undo")
	if t.cancelledTurn {
		// x/code/tui renders the reversed status line immediately before its editor.
		const statusStart = "\n\x1b[7m "
		if i := strings.LastIndex(view.Content, statusStart); i >= 0 {
			if j := strings.IndexByte(view.Content[i+len(statusStart):], '\n'); j >= 0 {
				view.Content = view.Content[:i] + statusStart + "cancelled \x1b[m" + view.Content[i+len(statusStart)+j:]
			}
		}
	}
	return view
}

package t3

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

type threadState struct {
	awaits       map[string]log.AwaitData
	awaitEntries map[string]string
	effects      map[string]bool
	// empty distinguishes a never-started thread from an interrupted
	// invocation. Both can lack an input await, but only the interrupted
	// invocation must be recovered before new operator input is admitted.
	empty bool
}

func readThread(ctx context.Context, store log.Store, thread string) (threadState, error) {
	state := threadState{awaits: map[string]log.AwaitData{}, awaitEntries: map[string]string{}, effects: map[string]bool{}}
	h, err := store.Open(ctx, thread, log.ReadOnly)
	if err != nil {
		return state, err
	}
	defer h.Close()
	all, err := log.All(ctx, h)
	if err != nil {
		return state, err
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		return state, err
	}
	state.empty = len(path) == 0
	for _, e := range path {
		switch e.Type {
		case log.Await.Name():
			d, err := log.Await.Decode(e)
			if err != nil {
				return state, err
			}
			state.awaits[d.Key] = d
			state.awaitEntries[d.Key] = e.ID
		case log.Resume.Name():
			d, err := log.Resume.Decode(e)
			if err != nil {
				return state, err
			}
			delete(state.awaits, d.Key)
			delete(state.awaitEntries, d.Key)
		case log.Effect.Name():
			d, err := log.Effect.Decode(e)
			if err != nil {
				return state, err
			}
			if d.Phase == log.EffectPhaseStarted {
				state.effects[d.Key] = true
			} else {
				delete(state.effects, d.Key)
			}
		case log.Reconcile.Name():
			d, err := log.Reconcile.Decode(e)
			if err != nil {
				return state, err
			}
			delete(state.effects, d.Key)
		}
	}
	return state, nil
}

var errBranchReplyNotBoundary = errors.New("reply is not a completed assistant input boundary")

// branchInputBoundaryAfterReply validates the product meaning of "branch from
// this reply" and returns the following durable input-await entry. The reply
// must be an assistant conversation message on the active branch, must not be
// a tool wire message, and no later conversation message may intervene before
// the input wait. That last condition prevents a text-only intermediate model
// message from silently branching at the end of subsequent tool work.
func branchInputBoundaryAfterReply(ctx context.Context, store log.Store, thread, replyEntryID string) (string, error) {
	if replyEntryID == "" {
		return "", errors.New("reply entry id is required")
	}
	h, err := store.Open(ctx, thread, log.ReadOnly)
	if err != nil {
		return "", err
	}
	defer h.Close()
	all, err := log.All(ctx, h)
	if err != nil {
		return "", err
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		return "", err
	}
	replyIndex := -1
	for i, entry := range path {
		if entry.ID == replyEntryID {
			replyIndex = i
			break
		}
	}
	if replyIndex < 0 {
		return "", fmt.Errorf("%w: reply is not on the active branch", errBranchReplyNotBoundary)
	}
	replyEntry := path[replyIndex]
	if replyEntry.Type != log.Message.Name() {
		return "", fmt.Errorf("%w: target is not a conversation message", errBranchReplyNotBoundary)
	}
	message, err := log.Message.Decode(replyEntry)
	if err != nil {
		return "", err
	}
	if message.Role != schema.RoleAssistant {
		return "", fmt.Errorf("%w: target is not an assistant reply", errBranchReplyNotBoundary)
	}
	for _, block := range message.Content {
		if block.Type == schema.BlockToolUse || block.Type == schema.BlockToolResult {
			return "", fmt.Errorf("%w: tool activity is not a final reply", errBranchReplyNotBoundary)
		}
	}
	for _, entry := range path[replyIndex+1:] {
		if entry.Type == log.Message.Name() {
			return "", fmt.Errorf("%w: later conversation work follows this reply before the input boundary", errBranchReplyNotBoundary)
		}
		if entry.Type != log.Await.Name() {
			continue
		}
		data, err := log.Await.Decode(entry)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(data.Key, "agent/input/") {
			return entry.ID, nil
		}
	}
	return "", fmt.Errorf("%w: no completed input boundary follows this reply", errBranchReplyNotBoundary)
}

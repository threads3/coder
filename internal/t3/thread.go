package t3

import (
	"context"

	"github.com/threads3/threads3/log"
)

type threadState struct {
	awaits  map[string]log.AwaitData
	effects map[string]bool
	// empty distinguishes a never-started thread from an interrupted
	// invocation. Both can lack an input await, but only the interrupted
	// invocation must be recovered before new operator input is admitted.
	empty bool
}

func readThread(ctx context.Context, store log.Store, thread string) (threadState, error) {
	state := threadState{awaits: map[string]log.AwaitData{}, effects: map[string]bool{}}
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
		case log.Resume.Name():
			d, err := log.Resume.Decode(e)
			if err != nil {
				return state, err
			}
			delete(state.awaits, d.Key)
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

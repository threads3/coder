package t3

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/schema"
)

// The workspace factory is reused across runs. Bind the exact operator
// thread to each invocation, never to a mutable "current thread" variable.
// Delegated calls share this scope but can identify the agent that made them.
type modelLogScope struct {
	db           *serviceModelLogs
	task, thread string
}

type modelLogKey struct{}

func (a lockedWorkspaceAgent) withModelLogs(ctx context.Context, thread string) context.Context {
	if a.logs == nil || !a.logs.recording || a.task == "" || thread == "" {
		return ctx
	}
	return context.WithValue(ctx, modelLogKey{}, modelLogScope{db: a.logs, task: a.task, thread: thread})
}

// Observe only credentials the adapter actually resolves. This includes
// aliases and lazy routing, but excludes synthetic placeholders such as the
// literal "ollama" used by its local adapter.
type modelLogCredentials struct {
	values sync.Map
}

func (k *modelLogCredentials) observe(getenv func(string) string) func(string) string {
	return func(name string) string {
		v := getenv(name)
		if v != "" && (strings.HasSuffix(name, "_API_KEY") || name == "AWS_BEARER_TOKEN_BEDROCK") {
			k.values.Store(name, v)
		}
		return v
	}
}

func (k *modelLogCredentials) filter() (f logFilter) {
	if k != nil {
		k.values.Range(func(_, value any) bool {
			f.keys = append(f.keys, value.(string))
			return true
		})
	}
	return f
}

type loggedModel struct {
	model.Model
	keys *modelLogCredentials
}

func withModelCapture(m model.Model, keys *modelLogCredentials) model.Model {
	wrapped := &loggedModel{Model: m, keys: keys}
	if estimator, ok := m.(model.TokenEstimator); ok {
		return struct {
			model.Model
			model.TokenEstimator
		}{wrapped, estimator}
	}
	return wrapped
}

func (m *loggedModel) Stream(ctx context.Context, req *model.Request) (model.Stream, error) {
	scope, ok := ctx.Value(modelLogKey{}).(modelLogScope)
	if !ok {
		return m.Model.Stream(ctx, req)
	}
	// Check before capture as well as at insertion. Resuming during an
	// existing stream must never expose a request started while paused.
	// Bound this read and skip capture on errors without failing the call.
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	paused, err := scope.db.paused(check, scope.task, scope.thread)
	cancel()
	if err != nil {
		slog.Warn("coder: model log setting unavailable, skipping capture")
	}
	if err != nil || paused {
		return m.Model.Stream(ctx, req)
	}
	call := &loggedStream{ctx: ctx, scope: scope, info: m.Info(), keys: m.keys}
	if rt := agent.RuntimeOf(ctx); rt != nil && rt.Thread != scope.thread {
		call.agent = rt.Agent
	}
	stream, err := m.Model.Stream(model.WithCapture(ctx, &call.capture), req)
	if err != nil {
		call.finish(nil, err)
		return nil, err
	}
	call.Stream = stream
	return call, nil
}

type loggedStream struct {
	model.Stream
	ctx     context.Context
	scope   modelLogScope
	info    model.Info
	keys    *modelLogCredentials
	capture model.Capture
	agent   string
	once    sync.Once
}

func (s *loggedStream) Recv() (model.StreamEvent, error) {
	event, err := s.Stream.Recv()
	if err != nil {
		s.finish(nil, err)
	} else if event.Type == model.EventMessageDone {
		s.finish(event.Message, nil)
	}
	return event, err
}

func (s *loggedStream) Close() error {
	err := s.Stream.Close()
	s.finish(nil, err)
	return err
}

func (s *loggedStream) finish(msg *schema.Message, err error) {
	s.once.Do(func() {
		// Never turn a logging failure or cancellation into a retry of a
		// provider request. No logging I/O is performed on streaming deltas.
		calls := s.capture.Attempts()
		if len(calls) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 1*time.Second)
		defer cancel()
		filter := s.keys.filter()
		for i, a := range calls {
			// Project only the bodies and a fixed set of metadata. In
			// particular never persist a URL, headers or an error string
			// which might reflect the operator's credentials.
			summary := ModelLogSummary{
				StartedAt: a.StartedAt.UTC(), DurationMS: a.DurationMS, HTTPStatus: a.Status,
				Model: filter.label(s.info.Model), Provider: filter.label(s.info.Provider),
				Agent: filter.label(s.agent), Attempt: i + 1, State: "retry",
				RequestBytes: a.RequestBytes, ResponseBytes: a.ResponseBytes,
				RequestTruncated: a.RequestTruncated, ResponseTruncated: a.ResponseTruncated,
			}
			var bodies ModelLogBodies
			bodies.Request, summary.RequestFiltered = filter.body(a.Request)
			bodies.Response, summary.ResponseFiltered = filter.body(a.Response)
			if i == len(calls)-1 {
				switch {
				case msg != nil:
					summary.State, summary.StopReason, summary.Usage = "received", filter.label(msg.StopReason), msg.Usage
					for _, block := range msg.Content {
						if block.Type == schema.BlockToolUse {
							summary.Tool = filter.label(block.ToolName)
							break
						}
					}
					var filtered bool
					bodies.Final, filtered = filter.final(msg)
					summary.ResponseFiltered = summary.ResponseFiltered || filtered
					if len(bodies.Final) > model.CaptureLimit {
						// Fall back to the bounded wire prefix for oversized replies.
						bodies.Final = ""
						summary.ResponseTruncated = true
					}
				case s.ctx.Err() != nil || err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled):
					summary.State = "interrupted"
				default:
					summary.State = "failed"
				}
			}
			// Re-encoding a filtered field can expand it (for example a
			// repeated credential replaced by longer placeholders).
			if len(bodies.Request) > model.CaptureLimit {
				bodies.Request, summary.RequestTruncated = "", true
			}
			if len(bodies.Response) > model.CaptureLimit {
				bodies.Response, summary.ResponseTruncated = "", true
			}
			if saveErr := s.scope.db.save(ctx, s.scope.task, s.scope.thread, summary, bodies); saveErr != nil {
				// Never echo database errors, parameters or provider bodies to stderr.
				slog.Warn("coder: could not save a model log", "timeout", ctx.Err() != nil)
			}
		}
	})
}

package t3

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/threads3/threads3/durable"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

const (
	// Chat admission is deliberately a short polling loop rather than a
	// process-local wakeup channel: any service process sharing the SQL backend
	// may insert the row, and portable SQL has no cross-process notification
	// primitive. The queue/thread log remain authoritative; this loop only
	// moves durable input across the product boundary when execution is safe.
	serviceOperatorMessageAdmissionInterval = 250 * time.Millisecond
	serviceOperatorMessageEnqueueTimeout    = 10 * time.Second
	serviceOperatorMessageMaxAttempts       = 12
)

// QueueOperatorMessage stores operator chat input before acknowledging it and
// then gives this process one immediate admission attempt. The synchronous
// attempt keeps a ready thread interactive while the background controller
// provides the actual recovery guarantee after crashes, remote insertion or a
// temporarily busy thread.
func (s *Service) QueueOperatorMessage(ctx context.Context, task, thread, prompt, operatorPrompt string) (ServiceOperatorMessage, error) {
	return s.QueueOperatorMessageKind(ctx, task, thread, prompt, operatorPrompt, ServiceOperatorMessageKindInput)
}

// QueueOperatorMessageKind stores operator chat input in the selected durable
// delivery lane before acknowledging it. The immediate admission attempt is
// still only an optimization; the SQL row and stable message ID remain the
// crash-recovery authority for both lanes.
func (s *Service) QueueOperatorMessageKind(ctx context.Context, task, thread, prompt, operatorPrompt, kind string) (ServiceOperatorMessage, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return ServiceOperatorMessage{}, errors.New("service operator message store is unavailable")
	}
	message, err := s.store.messages.CreateOperatorMessageKind(ctx, task, thread, prompt, operatorPrompt, kind)
	if err != nil {
		return ServiceOperatorMessage{}, err
	}
	// Admission after the durable insert intentionally uses a fresh bounded
	// context. A browser disconnect must not turn an acknowledged chat row
	// into client-retried duplicate input merely because the HTTP request was
	// cancelled between insert and queue publication.
	admitCtx, cancel := context.WithTimeout(context.Background(), serviceOperatorMessageEnqueueTimeout)
	_ = s.admitOperatorMessages(admitCtx)
	cancel()
	if current, err := s.store.messages.OperatorMessage(ctx, message.ID); err == nil {
		return current, nil
	}
	return message, nil
}

// OperatorMessagesForTask exposes product chat lifecycle rows without leaking
// the SQL store through cmd/coder. Prompt is intentionally omitted because the
// durable thread log becomes the authoritative rendered content after
// admission; queued rendering uses a separate explicit product payload.
func (s *Service) OperatorMessagesForTask(ctx context.Context, task string) ([]ServiceOperatorMessage, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return nil, errors.New("service operator message store is unavailable")
	}
	return s.store.messages.OperatorMessagesForTask(ctx, task, 200)
}

// OpeningOperatorPrompts exposes only bounded opening-input prefixes for
// list-level session titles. Keeping this separate from the detail read is
// deliberate: list refreshes must stay proportional to the number of sessions,
// not to the total size of every opening prompt in retained history.
func (s *Service) OpeningOperatorPrompts(ctx context.Context, tasks []string) ([]ServiceOperatorOpeningPrompt, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return nil, errors.New("service operator message store is unavailable")
	}
	return s.store.messages.OpeningOperatorPrompts(ctx, tasks)
}

// CancelOperatorMessage recalls one queued operator input for a task. The
// operation is idempotent for an already-cancelled row because browser retries
// after an uncertain HTTP result must not create a false conflict. Rows in
// every other state are rejected before the SQL compare-and-swap; a concurrent
// admission race still surfaces as conflict from that final atomic guard.
func (s *Service) CancelOperatorMessage(ctx context.Context, task, id string) (ServiceOperatorMessage, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return ServiceOperatorMessage{}, errors.New("service operator message store is unavailable")
	}
	message, err := s.store.messages.OperatorMessage(ctx, id)
	if errors.Is(err, ErrServiceOperatorMessageNotFound) || (err == nil && message.Task != task) {
		return ServiceOperatorMessage{}, ErrServiceOperatorMessageNotFound
	}
	if err != nil {
		return ServiceOperatorMessage{}, err
	}
	if message.State == ServiceOperatorMessageCancelled {
		return message, nil
	}
	if message.State != ServiceOperatorMessageQueued {
		return message, fmt.Errorf("%w: %s", ErrServiceOperatorMessageNotCancelable, message.State)
	}
	if err := s.store.messages.CancelQueuedOperatorMessage(ctx, task, id); err != nil {
		if errors.Is(err, ErrServiceOperatorMessageConflict) {
			if current, readErr := s.store.messages.OperatorMessage(ctx, id); readErr == nil {
				reason := current.State
				if current.State == ServiceOperatorMessageQueued && current.AttemptCount > 0 {
					reason = "queued after an outcome-unknown admission attempt"
				}
				return current, fmt.Errorf("%w: %s", ErrServiceOperatorMessageNotCancelable, reason)
			}
		}
		return ServiceOperatorMessage{}, err
	}
	return s.store.messages.OperatorMessage(ctx, id)
}

// EditOperatorMessage replaces one still-queued operator input while keeping
// its sequence, prompt envelope and stable input key unchanged. Opening input
// is stored without a revision envelope, while later chat input may carry a
// product-owned safety wrapper. The operator-visible text is the exact suffix
// in both forms, so editing replaces only that suffix and never rewrites an
// opening instruction into a revision prompt. The edit does not reserve or
// validate execution routing: it is only a durable queue-content mutation,
// and the later admission pass remains authoritative for whether the edited
// input may execute. baseOperatorPrompt is the exact text the operator began
// editing; requiring it prevents a stale browser tab from silently replacing
// a newer edit even when the two submissions do not overlap in flight. As with
// cancellation, rows that have entered admission even once are rejected
// because a retryable publication error is outcome-unknown.
func (s *Service) EditOperatorMessage(ctx context.Context, task, id, baseOperatorPrompt, operatorPrompt string) (ServiceOperatorMessage, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return ServiceOperatorMessage{}, errors.New("service operator message store is unavailable")
	}
	message, err := s.store.messages.OperatorMessage(ctx, id)
	if errors.Is(err, ErrServiceOperatorMessageNotFound) || (err == nil && message.Task != task) {
		return ServiceOperatorMessage{}, ErrServiceOperatorMessageNotFound
	}
	if err != nil {
		return ServiceOperatorMessage{}, err
	}
	if message.State != ServiceOperatorMessageQueued || message.AttemptCount != 0 {
		reason := message.State
		if message.State == ServiceOperatorMessageQueued && message.AttemptCount > 0 {
			reason = "queued after an outcome-unknown admission attempt"
		}
		return message, fmt.Errorf("%w: %s", ErrServiceOperatorMessageNotEditable, reason)
	}
	if message.OperatorPrompt == "" || !strings.HasSuffix(message.Prompt, message.OperatorPrompt) {
		// The edit operation deliberately refuses ambiguous legacy/corrupt rows
		// rather than guessing which surrounding bytes are a safety envelope.
		// Creating a new message remains possible; silently changing prompt
		// authority is not.
		return message, fmt.Errorf("%w: stored prompt does not end with the operator-visible text", ErrServiceOperatorMessageNotEditable)
	}
	prompt := strings.TrimSuffix(message.Prompt, message.OperatorPrompt) + operatorPrompt
	if message.Prompt == prompt && message.OperatorPrompt == operatorPrompt {
		// A retry of a request whose first write succeeded but whose response
		// was lost is safe before any further edit. Check this before enforcing
		// the caller's stale base so the retry remains idempotent.
		return message, nil
	}
	if message.OperatorPrompt != baseOperatorPrompt {
		return message, fmt.Errorf("%w: queued content changed by another edit", ErrServiceOperatorMessageNotEditable)
	}
	if err := s.store.messages.UpdateQueuedOperatorMessage(ctx, task, id, message.Prompt, message.OperatorPrompt, prompt, operatorPrompt); err != nil {
		if errors.Is(err, ErrServiceOperatorMessageConflict) {
			if current, readErr := s.store.messages.OperatorMessage(ctx, id); readErr == nil {
				// MySQL reports zero affected rows for a no-op UPDATE when the
				// client does not enable found-rows semantics. Treat an exact
				// same-byte edit of a still-safe row as idempotently successful;
				// otherwise use the current lifecycle state to explain why the
				// edit lost the admission race.
				if current.State == ServiceOperatorMessageQueued && current.AttemptCount == 0 && current.Prompt == prompt && current.OperatorPrompt == operatorPrompt {
					return current, nil
				}
				reason := current.State
				if current.State == ServiceOperatorMessageQueued && current.AttemptCount > 0 {
					reason = "queued after an outcome-unknown admission attempt"
				} else if current.State == ServiceOperatorMessageQueued {
					reason = "queued content changed by another edit"
				}
				return current, fmt.Errorf("%w: %s", ErrServiceOperatorMessageNotEditable, reason)
			}
		}
		return ServiceOperatorMessage{}, err
	}
	return s.store.messages.OperatorMessage(ctx, id)
}

// OperatorMessagePrompt returns the operator-visible prompt for console display
// of still-unadmitted rows. It is product data rather than workflow evidence;
// after admission the thread log remains authoritative.
func (s *Service) OperatorMessagePrompt(ctx context.Context, id string) (string, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return "", errors.New("service operator message store is unavailable")
	}
	message, err := s.store.messages.OperatorMessage(ctx, id)
	if err != nil {
		return "", err
	}
	return message.OperatorPrompt, nil
}

func (s *Service) startOperatorMessageAdmission() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.operatorMessageCancel = cancel
	s.operatorMessageDone = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(serviceOperatorMessageAdmissionInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				admitCtx, cancel := context.WithTimeout(ctx, serviceOperatorMessageEnqueueTimeout)
				_ = s.admitOperatorMessages(admitCtx)
				cancel()
			}
		}
	}()
}

func (s *Service) stopOperatorMessageAdmission() {
	if s.operatorMessageCancel != nil {
		s.operatorMessageCancel()
	}
	if s.operatorMessageDone != nil {
		<-s.operatorMessageDone
	}
}

// admitOperatorMessages performs one bounded best-effort scan. Errors are
// deliberately not surfaced to a global service error string: individual rows
// retain their last admission diagnostic, while transient SQL/backend errors
// are retried on the next tick without making unrelated service reads look
// broken.
func (s *Service) admitOperatorMessages(ctx context.Context) error {
	if s == nil || s.store == nil || s.store.messages == nil {
		return errors.New("service operator message store is unavailable")
	}
	// Keep same-process scans ordered. Without this mutex the ticker can claim
	// a row milliseconds before the synchronous post-insert scan, causing an
	// otherwise ready chat input to be acknowledged as merely admitting even
	// though this process could have completed queue publication inline.
	s.operatorMessageAdmissionMu.Lock()
	defer s.operatorMessageAdmissionMu.Unlock()
	rows, err := s.store.messages.AdmittableOperatorMessages(ctx, 100)
	if err != nil {
		return err
	}
	seenLanes := map[string]bool{}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Admittable rows are globally ordered. Only the oldest non-terminal row
		// in one delivery lane may be considered in one pass; otherwise two
		// messages typed back-to-back could both enter before the first row's
		// effects become visible. Input and steering deliberately have separate
		// lanes because future-turn ordering must not block current-turn guidance.
		lane := row.Task + "\x00" + row.Kind
		if seenLanes[lane] {
			continue
		}
		seenLanes[lane] = true
		if err := s.admitOperatorMessage(ctx, row); err != nil && errors.Is(err, context.Canceled) {
			return err
		}
	}
	return nil
}

func (s *Service) admitOperatorMessage(ctx context.Context, row ServiceOperatorMessage) error {
	if row.Kind == ServiceOperatorMessageKindSteer {
		return s.admitSteeringOperatorMessage(ctx, row)
	}
	earlier, err := s.store.messages.HasEarlierPendingOperatorMessage(ctx, row)
	if err != nil || earlier {
		return err
	}
	active, err := s.operatorMessageThreadActive(ctx, row)
	if err != nil || active {
		return err
	}
	ready, err := s.InputReady(ctx, row.Thread)
	if errors.Is(err, log.ErrNotFound) || errors.Is(err, ErrServiceThreadNotFound) {
		// Queue-first intake is allowed before any worker creates the thread log.
		// If the operator cancels that first run before startup, the missing log
		// still represents the beginning of the conversation rather than a busy
		// invocation; admitting the next operator message is how the replacement
		// first turn can ever be created.
		ready = true
	} else if err != nil || !ready {
		return err
	}
	if err := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); err != nil {
		return err
	}
	runID, enqueueErr := s.EnqueuePromptWithKey(ctx, row.Task, row.Thread, row.Prompt, "operator-message/"+row.ID)
	return finishOperatorMessageEnqueueAdmission(ctx, s, row, runID, enqueueErr)
}

func releaseOperatorMessageAdmission(ctx context.Context, s *Service, row ServiceOperatorMessage, cause error, retryAfter time.Duration) error {
	if retryAfter < 0 {
		retryAfter = 0
	}
	return s.store.messages.ReleaseOperatorMessageClaim(ctx, row.ID, s.workerID, cause.Error(), retryAfter)
}

func finishOperatorMessageEnqueueAdmission(ctx context.Context, s *Service, row ServiceOperatorMessage, runID string, enqueueErr error) error {
	if enqueueErr == nil {
		return s.store.messages.MarkOperatorMessageAdmitted(ctx, row.ID, s.workerID, runID)
	}
	// Routing authority denials are stable operator-visible outcomes rather
	// than transient transport failures. Backend/store errors remain queued;
	// after repeated attempts the row fails closed so one undeliverable message
	// cannot create an unbounded SQL write loop in every service process.
	if !errors.Is(enqueueErr, ErrServiceStoreConfigChanged) && (errors.Is(enqueueErr, ErrServiceWorkerAssignmentRevoked) || errors.Is(enqueueErr, ErrServiceWorkerAssignmentConflict) || row.AttemptCount+1 >= serviceOperatorMessageMaxAttempts) {
		return s.store.messages.FailOperatorMessageClaim(ctx, row.ID, s.workerID, enqueueErr.Error())
	}
	// Rotation is an operator recovery boundary rather than a permanently bad
	// message. Keep it queued across service restart while exponential backoff
	// prevents every control-plane process from hot-writing the row meanwhile.
	shift := row.AttemptCount
	if shift > 6 {
		shift = 6
	}
	retryAfter := 500 * time.Millisecond << shift
	if errors.Is(enqueueErr, ErrServiceStoreConfigChanged) && retryAfter < 5*time.Second {
		retryAfter = 5 * time.Second
	}
	return releaseOperatorMessageAdmission(ctx, s, row, enqueueErr, retryAfter)
}

// admitSteeringOperatorMessage delivers current-turn guidance through the
// framework's durable steering primitive. When the race has already resolved
// in favor of an input boundary, it intentionally uses the ordinary keyed
// input queue instead: steering cannot change a finished turn, but the exact
// operator instruction must still survive as the next turn. Otherwise the
// stable message ID is both the product lifecycle key and schema.Message.ID,
// making outcome-unknown retries of the direct write idempotent.
func (s *Service) admitSteeringOperatorMessage(ctx context.Context, row ServiceOperatorMessage) error {
	earlier, err := s.store.messages.HasEarlierPendingOperatorMessage(ctx, row)
	if err != nil || earlier {
		return err
	}
	// Probe the input boundary before claiming exactly like the input lane:
	// the read does not mutate anything, so a transient storage error must not
	// consume the operator's cancel/edit window by incrementing attempt_count.
	key := "operator-message/" + row.ID
	ready, readyErr := s.InputReady(ctx, row.Thread)
	if errors.Is(readyErr, log.ErrNotFound) || errors.Is(readyErr, ErrServiceThreadNotFound) {
		// A steering row can be submitted just as the opening run is cancelled
		// before startup. Treat it as the next operator input rather than
		// dropping operator intent merely because no current turn ever existed.
		ready = true
	} else if readyErr != nil {
		return readyErr
	}
	if err := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); err != nil {
		return err
	}
	if ready {
		runID, enqueueErr := s.EnqueuePromptWithKey(ctx, row.Task, row.Thread, row.Prompt, key)
		return finishOperatorMessageEnqueueAdmission(ctx, s, row, runID, enqueueErr)
	}

	steerErr := s.SteerPrompt(ctx, row.Task, row.Thread, row.Prompt, key)
	if steerErr != nil {
		if errors.Is(steerErr, log.ErrAlreadyOwned) || errors.Is(steerErr, durable.ErrThreadBusy) {
			// An active invocation holds the thread write lease for the whole
			// model/tool step. This is the expected steering race, not a bad
			// message: keep retrying with the same idempotency key until the
			// invocation pauses, finishes, or the operator cancels the work.
			return releaseOperatorMessageAdmission(ctx, s, row, steerErr, time.Second)
		}
		if errors.Is(steerErr, schema.CodeStateConflict) || errors.Is(steerErr, ErrServiceSteeringRemoteWorkspace) || errors.Is(steerErr, ErrServiceWorkerAssignmentNotFound) || errors.Is(steerErr, ErrServiceWorkerAssignmentMigrating) || errors.Is(steerErr, ErrServiceWorkerAssignmentRevoked) || errors.Is(steerErr, ErrServiceWorkerAssignmentConflict) {
			return s.store.messages.FailOperatorMessageClaim(ctx, row.ID, s.workerID, steerErr.Error())
		}
		return releaseOperatorMessageAdmission(ctx, s, row, steerErr, time.Second)
	}

	runID := ""
	answeredInput, answerErr := s.steeringAnsweredInput(ctx, row.Thread, key)
	if answerErr != nil {
		return releaseOperatorMessageAdmission(ctx, s, row, answerErr, time.Second)
	}
	if answeredInput {
		runID, err = s.EnqueueContinuation(ctx, row.Task, row.Thread)
		if err != nil {
			// The steering write is durable and retried idempotently; a lost
			// continuation admission answer can at worst produce one extra
			// continuation-only run, never a second copy of operator text.
			return releaseOperatorMessageAdmission(ctx, s, row, err, time.Second)
		}
	}
	if runID != "" {
		return s.store.messages.MarkOperatorMessageAdmitted(ctx, row.ID, s.workerID, runID)
	}
	return s.store.messages.MarkOperatorMessageSteered(ctx, row.ID, s.workerID)
}

// operatorMessageThreadActive treats every non-terminal operational run for
// the same workspace as a barrier. This is intentionally broader than exact
// thread equality: coder forks share one mutable checkout and workspace lock,
// so admitting input behind parallel fork work would make chat ordering depend
// on lock acquisition rather than submission order.
func (s *Service) operatorMessageThreadActive(ctx context.Context, row ServiceOperatorMessage) (bool, error) {
	runs, err := s.server.RunsForAgent(ctx, row.Task)
	if err != nil {
		return false, fmt.Errorf("list active runs before operator message admission: %w", err)
	}
	for _, run := range runs {
		switch run.Status {
		// Paused and outcome-unknown rows are not executing invocations. They
		// still block admission through InputReady because the thread is not at
		// an input boundary, but they must not become permanent run-list
		// tombstones: x/serve represents the paused invocation and its later
		// background resume as separate operational runs.
		case "done", "failed", "cancelled", "paused", "outcome_unknown":
			continue
		default:
			return true, nil
		}
	}
	return false, nil
}

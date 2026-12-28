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
	"github.com/threads3/threads3/x/serve"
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
	return s.QueueOperatorMessageWithKey(ctx, task, thread, prompt, operatorPrompt, kind, "")
}

// QueueOperatorMessageWithKey accepts retries of one revision. A receipt
// confirms storage only. It cannot report an external tool's outcome.
func (s *Service) QueueOperatorMessageWithKey(ctx context.Context, task, thread, prompt, operatorPrompt, kind, key string) (ServiceOperatorMessage, error) {
	return s.QueueCheckedRevision(ctx, task, thread, prompt, operatorPrompt, kind, key, nil)
}

// QueueCheckedRevision can condition a new message on the task brief version
// the operator saw. Both prompts already contain the exact reviewed text.
func (s *Service) QueueCheckedRevision(ctx context.Context, task, thread, prompt, operatorPrompt, kind, key string, brief *int64) (ServiceOperatorMessage, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return ServiceOperatorMessage{}, errors.New("service operator message store is unavailable")
	}
	message, created, err := s.store.messages.createCheckedMessage(ctx, task, thread, prompt, operatorPrompt, kind, key, brief)
	if err != nil || !created {
		return message, err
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

// RevisionReceipt never queues work or retries admission. A missing record
// does not exclude a concurrent submission which has not yet committed.
func (s *Service) RevisionReceipt(ctx context.Context, task, key string) (ServiceOperatorMessage, error) {
	if key == "" || task == "" || s == nil || s.store == nil || s.store.messages == nil {
		return ServiceOperatorMessage{}, errors.New("revision receipt unavailable")
	}
	row, err := s.store.messages.OperatorMessage(ctx, RevisionMessageID(task, key))
	if err != nil {
		return ServiceOperatorMessage{}, err
	}
	if row.Task != task {
		return ServiceOperatorMessage{}, ErrRevisionKeyConflict
	}
	return row, nil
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
	} else if err != nil {
		return err
	} else if !ready {
		// A thread with no unresolved awaits or effects and no active run is an
		// interrupted mid-turn workflow: for example a steering continuation was
		// cancelled after its input answer became durable, or a worker died after
		// the queue row reached a terminal state. Without recovery, every later
		// queued message would wait forever behind a turn nothing can resume.
		// Publishing a continuation-only run is safe exactly-once work because
		// it carries no user input; duplicate recovery merely costs one bounded
		// run that pauses at the next input wait.
		if recovered, recoverErr := s.recoverInterruptedIdleThread(ctx, row); recoverErr != nil {
			return recoverErr
		} else if recovered {
			return nil
		}
		return nil
	}
	if err := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); err != nil {
		return err
	}
	runID, enqueueErr := s.enqueuePromptWithKey(ctx, row.Task, row.Thread, row.Prompt, "operator-message/"+row.ID, row.handoffEntries()...)
	return finishOperatorMessageEnqueueAdmission(ctx, s, row, runID, enqueueErr)
}

// recoverInterruptedIdleThread publishes continuation-only recovery when the
// row's thread is interrupted in the middle of a turn with nothing left to
// drive it. The active-run check is intentionally the same broad workspace
// barrier used for admission: a fork executing in the shared checkout counts
// as progress even when this exact thread is idle.
func (s *Service) recoverInterruptedIdleThread(ctx context.Context, row ServiceOperatorMessage) (bool, error) {
	active, err := s.operatorMessageThreadActive(ctx, row)
	if err != nil || active {
		return false, err
	}
	state, err := readThread(ctx, s.store.Threads, row.Thread)
	if err != nil {
		return false, err
	}
	if state.empty || len(state.awaits) != 0 || len(state.effects) != 0 {
		return false, nil
	}
	_, err = s.EnqueueContinuation(ctx, row.Task, row.Thread)
	if err != nil {
		return false, err
	}
	return true, nil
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
	key := "operator-message/" + row.ID

	// Cross-path retry safety is checked before any state-dependent decision:
	// an outcome-unknown first attempt may already have made the instruction
	// durable through the inbox, an input-wait answer, or the keyed fallback
	// queue. The framework deduplicates within each path but not across them,
	// so the retry must not choose a second delivery path for the same bytes.
	written, writtenErr := s.steeringWrittenInThread(ctx, row.Thread, key)
	if writtenErr != nil && !errors.Is(writtenErr, log.ErrNotFound) {
		return writtenErr
	}
	if written {
		if err := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); err != nil {
			return err
		}
		return s.finishSteeringWriteAdmission(ctx, row, key)
	}

	// Probe the input boundary before claiming exactly like the input lane:
	// the read does not mutate anything, so a transient storage error must not
	// consume the operator's cancel/edit window by incrementing attempt_count.
	ready, readyErr := s.InputReady(ctx, row.Thread)
	if errors.Is(readyErr, log.ErrNotFound) || errors.Is(readyErr, ErrServiceThreadNotFound) {
		// A steering row can be submitted just as the opening run is cancelled
		// before startup. Treat it as the next operator input rather than
		// dropping operator intent merely because no current turn ever existed.
		ready = true
	} else if readyErr != nil {
		return readyErr
	}
	if ready {
		// A thread can sit at its input wait while an earlier keyed-input run
		// is still queued: the input is not written until that run executes.
		// Admitting fallback input now would make the later run hit a state
		// conflict instead of waiting for its turn boundary, so wait for the
		// earlier run exactly like the input lane does. Once it starts, this
		// row either steers the new turn or queues behind it honestly.
		active, activeErr := s.operatorMessageThreadActive(ctx, row)
		if activeErr != nil {
			return activeErr
		}
		if active {
			return nil
		}
		// Fallback input routes through the shared queue rather than executing
		// locally, so a non-owner worker may legitimately publish it — but it
		// must not consume the attempt when the assignment already belongs to
		// another placement. Otherwise every non-owner scan would permanently
		// fail rows that only the owning worker can admit. Migration is
		// transient: the target owner picks the row up after completion.
		if elsewhere, routeErr := s.steeringFallbackOwnedElsewhere(ctx, row.Task); routeErr != nil {
			return routeErr
		} else if elsewhere {
			return nil
		}
		if err := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); err != nil {
			return err
		}
		// The last live model step can commit this key between the first
		// evidence read and InputReady. Check again under the admission
		// claim before changing paths to a new keyed input.
		recorded, checkErr := s.steeringWrittenInThread(ctx, row.Thread, key)
		if checkErr != nil && !errors.Is(checkErr, log.ErrNotFound) {
			return releaseOperatorMessageAdmission(ctx, s, row, checkErr, time.Second)
		}
		if recorded {
			return s.finishSteeringWriteAdmission(ctx, row, key)
		}
		runID, enqueueErr := s.EnqueuePromptWithKey(ctx, row.Task, row.Thread, row.Prompt, key)
		if enqueueErr != nil && (errors.Is(enqueueErr, ErrServiceWorkerAssignmentConflict) || errors.Is(enqueueErr, ErrServiceWorkerAssignmentMigrating)) {
			// The assignment raced to another placement after the precheck.
			// Release rather than fail: this is a routing race, not a bad row.
			return releaseOperatorMessageAdmission(ctx, s, row, enqueueErr, time.Second)
		}
		return finishOperatorMessageEnqueueAdmission(ctx, s, row, runID, enqueueErr)
	}

	// The live worker owns the thread writer throughout a turn. It polls
	// queued guidance before each new model request. Trying to open another
	// writer here would stall the HTTP acknowledgment and block other tasks.
	// Paused or interrupted invocations still need the direct write below.
	if active, err := s.operatorMessageThreadActive(ctx, row); err != nil || active {
		return err
	}

	// Routing ownership is a per-placement property, so check it before
	// claiming. A worker outside the owning placement must skip the row
	// silently: permanently failing it here would deny the owning worker its
	// only attempt in a shared-SQL deployment. Migration-in-progress is
	// transient for the same reason; after completion the target owner admits.
	// Revoked assignments have no owner at all, so those rows fail honestly
	// instead of retrying forever.
	if routeErr := s.validateSteeringRoute(ctx, row.Task); routeErr != nil {
		switch {
		case errors.Is(routeErr, ErrServiceSteeringRemoteWorkspace), errors.Is(routeErr, ErrServiceWorkerAssignmentMigrating):
			return nil
		case errors.Is(routeErr, ErrServiceStoreConfigChanged):
			// This process is stale; the reloaded service scans the same table.
			return nil
		case errors.Is(routeErr, ErrServiceWorkerAssignmentNotFound), errors.Is(routeErr, ErrServiceWorkerAssignmentRevoked), errors.Is(routeErr, ErrServiceWorkerAssignmentConflict):
			// Missing assignments (legacy threads without any prior queue
			// admission) and revoked/conflicted routing have no owner that could
			// ever succeed. Those rows fail honestly instead of retrying forever.
			if claimErr := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); claimErr != nil {
				return claimErr
			}
			return s.store.messages.FailOperatorMessageClaim(ctx, row.ID, s.workerID, routeErr.Error())
		default:
			// Everything else is local readiness or backend evidence rather
			// than a routing verdict: for example this process may transiently
			// fail to reload its store fingerprint before it can even determine
			// ownership. Leave the row unclaimed so this worker (or a healthy
			// owner in a shared-SQL deployment) retries on a later scan.
			return routeErr
		}
	}

	if err := s.store.messages.ClaimOperatorMessage(ctx, row, s.workerID, serviceOperatorMessageClaimLease); err != nil {
		return err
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
		if errors.Is(steerErr, ErrServiceSteeringRemoteWorkspace) || errors.Is(steerErr, ErrServiceWorkerAssignmentMigrating) || errors.Is(steerErr, ErrServiceStoreConfigChanged) {
			// Routing moved after the pre-claim validation. The row is not
			// bad: release it so the worker that owns the new placement (or
			// this one after migration abort/reload) can admit it later.
			return releaseOperatorMessageAdmission(ctx, s, row, steerErr, time.Second)
		}
		if errors.Is(steerErr, schema.CodeStateConflict) || errors.Is(steerErr, ErrServiceWorkerAssignmentNotFound) || errors.Is(steerErr, ErrServiceWorkerAssignmentRevoked) || errors.Is(steerErr, ErrServiceWorkerAssignmentConflict) {
			return s.store.messages.FailOperatorMessageClaim(ctx, row.ID, s.workerID, steerErr.Error())
		}
		return releaseOperatorMessageAdmission(ctx, s, row, steerErr, time.Second)
	}
	return s.finishSteeringWriteAdmission(ctx, row, key)
}

// steeringFallbackOwnedElsewhere reports whether a durable assignment already
// places the task outside this execution domain (or in the migrating limbo
// between domains). First-use unassigned threads return false deliberately:
// x/serve creates that assignment transactionally inside the enqueue itself.
func (s *Service) steeringFallbackOwnedElsewhere(ctx context.Context, task string) (bool, error) {
	assignments, err := s.workerAssignments()
	if err != nil {
		if errors.Is(err, ErrServiceWorkerAssignmentUnavailable) {
			// A queue without lifecycle support is the single-placement embedded
			// shape; there is no other owner the row could belong to.
			return false, nil
		}
		return false, err
	}
	assignment, err := assignments.WorkerAssignment(ctx, task)
	if errors.Is(err, serve.ErrWorkerAssignmentNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case assignment.State == serve.SQLWorkerAssignmentMigrating:
		return true, nil
	case assignment.State == serve.SQLWorkerAssignmentActive && assignment.Placement != "" && assignment.Placement != s.store.placementKey:
		return true, nil
	default:
		return false, nil
	}
}

// finishSteeringWriteAdmission completes the lifecycle after the steering
// bytes are durable in the thread, whether this process just wrote them or a
// retry found their evidence. A direct write that answered the input wait
// always needs continuation because the unwinding invocation does not consume
// it; inbox guidance in an interrupted workflow (no awaits, no effects, no
// active run) needs continuation too, because nothing else remains to drive
// the execution that would consume it. Paused approvals keep their ordinary
// operator-driven resume path and must not be hidden behind an empty run.
func (s *Service) finishSteeringWriteAdmission(ctx context.Context, row ServiceOperatorMessage, key string) error {
	runID := ""
	answeredInput, answerErr := s.steeringAnsweredInput(ctx, row.Thread, key)
	if answerErr != nil {
		return releaseOperatorMessageAdmission(ctx, s, row, answerErr, time.Second)
	}
	needsContinuation := answeredInput
	if !needsContinuation {
		active, activeErr := s.operatorMessageThreadActive(ctx, row)
		if activeErr != nil {
			return releaseOperatorMessageAdmission(ctx, s, row, activeErr, time.Second)
		}
		if !active {
			state, stateErr := readThread(ctx, s.store.Threads, row.Thread)
			if stateErr != nil {
				return releaseOperatorMessageAdmission(ctx, s, row, stateErr, time.Second)
			}
			needsContinuation = !state.empty && len(state.awaits) == 0 && len(state.effects) == 0
		}
	}
	if needsContinuation {
		var err error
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

package t3

import (
	"context"
	"errors"
	"fmt"

	"github.com/threads3/threads3/log"
)

var errApprovalModeLegacyThread = errors.New("approval mode cannot be changed for sessions created before policy decisions were journaled")

// ApprovalModeChangeSupported reports whether replacing an agent construction
// with a different approval mode can preserve the thread's historical policy
// decisions. Durable agent version 2 journals those decisions, so replaying
// old work under a new policy cannot execute or re-ask already decided calls.
// Threads written before that compatibility marker contain no authoritative
// record of which decisions were made under which mode; changing policy there
// would silently reinterpret history, so hosts must fail closed.
//
// The change identifier is a durable wire-format compatibility constant owned
// by threads3's internal agent runtime. coder cannot import that internal
// package across the Go internal boundary, and the exact threads3 revision is
// pinned for every coder build, so the literal is duplicated here in the same
// way workspace backend literals are duplicated at the lower record layer. If
// threads3 changes the compatibility wire format, the pinned dependency update
// must re-check this predicate rather than treating it as a random string.
func ApprovalModeChangeSupported(ctx context.Context, store log.Store, thread string) error {
	if store == nil {
		return errors.New("approval mode compatibility requires a thread store")
	}
	if thread == "" {
		return errors.New("approval mode compatibility requires a thread")
	}
	h, err := store.Open(ctx, thread, log.ReadOnly)
	if errors.Is(err, log.ErrNotFound) {
		// A service may assign the stable thread id before the first worker
		// construction creates its log. Absence of the log is therefore the
		// same empty-history case as an opened zero-entry thread: no prior
		// policy decision can be reinterpreted. If construction wins the race
		// before the mode record commits, that construction honestly belongs
		// to the older mode by the next-construction contract.
		return nil
	}
	if err != nil {
		return fmt.Errorf("open approval mode compatibility thread: %w", err)
	}
	entries, readErr := log.All(ctx, h)
	closeErr := h.Close()
	if readErr != nil {
		return fmt.Errorf("read approval mode compatibility thread: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close approval mode compatibility thread: %w", closeErr)
	}
	for _, entry := range entries {
		if !log.VersionChange.Is(entry) {
			continue
		}
		version, err := log.VersionChange.Decode(entry)
		if err != nil {
			return fmt.Errorf("decode approval mode compatibility marker: %w", err)
		}
		if version.ChangeID == "agent-tool-chain" && version.Version == 2 {
			return nil
		}
	}
	if len(entries) == 0 {
		// No historical decision exists yet. This is the same boundary the
		// interactive shell uses before the first prompt: constructing the
		// first agent under either mode cannot reinterpret prior approvals.
		return nil
	}
	return errApprovalModeLegacyThread
}

// ApprovalModeLegacy reports that a thread predates journaled policy decisions.
func ApprovalModeLegacy(err error) bool {
	return errors.Is(err, errApprovalModeLegacyThread)
}

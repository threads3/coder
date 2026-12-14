package t3

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/threads3/threads3/log"
)

func TestApprovalModeChangeSupported(t *testing.T) {
	store := log.NewMemory()
	if err := ApprovalModeChangeSupported(t.Context(), store, "missing"); err != nil {
		t.Fatalf("not-yet-created thread should be switchable: %v", err)
	}

	empty, err := store.Create(t.Context(), log.Header{ID: "empty"})
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ApprovalModeChangeSupported(t.Context(), store, "empty"); err != nil {
		t.Fatalf("empty thread should be switchable: %v", err)
	}

	legacy, err := store.Create(t.Context(), log.Header{ID: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	_, appendErr := legacy.Append(t.Context(), log.Step.MustNew(log.StepData{Key: "input#1", Result: json.RawMessage(`1`)}))
	if err := errors.Join(appendErr, legacy.Close()); err != nil {
		t.Fatal(err)
	}
	if err := ApprovalModeChangeSupported(t.Context(), store, "legacy"); !ApprovalModeLegacy(err) {
		t.Fatalf("legacy thread error = %v", err)
	}

	modern, err := store.Create(t.Context(), log.Header{ID: "modern"})
	if err != nil {
		t.Fatal(err)
	}
	_, appendErr = modern.Append(t.Context(),
		log.VersionChange.MustNew(log.VersionData{ChangeID: "agent-tool-chain", Min: 1, Max: 2, Version: 2}),
		log.Step.MustNew(log.StepData{Key: "input#1", Result: json.RawMessage(`1`)}),
	)
	if err := errors.Join(appendErr, modern.Close()); err != nil {
		t.Fatal(err)
	}
	if err := ApprovalModeChangeSupported(t.Context(), store, "modern"); err != nil {
		t.Fatalf("modern thread should be switchable: %v", err)
	}
}

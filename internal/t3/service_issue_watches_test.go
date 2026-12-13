package t3

import (
	"errors"
	"path/filepath"
	"testing"
)

func testIssueWatchTemplate() ServiceProvisionSpec {
	return ServiceProvisionSpec{
		Version:      1,
		SourceKind:   ServiceProvisionSourceClone,
		Source:       "https://github.com/threads3/coder.git",
		Model:        "deepseek-chat",
		ApprovalMode: "ask",
	}
}

func testIssueWatch() ServiceIssueWatch {
	return ServiceIssueWatch{
		ID:              "watch-test",
		State:           ServiceIssueWatchEnabled,
		Owner:           "threads3",
		Repo:            "coder",
		Label:           "coder",
		TargetPlacement: "coder-exec-target",
		Template:        testIssueWatchTemplate(),
	}
}

func testIssueIntake(task string, number int) ServiceIssueIntake {
	return ServiceIssueIntake{
		Key:           ServiceIssueIntakeKey(int64(1000 + number)),
		Owner:         "threads3",
		Repo:          "coder",
		Number:        number,
		IssueID:       int64(1000 + number),
		WatchID:       "watch-test",
		WatchRevision: 1,
		Task:          task,
		IssueURL:      "https://github.com/threads3/coder/issues/1",
		IssueTitle:    "Fix cache",
	}
}

// TestServiceIssueWatchLifecycle pins operator lifecycle boundaries. Pause and
// resume are durable because automation must survive process restart in the
// exact state the operator chose; deletion requires pause so removing a row is
// never a stealthy way to mutate currently active polling intent.
func TestServiceIssueWatchLifecycle(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	created, err := store.CreateServiceIssueWatch(ctx, testIssueWatch())
	if err != nil || created.State != ServiceIssueWatchEnabled || created.Revision != 1 {
		t.Fatalf("create watch = %+v, %v", created, err)
	}
	watches, err := store.ListServiceIssueWatches(ctx)
	if err != nil || len(watches) != 1 || watches[0].Template.Source != testIssueWatchTemplate().Source {
		t.Fatalf("list watches = %+v, %v", watches, err)
	}
	if err := store.RecordServiceIssueWatchPoll(ctx, created.ID, errors.New("github unavailable")); err != nil {
		t.Fatal(err)
	}
	errored, err := store.ServiceIssueWatch(ctx, created.ID)
	if err != nil || errored.Error == "" || errored.LastPollAt.IsZero() {
		t.Fatalf("errored watch = %+v, %v", errored, err)
	}
	if err := store.DeleteServiceIssueWatch(ctx, created.ID); !errors.Is(err, ErrServiceIssueWatchConflict) {
		t.Fatalf("delete enabled watch error = %v", err)
	}
	paused, err := store.SetServiceIssueWatchState(ctx, created.ID, ServiceIssueWatchPaused)
	if err != nil || paused.State != ServiceIssueWatchPaused || paused.Revision <= created.Revision {
		t.Fatalf("pause watch = %+v, %v", paused, err)
	}
	if err := store.DeleteServiceIssueWatch(ctx, created.ID); err != nil {
		t.Fatalf("delete paused watch: %v", err)
	}
	if _, err := store.ServiceIssueWatch(ctx, created.ID); !errors.Is(err, ErrServiceIssueWatchNotFound) {
		t.Fatalf("deleted watch error = %v", err)
	}
}

// TestServiceIssueProvisionDedupe pins the exactly-once intake admission edge.
// GitHub polling is at-least-once, so a repeated page result or a duplicate
// watch must converge on the first task/provision generation instead of
// allocating a second remote checkout for the same issue identity.
func TestServiceIssueProvisionDedupe(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	if _, err := store.CreateServiceIssueWatch(ctx, testIssueWatch()); err != nil {
		t.Fatal(err)
	}

	spec := testProvisionSpec()
	spec.SourceKind = ServiceProvisionSourceClone
	spec.Source = "https://github.com/threads3/coder.git"
	spec.Prompt = "implement issue one"
	started, created, err := store.StartServiceProvisionForIssue(ctx, "task-issue-1", "coder-exec-target", spec, testIssueIntake("task-issue-1", 1))
	if err != nil || !created || started.State != ServiceProvisionPending {
		t.Fatalf("start issue provision = %+v %v %v", started, created, err)
	}
	spec.Prompt = "a repeated poll must not replace the first prompt"
	duplicate, created, err := store.StartServiceProvisionForIssue(ctx, "task-issue-duplicate", "coder-exec-target", spec, testIssueIntake("task-issue-duplicate", 1))
	if err != nil || created || duplicate.Task != "" {
		t.Fatalf("duplicate issue provision = %+v %v %v", duplicate, created, err)
	}
	if _, err := store.ServiceProvision(ctx, "task-issue-duplicate"); !errors.Is(err, ErrServiceProvisionNotFound) {
		t.Fatalf("duplicate task unexpectedly exists: %v", err)
	}
	rows, err := store.ListServiceIssueIntakes(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Task != "task-issue-1" {
		t.Fatalf("issue intakes = %+v, %v", rows, err)
	}
}

// TestServiceIssueTemplateRejectsPrefilledInput protects the authority split:
// the watch is automation configuration, while the fetched issue snapshot is
// task input. Allowing either in template JSON would let a stale or corrupt
// config row silently override the exact issue that triggered provisioning.
func TestServiceIssueTemplateRejectsPrefilledInput(t *testing.T) {
	watch := testIssueWatch()
	watch.Template.Prompt = "stale prompt"
	if err := validateServiceIssueWatch(watch); err == nil {
		t.Fatal("prefilled prompt template accepted")
	}
}

// TestServiceIssueAdmissionHonorsPausedWatch pins the ordering guarantee that
// matters to operators: once pause has committed, a poller working from an
// older enabled snapshot cannot still admit new issue input. Existing rows are
// deliberately unaffected; this boundary controls only new admissions.
func TestServiceIssueAdmissionHonorsPausedWatch(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.CreateServiceIssueWatch(ctx, testIssueWatch()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetServiceIssueWatchState(ctx, "watch-test", ServiceIssueWatchPaused); err != nil {
		t.Fatal(err)
	}
	spec := testProvisionSpec()
	spec.SourceKind = ServiceProvisionSourceClone
	spec.Source = "https://github.com/threads3/coder.git"
	if _, created, err := store.StartServiceProvisionForIssue(ctx, "task-paused", "coder-exec-target", spec, testIssueIntake("task-paused", 2)); !errors.Is(err, ErrServiceIssueWatchConflict) || created {
		t.Fatalf("paused admission = %v %v", created, err)
	}
	if _, err := store.ServiceProvision(ctx, "task-paused"); !errors.Is(err, ErrServiceProvisionNotFound) {
		t.Fatalf("paused admission created provision: %v", err)
	}
}

// TestServiceIssueAdmissionRejectsStaleWatchRevision reproduces the operator
// control race behind the lifecycle critical section: a poll can snapshot an
// enabled watch, the operator can pause and resume it, and label state can
// change in between. Admission from that old snapshot must fail even though
// the current row is enabled again.
func TestServiceIssueAdmissionRejectsStaleWatchRevision(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.CreateServiceIssueWatch(ctx, testIssueWatch()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetServiceIssueWatchState(ctx, "watch-test", ServiceIssueWatchPaused); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetServiceIssueWatchState(ctx, "watch-test", ServiceIssueWatchEnabled); err != nil {
		t.Fatal(err)
	}
	spec := testProvisionSpec()
	spec.SourceKind = ServiceProvisionSourceClone
	spec.Source = "https://github.com/threads3/coder.git"
	if _, created, err := store.StartServiceProvisionForIssue(ctx, "task-stale", "coder-exec-target", spec, testIssueIntake("task-stale", 44)); !errors.Is(err, ErrServiceIssueWatchConflict) || created {
		t.Fatalf("stale snapshot admission = %v %v", created, err)
	}
	if _, err := store.ServiceProvision(ctx, "task-stale"); !errors.Is(err, ErrServiceProvisionNotFound) {
		t.Fatalf("stale snapshot created provision: %v", err)
	}
}

// TestServiceIssueRenameKeepsDedupe reproduces repository rename automation:
// owner/repo spelling changes while GitHub's issue object ID remains stable.
// The second spelling must converge on the original task rather than cloning
// and executing the same issue again.
func TestServiceIssueRenameKeepsDedupe(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.CreateServiceIssueWatch(ctx, testIssueWatch()); err != nil {
		t.Fatal(err)
	}
	spec := testProvisionSpec()
	spec.SourceKind = ServiceProvisionSourceClone
	spec.Source = "https://github.com/threads3/coder.git"
	first := testIssueIntake("task-before-rename", 7)
	if _, created, err := store.StartServiceProvisionForIssue(ctx, first.Task, "coder-exec-target", spec, first); err != nil || !created {
		t.Fatalf("first issue admission created=%v err=%v", created, err)
	}
	renamed := testIssueIntake("task-after-rename", 7)
	renamed.Owner = "threads3"
	renamed.Repo = "coder-renamed"
	if _, created, err := store.StartServiceProvisionForIssue(ctx, renamed.Task, "coder-exec-target", spec, renamed); err != nil || created {
		t.Fatalf("renamed issue admission created=%v err=%v", created, err)
	}
	if _, err := store.ServiceProvision(ctx, renamed.Task); !errors.Is(err, ErrServiceProvisionNotFound) {
		t.Fatalf("renamed duplicate created provision: %v", err)
	}
}

func TestServiceIssueIntakeKeyUsesImmutableIssueID(t *testing.T) {
	key := ServiceIssueIntakeKey(7)
	if len(key) != 64 || key == ServiceIssueIntakeKey(8) {
		t.Fatal("immutable issue object IDs produced incorrect dedupe keys")
	}
}

// TestServiceIssueProvisionConcurrentDedupe exercises the cross-control-plane
// race directly rather than relying only on logical reasoning about the SQL
// transaction. Every loser must observe duplicate intent without creating its
// preallocated provision row; the winner's prompt remains the sole authority.
func TestServiceIssueProvisionConcurrentDedupe(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.CreateServiceIssueWatch(ctx, testIssueWatch()); err != nil {
		t.Fatal(err)
	}
	spec := testProvisionSpec()
	spec.SourceKind = ServiceProvisionSourceClone
	spec.Source = "https://github.com/threads3/coder.git"
	const racers = 8
	created := make(chan bool, racers)
	errs := make(chan error, racers)
	for i := range racers {
		go func(i int) {
			task := "task-race-" + string(rune('a'+i))
			intake := testIssueIntake(task, 9)
			_, won, err := store.StartServiceProvisionForIssue(ctx, task, "coder-exec-target", spec, intake)
			created <- won
			errs <- err
		}(i)
	}
	wins := 0
	for range racers {
		if err := <-errs; err != nil {
			t.Errorf("concurrent issue admission: %v", err)
		}
		if <-created {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent issue admissions won %d times", wins)
	}
	provisions, err := store.ListServiceProvisions(ctx)
	if err != nil || len(provisions) != 1 {
		t.Fatalf("provisions after concurrent dedupe = %+v, %v", provisions, err)
	}
}

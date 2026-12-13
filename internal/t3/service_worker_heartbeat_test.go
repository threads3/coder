package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/threads3/threads3/x/serve"
)

func TestWorkerHeartbeatSnapshotDegradesOversizedInventory(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "heartbeat-overflow-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	factory := func(context.Context) (serve.Agent, error) {
		return nil, errors.New("test factory must not be constructed")
	}
	for i := 0; i < 1025; i++ {
		service.registry.RegisterInfo(serve.AgentInfo{Name: fmt.Sprintf("task-%04d", i)}, factory)
	}
	snapshot, omitted := service.workerHeartbeatSnapshot(t.Context())
	if len(snapshot.Agents) != serviceWorkerHeartbeatMaxAgents || omitted != 1 {
		t.Fatalf("heartbeat degradation kept %d agents and omitted %d", len(snapshot.Agents), omitted)
	}
	if snapshot.Agents[0].Name != "task-0000" || snapshot.Agents[len(snapshot.Agents)-1].Name != "task-1023" {
		t.Fatalf("heartbeat degradation was not the deterministic lexicographic prefix: %+v", snapshot.Agents)
	}
	if err := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	}).HeartbeatWorker(t.Context(), "worker-overflow", snapshot); err != nil {
		t.Fatalf("oversized inventory heartbeat was rejected entirely: %v", err)
	}
}

type orderedHeartbeatQueue struct {
	*serve.SQLQueue
	gate           chan struct{}
	started        chan struct{}
	second         chan struct{}
	secondOnce     sync.Once
	secondRemainNs atomic.Int64
	arm            atomic.Bool
	firstBlocked   atomic.Bool
}

func (q *orderedHeartbeatQueue) HeartbeatWorker(ctx context.Context, workerID string, heartbeat serve.SQLWorkerHeartbeat) error {
	if q.arm.Load() && q.firstBlocked.CompareAndSwap(false, true) {
		close(q.started)
		select {
		case <-q.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	} else if q.firstBlocked.Load() {
		if deadline, ok := ctx.Deadline(); ok {
			q.secondRemainNs.Store(int64(time.Until(deadline)))
		}
		q.secondOnce.Do(func() { close(q.second) })
	}
	return q.SQLQueue.HeartbeatWorker(ctx, workerID, heartbeat)
}

func (q *orderedHeartbeatQueue) RemoveWorker(ctx context.Context, workerID string) error {
	return q.SQLQueue.RemoveWorker(ctx, workerID)
}

// TestHeartbeatPublicationSerializesSnapshotAndWrite pins the migration
// cutover race that produced a stale root thread in CI: a background heartbeat
// can build its snapshot before metadata is refreshed but write after the
// synchronous refresh unless snapshot construction and the SQL upsert are one
// critical section.
func TestHeartbeatPublicationSerializesSnapshotAndWrite(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	gated := &orderedHeartbeatQueue{
		SQLQueue: store.Queue.(*serve.SQLQueue),
		gate:     make(chan struct{}),
		started:  make(chan struct{}),
		second:   make(chan struct{}),
	}
	store.Queue = gated
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "heartbeat-order-test", WorkerHeartbeatInterval: time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	// Let NewService's initial asynchronous heartbeat finish before arming the
	// deterministic gate; the test wants the next publication to be the stale one.
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := service.WorkerDirectory(ctx)
		if err == nil {
			for _, entry := range entries {
				if entry.ID == service.workerID {
					goto initialHeartbeatVisible
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("initial heartbeat row did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
initialHeartbeatVisible:
	workdir := t.TempDir()
	const agent = "task-heartbeat-order"
	thread := ServiceThreadID(agent)
	if err := service.RegisterWorkspace(ServiceWorkspace{
		Name:   agent,
		Config: Config{Workdir: workdir},
		Metadata: map[string]string{
			ServiceWorkspaceMetadataThread:    thread,
			ServiceWorkspaceMetadataWorkspace: workdir,
		},
		Lock: func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}); err != nil {
		t.Fatal(err)
	}
	service.NoteWorkspaceScan([]string{agent})
	gated.arm.Store(true)
	backgroundDone := make(chan struct{})
	go func() {
		service.publishWorkerHeartbeat(ctx, gated)
		close(backgroundDone)
	}()
	select {
	case <-gated.started:
	case <-time.After(2 * time.Second):
		t.Fatal("gated background heartbeat did not start")
	}
	if err := service.UpdateWorkspaceMetadata(agent, map[string]string{
		ServiceWorkspaceMetadataThread:       thread,
		ServiceWorkspaceMetadataWorkspace:    workdir,
		ServiceWorkspaceMetadataActiveThread: thread + "-fork",
	}); err != nil {
		t.Fatal(err)
	}
	synchronousDone := make(chan error, 1)
	go func() { synchronousDone <- service.PublishWorkerHeartbeatNow(ctx) }()
	select {
	case <-gated.second:
		t.Fatal("synchronous heartbeat entered the store while a stale snapshot write was blocked")
	case <-time.After(30 * time.Millisecond):
	}
	close(gated.gate)
	if err := <-synchronousDone; err != nil {
		t.Fatalf("synchronous heartbeat: %v", err)
	}
	<-backgroundDone
	entries, err := service.WorkerDirectory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.ID != service.workerID {
			continue
		}
		for _, capability := range entry.Agents {
			if capability.Name != agent {
				continue
			}
			metadata := map[string]string{}
			if err := json.Unmarshal(capability.Metadata, &metadata); err != nil {
				t.Fatal(err)
			}
			if got := ServiceWorkspaceRoutingThread(metadata); got != thread+"-fork" {
				t.Fatalf("final heartbeat routing thread %q, want fork %q", got, thread+"-fork")
			}
			return
		}
	}
	t.Fatalf("heartbeat capability missing after ordered publications: %+v", entries)
}

// TestHeartbeatLockWaitDoesNotConsumePublishTimeout reproduces the migration
// cutover contention case: a periodic publication is already inside a slow SQL
// write when the synchronous cutover publication arrives. Waiting for that
// older writer must not consume the synchronous writer's own SQL timeout,
// because the newer snapshot can still be published quickly once ordering is
// established.
func TestHeartbeatLockWaitDoesNotConsumePublishTimeout(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	gated := &orderedHeartbeatQueue{
		SQLQueue: store.Queue.(*serve.SQLQueue),
		gate:     make(chan struct{}),
		started:  make(chan struct{}),
		second:   make(chan struct{}),
	}
	store.Queue = gated
	service, err := NewService(ServiceConfig{
		Store:                   store,
		Workers:                 1,
		Token:                   "heartbeat-timeout-test",
		WorkerHeartbeatInterval: time.Hour,
		WorkerHeartbeatTimeout:  time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := service.WorkerDirectory(ctx)
		if err == nil {
			for _, entry := range entries {
				if entry.ID == service.workerID {
					goto initialHeartbeatVisible
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("initial heartbeat row did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
initialHeartbeatVisible:
	gated.arm.Store(true)
	backgroundDone := make(chan struct{})
	go func() {
		service.publishWorkerHeartbeat(ctx, gated)
		close(backgroundDone)
	}()
	select {
	case <-gated.started:
	case <-time.After(2 * time.Second):
		t.Fatal("gated background heartbeat did not start")
	}
	synchronousDone := make(chan error, 1)
	go func() { synchronousDone <- service.PublishWorkerHeartbeatNow(ctx) }()
	// Keep the older writer in the critical section long enough that a budget
	// started before lock acquisition would be visibly impaired. The exact
	// assertion uses the deadline observed by the second SQL call rather than a
	// small wall-clock timeout: otherwise a correctly serialized writer can still
	// fail on a heavily loaded CI runner before it gets its first SQL slice.
	time.Sleep(300 * time.Millisecond)
	close(gated.gate)
	<-backgroundDone
	if err := <-synchronousDone; err != nil {
		t.Fatalf("synchronous heartbeat consumed its SQL timeout while waiting for publication ordering: %v", err)
	}
	remaining := time.Duration(gated.secondRemainNs.Load())
	if remaining < 800*time.Millisecond {
		t.Fatalf("synchronous heartbeat entered SQL with only %v of its %v budget after publication ordering", remaining, time.Second)
	}
}

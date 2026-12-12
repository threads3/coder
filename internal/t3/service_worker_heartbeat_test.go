package t3

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/threads3/threads3/x/serve"
)

func TestWorkerHeartbeatSnapshotDegradesOversizedInventory(t *testing.T) {
	state := t.TempDir()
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

package multiagent

import (
	"context"
	"testing"

	"github.com/wuxujun/ai-agent/internal/types"
)

// TestRunBatchParallel_CancelledContextSkipsResearcher verifies that steps
// skipped because the context was already cancelled never reach the
// researcher and are flagged as failed.
func TestRunBatchParallel_CancelledContextSkipsResearcher(t *testing.T) {
	mr := &parallelMockResearcher{}
	c := &Coordinator{Researcher: mr}
	task := &types.Task{ID: "cancelled", ToolBudget: 5}
	batch := []ResearchStep{
		{ID: "s1", Action: "read_file"},
		{ID: "s2", Action: "read_file"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	evidence, anyFailed := c.runBatchParallel(ctx, task, batch)

	if got := mr.calls.Load(); got != 0 {
		t.Fatalf("expected no researcher calls after cancellation, got %d", got)
	}
	if len(evidence) != 0 {
		t.Fatalf("expected no evidence, got %+v", evidence)
	}
	if !anyFailed {
		t.Error("expected skipped steps to be flagged as failed")
	}
}

// TestRunBatchParallel_EventCallbackSeesRunningStatus verifies subscribers are
// notified after the status update, not with the stale pre-batch status.
func TestRunBatchParallel_EventCallbackSeesRunningStatus(t *testing.T) {
	var observed types.TaskStatus
	c := &Coordinator{
		Researcher:    &parallelMockResearcher{},
		EventCallback: func(_ string, status types.TaskStatus) { observed = status },
	}
	task := &types.Task{ID: "status", ToolBudget: 2, Status: types.StatusCreated}

	c.runBatchParallel(context.Background(), task, []ResearchStep{{ID: "s1", Action: "read_file"}})

	if observed != types.StatusRunning {
		t.Fatalf("expected callback to observe %q, got %q", types.StatusRunning, observed)
	}
}

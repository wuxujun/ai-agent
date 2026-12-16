package multiagent

import (
	"context"
	"testing"

	"github.com/wuxujun/ai-agent/internal/types"
)

// vetoFailingExecutor always reports a failed step so the research phase
// triggers an execution replan.
type vetoFailingExecutor struct{ calls int }

func (e *vetoFailingExecutor) Execute(context.Context, string, ResearchStep) (*StepEvidence, error) {
	e.calls++
	return &StepEvidence{StepID: "step-1", Action: "read_file", Observation: "input unavailable", Failed: true}, nil
}

// Regression for the critic-veto bypass: once the critic rejects the recovery
// plan, the task must stay FAILED, Run must return an error, and neither the
// verifier nor adaptive depth may resurrect it.
func TestCoordinatorCriticRejectedRecoveryPlanStopsWorkflow(t *testing.T) {
	configureMultiAgentSelectionTest(t, "software_reviewed", RuntimeLegacy, 0)
	// Approve the initial plan only; every later review rejects.
	critic := &convergenceCritic{approvals: []bool{true}}
	executor := &vetoFailingExecutor{}
	verifier := &finalizingVerifier{}
	c := &Coordinator{
		Planner:            reviewedPlanner{},
		PlanCritic:         critic,
		Executor:           executor,
		FinalVerifier:      verifier,
		SuspendForApproval: approveAll,
	}
	task := &types.Task{ID: "critic-veto", Goal: "inspect local result", Workspace: t.TempDir(), Status: types.StatusCreated, MaxSteps: 8, ToolBudget: 4}

	err := c.Run(context.Background(), task)
	if err == nil {
		t.Fatal("Run returned nil after the critic rejected the recovery plan")
	}
	if task.Status != types.StatusFailed {
		t.Fatalf("status = %s, want %s", task.Status, types.StatusFailed)
	}
	if verifier.calls != 0 {
		t.Fatalf("verifier ran %d time(s) after critic veto", verifier.calls)
	}
	if executor.calls != 1 {
		t.Fatalf("executor calls = %d, want 1 (no execution after veto)", executor.calls)
	}
	if critic.calls < 2 {
		t.Fatalf("critic calls = %d, recovery plan was never reviewed", critic.calls)
	}
}

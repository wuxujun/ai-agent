package multiagent

import (
	"strconv"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/types"
)

func TestResolveTaskRuntimeCanaryUsesStableTaskBucket(t *testing.T) {
	snapshot := newTeamConfigSnapshot("software", TeamConfig{Runtime: RuntimeLegacy, DAGCanaryPercent: 100})
	task := &types.Task{ID: "canary-task", Goal: "inspect"}

	first := resolveTaskRuntime(task, snapshot, RuntimeLegacy)
	if first.Runtime != RuntimeDAG || first.Source != "canary" || first.Bucket < 0 || first.Bucket > 99 || len(task.Trace) != 1 {
		t.Fatalf("first selection = %+v trace=%+v", first, task.Trace)
	}
	if task.Trace[0].Action != RuntimeSelectionTraceAction || task.Trace[0].Query != string(RuntimeDAG) {
		t.Fatalf("selection trace = %+v", task.Trace[0])
	}

	// A resumed task keeps its persisted runtime even if an operator lowers the
	// percentage while using the explicit use-latest resume policy.
	changed := newTeamConfigSnapshot("software", TeamConfig{Runtime: RuntimeLegacy, DAGCanaryPercent: 0})
	resumed := resolveTaskRuntime(task, changed, RuntimeLegacy)
	if resumed.Runtime != RuntimeDAG || resumed.Bucket != first.Bucket || resumed.Source != "persisted_canary" || len(task.Trace) != 1 {
		t.Fatalf("resumed selection = %+v trace_count=%d", resumed, len(task.Trace))
	}
}

func TestResolveTaskRuntimeCanaryLeavesNonSelectedTaskOnLegacy(t *testing.T) {
	taskID := ""
	for i := 0; i < 1000; i++ {
		candidate := "legacy-task-" + strconv.Itoa(i)
		if stableRuntimeBucket("software", candidate) >= 5 {
			taskID = candidate
			break
		}
	}
	if taskID == "" {
		t.Fatal("failed to find deterministic non-canary task ID")
	}
	snapshot := newTeamConfigSnapshot("software", TeamConfig{Runtime: RuntimeLegacy, DAGCanaryPercent: 5})
	selection := resolveTaskRuntime(&types.Task{ID: taskID}, snapshot, RuntimeLegacy)
	if selection.Runtime != RuntimeLegacy || selection.Source != "canary" || selection.Bucket < 5 {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestResolveTaskRuntimeCanaryIsDisabledByDefaultAndExplicitDAGWins(t *testing.T) {
	legacyTask := &types.Task{ID: "legacy-default"}
	legacy := resolveTaskRuntime(legacyTask, newTeamConfigSnapshot("software", TeamConfig{}), RuntimeLegacy)
	if legacy.Runtime != RuntimeLegacy || len(legacyTask.Trace) != 0 {
		t.Fatalf("default selection = %+v trace=%+v", legacy, legacyTask.Trace)
	}

	dagTask := &types.Task{ID: "dag-explicit"}
	dag := resolveTaskRuntime(dagTask, newTeamConfigSnapshot("software", TeamConfig{Runtime: RuntimeDAG, DAGCanaryPercent: 5}), RuntimeDAG)
	if dag.Runtime != RuntimeDAG || dag.Source != "configured" || len(dagTask.Trace) != 0 {
		t.Fatalf("explicit DAG selection = %+v trace=%+v", dag, dagTask.Trace)
	}
}

func TestRuntimeSelectionTraceStaysOutOfReplannerPrompt(t *testing.T) {
	task := &types.Task{ID: "canary-trace", Goal: "inspect"}
	selection := runtimeSelection{Version: runtimeSelectionVersion, ActiveTeam: "software", Runtime: RuntimeDAG, Source: "canary", Bucket: 2, Percent: 5}
	appendRuntimeSelection(task, selection)
	formatted := formatTracesForReplanner(task.Trace)
	if strings.Contains(formatted, RuntimeSelectionTraceAction) || strings.Contains(formatted, `"bucket":2`) {
		t.Fatalf("runtime selection leaked into replanner prompt: %s", formatted)
	}
}

// TestResolveEffectiveRuntimeSurvivesOperatorConfigChange reproduces the P1-2
// scenario from docs/multiagent模式完整数据流分析_2026-12-20.md §12.8: a task is
// first bucketed into the DAG canary, then an operator lowers DAGCanaryPercent
// (or flips Runtime back to legacy) before the task resumes. The refine canary
// must still see the task as DAG-effective so it never stacks a refine overlay
// on a task that is really running the DAG runtime.
func TestResolveEffectiveRuntimeSurvivesOperatorConfigChange(t *testing.T) {
	task := &types.Task{ID: "resume-after-operator-change", Goal: "inspect"}

	// First run: the team is configured with a 100% DAG canary, so the task
	// is bucketed into DAG and the selection is persisted to task.Trace.
	firstRunTeam := TeamConfig{Runtime: RuntimeLegacy, DAGCanaryPercent: 100}
	effective := ResolveEffectiveRuntime(task, "software", firstRunTeam)
	if effective != RuntimeDAG {
		t.Fatalf("first run effective runtime = %v, want DAG", effective)
	}

	// Operator lowers the canary to 0% (or could flip Runtime to legacy)
	// before the task resumes (e.g. waiting on a verifier checkpoint).
	resumedTeam := TeamConfig{Runtime: RuntimeLegacy, DAGCanaryPercent: 0}
	resumedEffective := ResolveEffectiveRuntime(task, "software", resumedTeam)
	if resumedEffective != RuntimeDAG {
		t.Fatalf("resumed effective runtime = %v, want DAG (must honor the persisted selection, not the current config)", resumedEffective)
	}

	// The refine canary gate must see this as DAG-effective and refuse to
	// stack a refine overlay, regardless of the now-lowered DAGPercent.
	gate := RefineGate{Enabled: true, Percent: 100, DAGPercent: resumedTeam.DAGCanaryPercent, Runtime: resumedEffective, Team: "software", TaskID: task.ID}
	if gate.Bucketed() {
		t.Fatal("refine gate must not bucket a task that is actually running the DAG runtime, even after the operator lowered DAGCanaryPercent")
	}
}

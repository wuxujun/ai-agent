package multiagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/types"
)

type researchDAGPlanPayload struct {
	Plan               ResearchPlan     `json:"plan"`
	RepairedParameters []map[string]any `json:"repaired_parameters,omitempty"`
}

type researchDAGEvidenceRef struct {
	TraceIndex  int              `json:"trace_index"`
	StepID      string           `json:"step_id"`
	StepDesc    string           `json:"step_desc"`
	Action      string           `json:"action"`
	TraceAction string           `json:"trace_action,omitempty"`
	Failed      bool             `json:"failed,omitempty"`
	TokenUsage  types.TokenUsage `json:"token_usage,omitempty"`
}

type researchDAGEvidencePayload struct {
	EvidenceRefs      []researchDAGEvidenceRef `json:"evidence_refs,omitempty"`
	Evidence          []StepEvidence           `json:"evidence,omitempty"` // v1 checkpoint compatibility
	ExecutionComplete bool                     `json:"execution_complete"`
	ExecutionReason   string                   `json:"execution_reason,omitempty"`
}

type researchDAGSynthesisPayload struct {
	DraftConfidence   string           `json:"draft_confidence"`
	ExecutionComplete bool             `json:"execution_complete"`
	ExecutionReason   string           `json:"execution_reason,omitempty"`
	Status            types.TaskStatus `json:"status"`
}

func (c *Coordinator) runResearchWorkflowDAG(ctx context.Context, task *types.Task, teamCfg TeamConfig) error {
	return c.runResearchWorkflowDAGFromPlan(ctx, task, teamCfg, nil, WorkflowResearch)
}

func (c *Coordinator) runResearchWorkflowDAGFromPlan(ctx context.Context, task *types.Task, teamCfg TeamConfig, initialPlan *ResearchPlan, configuredWorkflow Workflow) error {
	graph, err := BuildWorkflowGraph(WorkflowResearch)
	if err != nil {
		return err
	}
	summary, err := graph.Summary()
	if err != nil {
		return err
	}
	var checkpoint *WorkflowRuntimeCheckpoint
	teamSnapshot := teamConfigFromContext(ctx)
	if persisted, ok := persistedWorkflowRuntimeCheckpoint(task, summary.Digest, WorkflowResearch, teamSnapshot.Digest); ok {
		checkpoint = &persisted
	} else if initialPlan != nil {
		planResult, marshalErr := marshalWorkflowNodeResult(newResearchDAGPlanPayload(initialPlan))
		if marshalErr != nil {
			return marshalErr
		}
		checkpoint = &WorkflowRuntimeCheckpoint{
			Version: workflowRuntimeCheckpointVersion, Workflow: WorkflowResearch, Route: WorkflowResearch,
			GraphDigest: summary.Digest, ActiveTeam: teamSnapshot.ActiveTeam, TeamDigest: teamSnapshot.Digest,
			States:  map[string]WorkflowNodeState{"plan": WorkflowNodeSucceeded},
			Results: map[string]WorkflowNodeResult{"plan": planResult},
		}
	}
	depthPlan := initialPlan
	if checkpoint != nil {
		if result, ok := checkpoint.Results["plan"]; ok {
			var payload researchDAGPlanPayload
			if err := decodeWorkflowNodeResult(result, &payload); err != nil {
				return err
			}
			plan := payload.restorePlan()
			depthPlan = &plan
		}
	}
	runtime := WorkflowRuntime{
		MaxConcurrency: 1,
		SaveCheckpoint: func(current WorkflowRuntimeCheckpoint) error {
			teamSnapshot := teamConfigFromContext(ctx)
			current.ActiveTeam = teamSnapshot.ActiveTeam
			current.TeamDigest = teamSnapshot.Digest
			if err := upsertWorkflowRuntimeCheckpoint(task, current); err != nil {
				return err
			}
			return c.persistTaskDetached(ctx, task)
		},
	}
	_, err = runtime.Run(ctx, graph, WorkflowResearch, checkpoint, func(nodeCtx context.Context, node WorkflowGraphNode, dependencies map[string]WorkflowNodeResult) (WorkflowNodeResult, error) {
		switch node.ID {
		case "plan":
			plan, planErr := c.runPlanPhase(nodeCtx, task)
			if planErr != nil {
				return WorkflowNodeResult{}, planErr
			}
			c.critiqueResearchPlan(nodeCtx, task, plan)
			if c.EventCallback != nil {
				c.EventCallback(task.ID, task.Status)
			}
			return marshalWorkflowNodeResult(newResearchDAGPlanPayload(plan))
		case "research":
			var payload researchDAGPlanPayload
			if decodeErr := decodeWorkflowNodeResult(dependencies["plan"], &payload); decodeErr != nil {
				return WorkflowNodeResult{}, decodeErr
			}
			plan := payload.restorePlan()
			depthPlan = &plan
			result := c.runResearchPhase(nodeCtx, task, plan.Steps, configuredWorkflow, teamCfg.Routing)
			if result.Err != nil {
				task.Status = types.StatusFailed
				return WorkflowNodeResult{}, result.Err
			}
			if result.Workflow == WorkflowReviewed {
				return WorkflowNodeResult{}, &adaptiveDAGEscalationError{reason: "research_replan_escalated_to_reviewed"}
			}
			return marshalWorkflowNodeResult(newResearchDAGEvidencePayload(result))
		case "write":
			var payload researchDAGEvidencePayload
			if decodeErr := decodeWorkflowNodeResult(dependencies["research"], &payload); decodeErr != nil {
				return WorkflowNodeResult{}, decodeErr
			}
			initialEvidence, restoreErr := payload.restoreEvidence(nodeCtx, task)
			if restoreErr != nil {
				return WorkflowNodeResult{}, restoreErr
			}
			result, writeErr := c.runResearchDAGSynthesis(nodeCtx, task, teamCfg.Routing, configuredWorkflow, initialEvidence, payload.ExecutionComplete, payload.ExecutionReason, depthPlan)
			if writeErr != nil {
				return WorkflowNodeResult{}, writeErr
			}
			return marshalWorkflowNodeResult(result)
		default:
			return WorkflowNodeResult{}, fmt.Errorf("unsupported research DAG node %q", node.ID)
		}
	})
	if err != nil {
		var nodeErr *WorkflowNodeError
		if errors.As(err, &nodeErr) && nodeErr.NodeID == "write" && task.Status == types.StatusFailed {
			// Preserve the legacy contract: Writer failure is represented by task
			// status and fallback answer rather than a Coordinator error.
			return nil
		}
		return err
	}
	return nil
}

func (c *Coordinator) runResearchDAGSynthesis(ctx context.Context, task *types.Task, routing WorkflowRoutingConfig, configuredWorkflow Workflow, initialEvidence []StepEvidence, executionComplete bool, executionReason string, initialPlan *ResearchPlan) (researchDAGSynthesisPayload, error) {
	allEvidence := append([]StepEvidence(nil), initialEvidence...)
	finalSufficient := false
	draftConfidence := "low"
	depthIterations := 0
	depthState := newAdaptiveDepthState(teamConfigFromContext(ctx).Team.AdaptiveDepth, initialPlan)
	maxDepthIterations := depthState.maxIterations

	for {
		phaseCtx := llm.WithTaskRoutingHints(ctx, task)
		writerEvidence := append([]StepEvidence(nil), allEvidence...)
		if annotation := c.resolveEvidenceConflicts(phaseCtx, task, allEvidence); annotation != nil {
			writerEvidence = append(writerEvidence, *annotation)
		}
		if c.ResolveMemoryConflicts != nil {
			c.ResolveMemoryConflicts(phaseCtx, task)
			phaseCtx = llm.WithTaskRoutingHints(ctx, task)
		}
		var writeErr error
		draftConfidence, writeErr = c.runWritePhase(phaseCtx, task, writerEvidence)
		finalSufficient = draftConfidence != "low"
		if writeErr != nil {
			return researchDAGSynthesisPayload{DraftConfidence: draftConfidence, ExecutionComplete: executionComplete, ExecutionReason: executionReason, Status: task.Status}, writeErr
		}
		if draftConfidence != "low" || depthIterations >= maxDepthIterations || task.ToolBudget <= 0 || multiAgentToolStepCount(task) >= task.MaxSteps || tokenBudgetExhausted(task) {
			break
		}

		depthIterations++
		log.Info("DAG writer requested adaptive research depth", "task_id", task.ID, "iteration", depthIterations, "max_iterations", maxDepthIterations)
		newPlan, replanCtx := c.requestAdaptiveDepthPlan(ctx, task, depthState)
		if newPlan == nil {
			break
		}
		if c.Metrics != nil {
			c.Metrics.ObserveTokens(newPlan.TokenUsage.PromptTokens, newPlan.TokenUsage.CompletionTokens, newPlan.TokenUsage.TotalTokens, "replanner")
		}
		task.Trace = append(task.Trace, types.StepTrace{
			Step: task.StepCount, Goal: task.Goal, Action: "plan", Query: "replanner",
			Observation: fmt.Sprintf("[replanner] %s — %d replacement step(s) planned", newPlan.ThoughtSummary, len(newPlan.Steps)),
			AgentRole:   RolePlanner, TokenUsage: newPlan.TokenUsage,
		})
		task.StepCount++
		c.critiqueResearchPlan(replanCtx, task, newPlan)
		task.Status = types.StatusRunning
		if c.EventCallback != nil {
			c.EventCallback(task.ID, task.Status)
		}

		researchResult := c.runResearchPhase(ctx, task, newPlan.Steps, configuredWorkflow, routing)
		allEvidence = append(allEvidence, researchResult.Evidence...)
		if researchResult.Err != nil {
			task.Status = types.StatusFailed
			return researchDAGSynthesisPayload{DraftConfidence: draftConfidence, ExecutionComplete: false, ExecutionReason: researchResult.Reason, Status: task.Status}, researchResult.Err
		}
		if researchResult.Workflow == WorkflowReviewed {
			return researchDAGSynthesisPayload{DraftConfidence: draftConfidence, ExecutionComplete: false, ExecutionReason: "research_replan_escalated_to_reviewed", Status: task.Status}, &adaptiveDAGEscalationError{reason: "research_replan_escalated_to_reviewed"}
		}
		if !researchResult.Complete {
			executionComplete = false
			if executionReason == "" {
				executionReason = researchResult.Reason
			}
		}
	}

	if task.Status != types.StatusFailed {
		if executionComplete && finalSufficient {
			task.Status = types.StatusCompleted
		} else {
			task.Status = types.StatusPartial
			reason := executionReason
			if reason == "" {
				reason = "final_answer_not_fully_supported"
			}
			appendUnresolvedReason(task, reason)
		}
		if c.Metrics != nil {
			c.Metrics.IncCompleted()
		}
	}
	return researchDAGSynthesisPayload{
		DraftConfidence: draftConfidence, ExecutionComplete: executionComplete,
		ExecutionReason: executionReason, Status: task.Status,
	}, nil
}

func newResearchDAGPlanPayload(plan *ResearchPlan) researchDAGPlanPayload {
	payload := researchDAGPlanPayload{Plan: *plan, RepairedParameters: make([]map[string]any, len(plan.Steps))}
	for i, step := range plan.Steps {
		if step.RepairedParameters != nil {
			payload.RepairedParameters[i] = step.RepairedParameters
		}
	}
	return payload
}

func (p researchDAGPlanPayload) restorePlan() ResearchPlan {
	plan := p.Plan
	for i := range plan.Steps {
		if i < len(p.RepairedParameters) {
			plan.Steps[i].RepairedParameters = p.RepairedParameters[i]
		}
	}
	return plan
}

func newResearchDAGEvidencePayload(result researchPhaseResult) researchDAGEvidencePayload {
	refs := make([]researchDAGEvidenceRef, 0, len(result.Evidence))
	for _, ev := range result.Evidence {
		traceAction := ""
		if ev.TraceAction != "" && ev.TraceAction != ev.Action {
			traceAction = ev.TraceAction
		}
		refs = append(refs, researchDAGEvidenceRef{
			TraceIndex:  ev.TraceIndex,
			StepID:      ev.StepID,
			StepDesc:    ev.StepDesc,
			Action:      ev.Action,
			TraceAction: traceAction,
			Failed:      ev.Failed,
			TokenUsage:  ev.TokenUsage,
		})
	}
	return researchDAGEvidencePayload{
		EvidenceRefs:      refs,
		ExecutionComplete: result.Complete,
		ExecutionReason:   result.Reason,
	}
}

func (p researchDAGEvidencePayload) restoreEvidence(ctx context.Context, task *types.Task) ([]StepEvidence, error) {
	if len(p.EvidenceRefs) == 0 && len(p.Evidence) > 0 {
		return append([]StepEvidence(nil), p.Evidence...), nil
	}
	restored := make([]StepEvidence, 0, len(p.EvidenceRefs))
	for _, ref := range p.EvidenceRefs {
		if task == nil || ref.TraceIndex < 0 || ref.TraceIndex >= len(task.Trace) {
			if ref.Failed {
				teamLogger(ctx).Warn("Skipping failed evidence ref with out-of-range trace index", "trace_index", ref.TraceIndex, "action", ref.Action)
				continue
			}
			return nil, fmt.Errorf("evidence trace index %d out of range (trace len=%d, action=%q)", ref.TraceIndex, traceLen(task), ref.Action)
		}
		tr := task.Trace[ref.TraceIndex]
		expectedAction := ref.Action
		if ref.TraceAction != "" {
			expectedAction = ref.TraceAction
		}
		if tr.Action != expectedAction {
			if ref.Failed {
				teamLogger(ctx).Warn("Skipping failed evidence ref with mismatched trace action", "trace_index", ref.TraceIndex, "expected_action", expectedAction, "actual_action", tr.Action)
				continue
			}
			return nil, fmt.Errorf("evidence trace index %d action mismatch: expected %q, got %q", ref.TraceIndex, expectedAction, tr.Action)
		}
		restored = append(restored, StepEvidence{
			StepID:      ref.StepID,
			StepDesc:    ref.StepDesc,
			Action:      ref.Action,
			Observation: stripAgentObservationPrefix(tr.AgentRole, tr.Observation),
			Evidence:    append([]types.Evidence(nil), tr.Evidence...),
			TokenUsage:  ref.TokenUsage,
			Failed:      ref.Failed,
			TraceIndex:  ref.TraceIndex,
		})
	}
	return restored, nil
}

func traceLen(task *types.Task) int {
	if task == nil {
		return 0
	}
	return len(task.Trace)
}

func stripAgentObservationPrefix(role types.AgentRole, observation string) string {
	switch role {
	case RoleResearcher:
		return strings.TrimPrefix(observation, "[researcher] ")
	case RoleExecutor:
		return strings.TrimPrefix(observation, "[executor] ")
	default:
		return observation
	}
}

func marshalWorkflowNodeResult(value any) (WorkflowNodeResult, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return WorkflowNodeResult{}, fmt.Errorf("marshal workflow node result: %w", err)
	}
	return WorkflowNodeResult{Data: encoded}, nil
}

func decodeWorkflowNodeResult(result WorkflowNodeResult, target any) error {
	if len(result.Data) == 0 {
		return fmt.Errorf("workflow dependency result is empty")
	}
	if err := json.Unmarshal(result.Data, target); err != nil {
		return fmt.Errorf("decode workflow dependency result: %w", err)
	}
	return nil
}

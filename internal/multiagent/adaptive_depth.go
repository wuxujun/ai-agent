package multiagent

import (
	"context"
	"time"

	"github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/plancritic"
	"github.com/wuxujun/ai-agent/internal/types"
)

func (p AdaptiveDepthPolicy) iterationLimit() int {
	if p.MaxIterations == nil {
		return 2
	}
	return min(5, max(0, *p.MaxIterations))
}

type adaptiveDepthState struct {
	maxIterations int
	seenPlans     map[string]struct{}
}

func newAdaptiveDepthState(policy AdaptiveDepthPolicy, initial *ResearchPlan) *adaptiveDepthState {
	state := &adaptiveDepthState{maxIterations: policy.iterationLimit(), seenPlans: make(map[string]struct{})}
	if initial != nil {
		state.seenPlans[plancritic.Fingerprint(criticPlanFromResearchPlan(initial))] = struct{}{}
	}
	return state
}

func (s *adaptiveDepthState) acceptPlan(task *types.Task, plan *ResearchPlan) bool {
	fingerprint := plancritic.Fingerprint(criticPlanFromResearchPlan(plan))
	if _, repeated := s.seenPlans[fingerprint]; repeated {
		task.Trace = append(task.Trace, types.StepTrace{
			Step: task.StepCount, Goal: task.Goal, Action: "plan", Query: "adaptive_depth_repeated_plan",
			Observation: "[coordinator] adaptive depth replanner repeated a seen plan; stopping deeper investigation",
			AgentRole:   RolePlanner, TokenUsage: plan.TokenUsage,
		})
		task.StepCount++
		return false
	}
	s.seenPlans[fingerprint] = struct{}{}
	return true
}

// requestAdaptiveDepthPlan owns the shared request and duplicate detection only.
// Callers retain workflow escalation, critic approval and research execution.
// Return the request context to preserve its routing hints for subsequent critique.
func (c *Coordinator) requestAdaptiveDepthPlan(ctx context.Context, task *types.Task, state *adaptiveDepthState) (*ResearchPlan, context.Context) {
	task.Trace = append(task.Trace, types.StepTrace{
		Step: task.StepCount, Goal: task.Goal, Action: "plan", Query: "adaptive_depth",
		Observation: "[coordinator] draft confidence was low; requesting additional steps for deeper investigation",
		AgentRole:   RolePlanner,
	})
	task.StepCount++
	replanCtx := llm.WithTaskRoutingHints(ctx, task)
	start := time.Now()
	plan, err := c.replanWithSkills(replanCtx, task)
	if c.Metrics != nil {
		outcome := "success"
		if err != nil {
			outcome = "error"
		}
		c.Metrics.ObserveMultiAgentPhase("replanner", outcome, time.Since(start))
	}
	if err != nil || plan == nil || len(plan.Steps) == 0 {
		teamLogger(ctx).Error("Adaptive replan failed or returned empty steps — stopping loop", "task_id", task.ID)
		return nil, replanCtx
	}
	enforceJITResearchPlan(task, plan)
	enforceWorkspaceResearchPlan(task, plan)
	ensureExplicitWorkspaceFileReads(task, plan)
	if !state.acceptPlan(task, plan) {
		// Repeated plans still incurred planner usage, even though research is skipped.
		if c.Metrics != nil {
			c.Metrics.ObserveTokens(plan.TokenUsage.PromptTokens, plan.TokenUsage.CompletionTokens, plan.TokenUsage.TotalTokens, "replanner")
		}
		return nil, replanCtx
	}
	return plan, replanCtx
}

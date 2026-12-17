package multiagent

import (
	"context"
	"testing"

	"github.com/wuxujun/ai-agent/internal/skills"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

func TestSkillMatchUsesWordBoundaries(t *testing.T) {
	s := skills.Skill{Name: "sql", Description: "query relational databases"}
	if skillMatchScore(s, "compare nosql stores") != 0 {
		t.Fatal("'sql' must not match inside 'nosql'")
	}
	if skillMatchScore(s, "write a SQL report") != 100 {
		t.Fatal("exact name token should score 100")
	}
}

func rejectedTask(action string) *types.Task {
	return &types.Task{ID: "t", Trace: []types.StepTrace{{
		Action:   action,
		Evidence: []types.Evidence{{Path: "user_feedback", Query: "disapproval"}},
	}}}
}

func highRiskAction(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"write_file", "execute_code", "apply_patch"} {
		if tool, ok := tools.Get(name); ok && tool.RiskLevel() == types.RiskLevelHigh {
			return name
		}
	}
	t.Skip("no registered high-risk tool")
	return ""
}

func TestDropRejectedStepsRemovesReproposedAction(t *testing.T) {
	action := highRiskAction(t)
	task := rejectedTask(action)
	plan := &ResearchPlan{Steps: []ResearchStep{{ID: "a", Action: action}, {ID: "b", Action: "read_file"}}}
	if err := dropRejectedSteps(task, plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Steps) != 1 || plan.Steps[0].Action != "read_file" {
		t.Fatalf("steps = %+v", plan.Steps)
	}
	only := &ResearchPlan{Steps: []ResearchStep{{ID: "a", Action: action}}}
	if err := dropRejectedSteps(task, only); err == nil {
		t.Fatal("a plan that only re-proposes rejected actions must fail")
	}
}

func TestSerialBatchSkipsPreviouslyRejectedAction(t *testing.T) {
	action := highRiskAction(t)
	task := rejectedTask(action)
	task.ToolBudget, task.MaxSteps = 5, 5
	asked := false
	c := &Coordinator{SuspendForApproval: func(context.Context, *types.Task, string, map[string]any) (bool, map[string]any, error) {
		asked = true
		return true, nil, nil
	}}
	_, failed, err := c.runBatchSerial(context.Background(), task, []ResearchStep{{ID: "x", Action: action}})
	if err != nil || !failed || asked {
		t.Fatalf("err=%v failed=%v asked=%v; rejected action must be skipped without re-asking", err, failed, asked)
	}
}

func TestEnforceSkillAllowlist(t *testing.T) {
	ctx := context.WithValue(context.Background(), skillAllowlistKey{}, map[string]bool{"read_file": true})
	if err := enforceSkillAllowlist(ctx, &ResearchPlan{Steps: []ResearchStep{{Action: "read_file"}}}); err != nil {
		t.Fatalf("allowed step rejected: %v", err)
	}
	if err := enforceSkillAllowlist(ctx, &ResearchPlan{Steps: []ResearchStep{{Action: "execute_code"}}}); err == nil {
		t.Fatal("step outside allowed-tools must be rejected")
	}
	if err := enforceSkillAllowlist(context.Background(), &ResearchPlan{Steps: []ResearchStep{{Action: "execute_code"}}}); err != nil {
		t.Fatal("no active allowlist must not restrict")
	}
}

func TestRuntimeOverridesDoNotCreatePhantomTeam(t *testing.T) {
	cfg := &TeamsConfig{Teams: map[string]TeamConfig{"real": {}}}
	applyRuntimeTeamOverrides(cfg, "ghost")
	if _, ok := cfg.Teams["ghost"]; ok {
		t.Fatal("override created an unconfigured team")
	}
}

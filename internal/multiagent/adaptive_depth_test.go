package multiagent

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/types"
)

type adaptiveDepthPlanner struct {
	replanCalls int
	mode        string
}

func depthTestPlan(index int) *ResearchPlan {
	return &ResearchPlan{ThoughtSummary: fmt.Sprintf("inspect evidence %d", index), Steps: []ResearchStep{{ID: fmt.Sprintf("step-%d", index), Action: "read_file", FilePath: fmt.Sprintf("evidence-%d.txt", index)}}, TokenUsage: types.TokenUsage{TotalTokens: 7}}
}

func (p *adaptiveDepthPlanner) Plan(context.Context, string, string, []types.Memory) (*ResearchPlan, error) {
	return depthTestPlan(0), nil
}

func (p *adaptiveDepthPlanner) Replan(context.Context, string, string, []types.StepTrace, []types.Memory) (*ResearchPlan, error) {
	p.replanCalls++
	index := p.replanCalls
	switch p.mode {
	case "initial":
		index = 0
	case "repeat":
		index = 1
	case "cycle":
		if index > 1 {
			index = 0
		}
	}
	return depthTestPlan(index), nil
}

type lowConfidenceDepthVerifier struct{ calls int }

func (v *lowConfidenceDepthVerifier) Finalize(context.Context, string, []StepEvidence, []types.Memory) (*FinalVerificationOutput, error) {
	v.calls++
	return &FinalVerificationOutput{FinalAnswer: "insufficient evidence", EvidenceSummary: "missing evidence", DraftConfidence: "low", Supported: false}, nil
}

func TestAdaptiveDepthAcrossWorkflows(t *testing.T) {
	for _, path := range []struct {
		name     string
		runtime  OrchestrationRuntime
		workflow Workflow
	}{
		{"LegacyResearch", RuntimeLegacy, WorkflowResearch},
		{"DAGResearch", RuntimeDAG, WorkflowResearch},
		{"DAGReviewed", RuntimeDAG, WorkflowReviewed},
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, policy, mode               string
				replans, extraResearch, repeated int
			}{
				{"repeated_replan", "", "repeat", 2, 1, 1},
				{"repeated_initial", "", "initial", 1, 0, 1},
				{"cycle_to_initial", "", "cycle", 2, 1, 1},
				{"default_limit", "", "unique", 2, 2, 0},
				{"disabled", "0", "unique", 0, 0, 0},
				{"negative_clamped", "-3", "unique", 0, 0, 0},
				{"explicit_one", "1", "unique", 1, 1, 0},
				{"upper_clamped", "99", "unique", 5, 5, 0},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Chdir(t.TempDir())
					configureMultiAgentSelectionTest(t, "depth_test", path.runtime, 0)
					t.Setenv("AI_AGENT_MULTIAGENT_WORKFLOW", string(path.workflow))
					t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) { cfg.RAG.ContextMode = "prefetch"; cfg.LLM.Scenes = nil }))
					policy := ""
					if tc.policy != "" {
						policy = "    adaptive_depth:\n      max_iterations: " + tc.policy + "\n"
					}
					yaml := "active_team: depth_test\nteams:\n  depth_test:\n    workflow: " + string(path.workflow) + "\n" + policy
					if err := os.WriteFile("teams.yaml", []byte(yaml), 0600); err != nil {
						t.Fatal(err)
					}
					planner := &adaptiveDepthPlanner{mode: tc.mode}
					researcher := &countingResearchDAGResearcher{}
					executor := &recordingExecutor{}
					writer := &countingResearchDAGWriter{confidences: []string{"low", "low", "low", "low", "low", "low"}}
					verifier := &lowConfidenceDepthVerifier{}
					critic := &approvingCritic{}
					c := &Coordinator{Planner: planner, Researcher: researcher, Writer: writer, Executor: executor, FinalVerifier: verifier, PlanCritic: critic}
					task := &types.Task{ID: "depth-test", Goal: "inspect evidence deeply", Workspace: t.TempDir(), Status: types.StatusCreated, MaxSteps: 30, ToolBudget: 30}
					if err := c.Run(context.Background(), task); err != nil {
						t.Fatal(err)
					}
					researchCalls, draftCalls := researcher.calls, writer.calls
					if path.workflow == WorkflowReviewed {
						researchCalls, draftCalls = executor.calls, verifier.calls
					}
					if planner.replanCalls != tc.replans || researchCalls != 1+tc.extraResearch || draftCalls != 1+tc.extraResearch {
						t.Fatalf("replans=%d research=%d drafts=%d; want %d/%d/%d", planner.replanCalls, researchCalls, draftCalls, tc.replans, 1+tc.extraResearch, 1+tc.extraResearch)
					}
					repeated := 0
					for _, trace := range task.Trace {
						if trace.Action == "plan" && trace.Query == "adaptive_depth_repeated_plan" {
							repeated++
							if trace.AgentRole != RolePlanner || trace.TokenUsage.TotalTokens != 7 {
								t.Fatalf("repeated trace lost planner attribution/usage: %+v", trace)
							}
						}
					}
					if repeated != tc.repeated {
						t.Fatalf("repeated traces=%d, want %d", repeated, tc.repeated)
					}
					if task.Status != types.StatusPartial {
						t.Fatalf("low confidence task status=%s", task.Status)
					}
					if path.workflow == WorkflowReviewed && critic.calls != researchCalls {
						t.Fatalf("critic calls=%d, research=%d", critic.calls, researchCalls)
					}
				})
			}
		})
	}
}

package multiagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/planner"
	"github.com/wuxujun/ai-agent/internal/skills"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

type skillPromptCaller struct {
	prompts []string
	action  string
}

func (f *skillPromptCaller) CallJSON(_ context.Context, _ llmcore.Config, system, user string, _ map[string]any, out any) (types.TokenUsage, error) {
	f.prompts = append(f.prompts, system+user)
	*out.(*ResearchPlan) = ResearchPlan{Steps: []ResearchStep{{ID: "step-1", Action: f.action}}}
	return types.TokenUsage{}, nil
}
func TestCoordinatorInjectsSkillsBeforePlanAndReplan(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "demo-skill")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(p, []byte("---\nname: demo-skill\ndescription: Inspect local documents.\n---\nOPERATOR INSTRUCTION END"), 0644); err != nil {
		t.Fatal(err)
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	prev := planner.SkillRegistry
	planner.SkillRegistry = r
	t.Cleanup(func() { planner.SkillRegistry = prev })
	f := &skillPromptCaller{action: "read_file"}
	ctx := llmcore.WithRuntime(t.Context(), llmcore.NewRuntime(f, nil))
	c := &Coordinator{Planner: &PlannerAgent{}}
	task := &types.Task{Goal: "use demo-skill", Workspace: t.TempDir()}
	if _, err := c.planWithSkills(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := c.replanWithSkills(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, prompt := range f.prompts {
		if !strings.Contains(prompt, "=== SKILL INSTRUCTIONS (operator-installed) ===") || !strings.Contains(prompt, "OPERATOR INSTRUCTION END") {
			t.Fatal("skill instructions missing")
		}
	}
	if len(task.Trace) != 0 {
		t.Fatal("instructions must not enter evidence trace")
	}
	// An unrelated task must not inherit this task's skill instructions.
	if _, err := c.planWithSkills(ctx, &types.Task{Goal: "unrelated", Workspace: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.prompts[len(f.prompts)-1], "OPERATOR INSTRUCTION END") {
		t.Fatal("skills leaked across tasks")
	}
	f.action = "use_skill"
	if _, err := c.planWithSkills(ctx, task); err == nil {
		t.Fatal("planner returned a forbidden skill research step")
	}
	f.action = "read_file"
	if _, err := executeResearchStep(ctx, task.Workspace, ResearchStep{Action: "use_skill"}, "researcher"); err == nil {
		t.Fatal("researcher accepted use_skill")
	}
	// If selected instructions disappear, do not call the LLM with partial context.
	if err := os.WriteFile(p, []byte("---\nname: demo-skill\n---\n"+strings.Repeat("x", 32769)), 0644); err != nil {
		t.Fatal(err)
	}
	before := len(f.prompts)
	if _, err := c.replanWithSkills(ctx, task); err == nil || len(f.prompts) != before {
		t.Fatal("unreadable selected skill did not fail closed")
	}
}
func TestMultiagentExcludesUseSkillAndOldSkillEvidence(t *testing.T) {
	old, had := tools.Get("use_skill")
	tools.Register(&tools.UseSkillTool{})
	t.Cleanup(func() {
		tools.Unregister("use_skill")
		if had {
			tools.Register(old)
		}
	})
	for _, action := range plannerResearchActions() {
		if action == "use_skill" {
			t.Fatal("use_skill advertised as research")
		}
	}
	traces := []types.StepTrace{{Action: "use_skill", AgentRole: RoleResearcher, Observation: "SKILL SECRET"}}
	if len(recoverStepEvidence(traces)) != 0 {
		t.Fatal("old skill trace recovered as evidence")
	}
	prompt := (&WriterAgent{}).buildPrompt("goal", []StepEvidence{{Action: "use_skill", Observation: "SKILL SECRET"}}, nil)
	if strings.Contains(prompt, "SKILL SECRET") {
		t.Fatal("skill instructions sent to writer")
	}
}

func TestSkillGoalMatching(t *testing.T) {
	r := skills.NewRegistry("../../skills")
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, goal string
		want       bool
	}{
		{"code-review", "review the Go code", true},
		{"code-review", "tell me before lunch", false},
		{"local-rag-file-search", "搜索本地文件并回答问题", true},
		{"local-rag-file-search", "review the Go code", false},
	} {
		s, ok := r.Get(tc.name)
		if !ok {
			t.Fatal("missing real skill")
		}
		if got := skillMatchesGoal(s, tc.goal); got != tc.want {
			t.Errorf("%s goal=%q matched=%v", tc.name, tc.goal, got)
		}
	}
}

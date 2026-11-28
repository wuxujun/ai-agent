package planner

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/skills"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

func TestValidateDecisionSkillAllowedTools(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: demo\nallowed-tools: read_file\n---\nbody"), 0644); err != nil {
		t.Fatal(err)
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	prev := SkillRegistry
	SkillRegistry = r
	t.Cleanup(func() { SkillRegistry = prev })
	task := &types.Task{Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:demo"}}}
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = true }))
	for _, tc := range []struct {
		name   string
		task   *types.Task
		action string
		params map[string]any
		stop   bool
		denied bool
	}{
		{"allowed", task, "read_file", map[string]any{"path": "a.go"}, false, false},
		{"denied", task, "find_files", map[string]any{"pattern": "*"}, false, true},
		{"stop", task, "none", nil, true, false},
		{"no skill", &types.Task{}, "find_files", map[string]any{"pattern": "*"}, false, false},
		{"failed load", &types.Task{Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:demo", Error: "failed"}}}, "find_files", map[string]any{"pattern": "*"}, false, false},
		{"unknown loaded skill", &types.Task{Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:missing"}}}, "read_file", map[string]any{"path": "a"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &PlanDecision{Actions: []ActionCall{{Action: tc.action, Parameters: tc.params}}, Stop: tc.stop, FinalAnswer: "done"}
			err := ValidateDecision(d, tc.task)
			if (err != nil) != tc.denied {
				t.Fatalf("err=%v", err)
			}
		})
	}
	restore := config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = false })
	defer restore()
	if err := ValidateDecision(&PlanDecision{Actions: []ActionCall{{Action: "find_files", Parameters: map[string]any{"pattern": "*"}}}}, task); err != nil {
		t.Fatal(err)
	}
}

func TestSkillLoadCannotBypassAllowlistInSameDecision(t *testing.T) {
	old, had := tools.Get("use_skill")
	tools.Register(&tools.UseSkillTool{})
	t.Cleanup(func() {
		tools.Unregister("use_skill")
		if had {
			tools.Register(old)
		}
	})
	if err := ValidateDecision(&PlanDecision{Actions: []ActionCall{{Action: "use_skill", Parameters: map[string]any{"name": "demo"}}}}, &types.Task{}); err != nil {
		t.Fatalf("standalone load denied: %v", err)
	}
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = true }))
	d := &PlanDecision{Actions: []ActionCall{{Action: "use_skill", Parameters: map[string]any{"name": "demo"}}, {Action: "find_files", Parameters: map[string]any{"pattern": "*"}}}}
	if err := ValidateDecision(d, &types.Task{}); err == nil {
		t.Fatal("mixed skill load and execution accepted")
	}
}

func TestExplicitEmptySkillAllowlistDeniesTools(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "empty")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: empty\nallowed-tools:\n---\nbody"), 0600); err != nil {
		t.Fatal(err)
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	previous := SkillRegistry
	SkillRegistry = r
	t.Cleanup(func() { SkillRegistry = previous })
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = true }))
	task := &types.Task{Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:empty"}}}
	if err := ValidateDecision(&PlanDecision{Actions: []ActionCall{{Action: "read_file", Parameters: map[string]any{"path": "a"}}}}, task); err == nil {
		t.Fatal("explicit empty allowlist silently allowed tools")
	}
}

func TestLLMPlannerEnforcesLoadedSkill(t *testing.T) {
	r := skills.NewRegistry("../../skills")
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	previous := SkillRegistry
	SkillRegistry = r
	t.Cleanup(func() { SkillRegistry = previous })
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = true; c.RAG.ContextMode = "prefetch" }))
	d := PlanDecision{Actions: []ActionCall{{Action: "write_file", Parameters: map[string]any{"path": "a", "content": "data"}}}}
	content, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	response, err := json.Marshal(map[string]any{"message": map[string]any{"content": string(content)}, "done": true})
	if err != nil {
		t.Fatal(err)
	}
	p := NewLLMPlannerWithProvider(ProviderOllama, "", "test", "https://ollama.test/api/chat")
	p.Client = fakeHTTPClient(http.StatusOK, "application/x-ndjson", string(response)+"\n")
	task := &types.Task{Goal: "review local code", MaxSteps: 10, ToolBudget: 10, Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:code-review"}}}
	if _, err := p.PlanNext(t.Context(), task, nil); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("allowlist not checked in runtime: %v", err)
	}
	prompt := BuildUserPrompt(task)
	if !strings.Contains(prompt, "=== SKILL INSTRUCTIONS (operator-installed) ===") || !strings.Contains(prompt, "# Code Review") {
		t.Fatal("active skill missing from separate prompt section")
	}
}

func TestMockAndFallbackCannotBypassSkillPolicy(t *testing.T) {
	r := skills.NewRegistry("../../skills")
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	previous := SkillRegistry
	SkillRegistry = r
	t.Cleanup(func() { SkillRegistry = previous })
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = true }))
	// A successful old activation with missing registry metadata must fail closed.
	task := &types.Task{Goal: "local review", Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:missing"}}}
	for _, p := range []Planner{&MockPlanner{}, &FallbackPlanner{Primary: &MockPlanner{}}, &FallbackPlanner{Secondary: &MockPlanner{}}} {
		if _, err := p.PlanNext(t.Context(), task, nil); err == nil {
			t.Fatalf("%T bypassed skill validation", p)
		}
	}
}

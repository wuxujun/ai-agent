package planner

import (
	"encoding/json"
	"fmt"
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

func TestActiveSkillUpdatesAllowedToolsWithBody(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	mdPath := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(mdPath, []byte("---\nname: demo\ndescription: demo\nallowed-tools: find_files, read_file\n---\nv1 body"), 0644); err != nil {
		t.Fatal(err)
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	prev := SkillRegistry
	SkillRegistry = r
	t.Cleanup(func() { SkillRegistry = prev })
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Skill.EnforceAllowedTools = true }))

	task := &types.Task{Goal: "check files", Trace: []types.StepTrace{{Action: "use_skill", Query: "use_skill:demo"}}}
	if err := ValidateDecision(&PlanDecision{Actions: []ActionCall{{Action: "find_files", Parameters: map[string]any{"pattern": "*"}}}}, task); err != nil {
		t.Fatalf("expected v1 find_files to be allowed: %v", err)
	}

	// Update SKILL.md on disk to remove find_files and change body to v2.
	if err := os.WriteFile(mdPath, []byte("---\nname: demo\ndescription: demo\nallowed-tools: read_file\n---\nv2 body"), 0644); err != nil {
		t.Fatal(err)
	}

	prompt := BuildUserPrompt(task)
	if !strings.Contains(prompt, "v2 body") || !strings.Contains(prompt, "Allowed tools: read_file\n") {
		t.Fatalf("expected prompt to reflect v2 body and v2 allowed-tools, got:\n%s", prompt)
	}
	if err := ValidateDecision(&PlanDecision{Actions: []ActionCall{{Action: "find_files", Parameters: map[string]any{"pattern": "*"}}}}, task); err == nil {
		t.Fatal("expected v2 allowlist to reject find_files")
	}
	if err := ValidateDecision(&PlanDecision{Actions: []ActionCall{{Action: "read_file", Parameters: map[string]any{"path": "a.go"}}}}, task); err != nil {
		t.Fatalf("expected v2 allowlist to allow read_file: %v", err)
	}
}

func TestJITRetrievalFallsBackWhenActiveSkillDisallowsRetrieval(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "local-only")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: local-only\ndescription: local\nallowed-tools: find_files, read_file\n---\nUse local files only."), 0644); err != nil {
		t.Fatal(err)
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	prev := SkillRegistry
	SkillRegistry = r
	t.Cleanup(func() { SkillRegistry = prev })
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.Skill.EnforceAllowedTools = true
		c.RAG.ContextMode = "jit"
		c.RAG.SearchURL = "https://rag.test/search"
	}))

	task := &types.Task{
		Goal:       "What is the latest release version of Go?",
		MaxSteps:   10,
		ToolBudget: 10,
		Trace:      []types.StepTrace{{Action: "use_skill", Query: "use_skill:local-only"}},
	}

	if d, ok := NextJITRetrievalDecision(task); ok {
		t.Fatalf("expected JIT router to yield when active skill disallows retrieval, got: %+v", d)
	}

	prompt := BuildUserPrompt(task)
	if !strings.Contains(prompt, "use_skill:") || !strings.Contains(prompt, "find_files:") {
		t.Fatalf("expected JIT prompt fallback to expose use_skill and active skill tools, got:\n%s", prompt)
	}

	d := PlanDecision{Actions: []ActionCall{{Action: "find_files", Parameters: map[string]any{"pattern": "*"}}}}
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
	got, err := p.PlanNext(t.Context(), task, nil)
	if err != nil {
		t.Fatalf("expected LLM fallback to succeed instead of pre-LLM JIT error: %v", err)
	}
	if len(got.Actions) != 1 || got.Actions[0].Action != "find_files" {
		t.Fatalf("unexpected decision: %+v", got)
	}
}

func TestSummarizeTraceShowsResourceTruncationPosition(t *testing.T) {
	traces := []types.StepTrace{{
		Step:        1,
		Action:      "use_skill",
		Query:       "use_skill_resource:demo/guide.md#500-600",
		Observation: strings.Repeat("a", 1500),
	}}
	summary, _, _, truncated := summarizeTraceWithStats(traces)
	if !truncated {
		t.Fatal("expected trace to be marked truncated")
	}
	if !strings.Contains(summary, "[Shown resource chars 0-800. Continue with use_skill and the same name and resource, offset=800, limit=800.]") {
		t.Fatalf("expected truncation position hint in summary, got:\n%s", summary)
	}

	// Chunked read that still exceeds 800 chars must not emit conflicting next_offset.
	header := `Resource "guide.md" (skill "demo", chars 0-1600 of 2000, has_more=true, next_offset=1600):` + "\n"
	chunkedTraces := []types.StepTrace{{
		Step:        2,
		Action:      "use_skill",
		Query:       "use_skill_resource:demo/guide.md#0-1600",
		Observation: header + strings.Repeat("b", 1600),
	}}
	chunkedSummary, _, _, chunkedTruncated := summarizeTraceWithStats(chunkedTraces)
	if !chunkedTruncated {
		t.Fatal("expected oversized chunked trace to be marked truncated")
	}
	if strings.Contains(chunkedSummary, "next_offset=1600") {
		t.Fatalf("expected conflicting next_offset=1600 to be stripped, got:\n%s", chunkedSummary)
	}
	expectedHint := "offset=800, limit=800"
	if !strings.Contains(chunkedSummary, expectedHint) {
		t.Fatalf("expected exact resume hint %q, got:\n%s", expectedHint, chunkedSummary)
	}
}

func TestResourceContinuationShowsExactlyTheCharactersBeforeItsOffset(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.LLM.PlannerObservationMaxChars = 8
		c.LLM.PlannerTraceMaxChars = 5000
	}))
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const resource = "guide#500-600"
	const content = "一二三四五六七八九十😀乙丙丁戊己庚辛壬癸"
	for name, data := range map[string]string{"SKILL.md": "---\nname: demo\n---\nbody", resource: content} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	registry := skills.NewRegistry(root)
	if err := registry.Load(); err != nil {
		t.Fatal(err)
	}
	tool := &tools.UseSkillTool{Skills: registry}
	for _, tc := range []struct {
		offset int
		limit  int
		end    int
	}{
		{offset: 0, limit: 0, end: 8},
		{offset: 8, limit: 8, end: 16},
		{offset: 16, limit: 8, end: 20},
	} {
		result, err := tool.Execute(t.Context(), root, map[string]any{
			"name": "demo", "resource": resource, "offset": tc.offset, "limit": tc.limit,
		})
		if err != nil {
			t.Fatal(err)
		}
		summary, _, _, _ := summarizeTraceWithStats([]types.StepTrace{{
			Action: "use_skill", Query: result.Query, Observation: result.Observation,
		}})
		_, shown, _ := strings.Cut(summary, "observation=")
		body, hint, _ := strings.Cut(shown, "\n")
		if want := string([]rune(content)[tc.offset:tc.end]); body != want {
			t.Fatalf("offset %d showed %q, want %q", tc.offset, body, want)
		}
		if tc.end < len([]rune(content)) {
			if want := fmt.Sprintf("offset=%d, limit=8", tc.end); !strings.Contains(hint, want) {
				t.Fatalf("offset %d got hint %q, want %q", tc.offset, hint, want)
			}
		} else if hint != "" {
			t.Fatalf("unexpected hint at end of resource: %q", hint)
		}
	}
}

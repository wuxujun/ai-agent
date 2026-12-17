package orchestrator

import (
	"context"
	"iter"
	"math"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

type mockLLM struct {
	model.LLM // satisfies newer interface methods; tests never call them
	response  *model.LLMResponse
	calls     int
}

type sequenceADKLLM struct {
	model.LLM // satisfies newer interface methods; tests never call them
	responses []*model.LLMResponse
	calls     int
}

type streamingADKLLM struct {
	model.LLM // satisfies newer interface methods; tests never call them
	responses []*model.LLMResponse
}

func (m *streamingADKLLM) Name() string { return "streaming-adk-llm" }

func (m *streamingADKLLM) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		for _, response := range m.responses {
			if !yield(response, nil) {
				return
			}
		}
	}
}

type fakeADKMCPTool struct{}

func (fakeADKMCPTool) Name() string        { return "custom_adk_mcp_tool" }
func (fakeADKMCPTool) Description() string { return "dynamic MCP tool for ADK tests" }
func (fakeADKMCPTool) Parameters() map[string]any {
	return map[string]any{"query": map[string]any{"type": "string"}}
}
func (fakeADKMCPTool) RiskLevel() types.RiskLevel { return types.RiskLevelHigh }
func (fakeADKMCPTool) Execute(context.Context, string, map[string]interface{}) (*tools.ToolResult, error) {
	return &tools.ToolResult{Observation: "ok"}, nil
}
func (fakeADKMCPTool) IsMCPTool() bool { return true }

func (m *sequenceADKLLM) Name() string { return "sequence-adk-llm" }

func (m *sequenceADKLLM) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	index := m.calls
	m.calls++
	return func(yield func(*model.LLMResponse, error) bool) {
		if index >= len(m.responses) {
			yield(nil, nil)
			return
		}
		yield(m.responses[index], nil)
	}
}

func (m *mockLLM) Name() string {
	return "mock-llm"
}

func (m *mockLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	m.calls++
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(m.response, nil)
	}
}

func TestAdkNextExecutesModelAndCompletes(t *testing.T) {
	mockResponse := &model.LLMResponse{
		Content: &genai.Content{
			Role: string(genai.RoleModel),
			Parts: []*genai.Part{
				{
					Text: "The answer is secret-123",
				},
			},
		},
		TurnComplete: true,
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     20,
			CandidatesTokenCount: 5,
			TotalTokenCount:      25,
		},
	}

	m := &mockLLM{response: mockResponse}
	engine := &Engine{
		Mode:     ModeAdk,
		AdkModel: m,
	}

	task := &types.Task{
		ID:         "task-adk-1",
		Goal:       "find the key secret",
		Status:     "created",
		MaxSteps:   5,
		ToolBudget: 5,
		Workspace:  "./workspace",
	}

	err := engine.Next(context.Background(), task)
	if err != nil {
		t.Fatalf("ADK Next returned error: %v", err)
	}

	if m.calls != 1 {
		t.Fatalf("expected 1 model call, got %d", m.calls)
	}
	if task.LLMCalls != 1 {
		t.Fatalf("expected ADK call to consume task LLM quota, got %d", task.LLMCalls)
	}

	if task.Status != types.StatusCompleted {
		t.Fatalf("expected task status completed, got %s", task.Status)
	}

	if task.FinalAnswer != "The answer is secret-123" {
		t.Fatalf("expected final answer 'The answer is secret-123', got '%s'", task.FinalAnswer)
	}
	usage := aggregateTaskTokenUsage(task)
	if usage.PromptTokens != 20 || usage.CompletionTokens != 5 || usage.TotalTokens != 25 {
		t.Fatalf("ADK token usage was not recorded: %+v", usage)
	}
}

func TestAdkNextPublishesPartialModelChunks(t *testing.T) {
	m := &streamingADKLLM{responses: []*model.LLMResponse{
		{Content: genai.NewContentFromText("The answer ", genai.RoleModel), Partial: true},
		{Content: genai.NewContentFromText("is streamed", genai.RoleModel), TurnComplete: true},
	}}
	var chunks []string
	engine := &Engine{Mode: ModeAdk, AdkModel: m, TokenCallback: func(_ string, chunk string) {
		chunks = append(chunks, chunk)
	}}
	task := &types.Task{ID: "task-adk-stream", Goal: "stream", Status: types.StatusCreated, MaxSteps: 5, ToolBudget: 5, Workspace: "./workspace"}
	if err := engine.Next(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 || chunks[0] != "The answer " {
		t.Fatalf("chunks = %#v", chunks)
	}
	if task.FinalAnswer != "is streamed" {
		t.Fatalf("final answer = %q", task.FinalAnswer)
	}
}

func TestAdkNextAccountsThinkingAndToolUsage(t *testing.T) {
	inputPrice, outputPrice := 1.0, 2.0
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.LLM.Scenes = map[string]config.LLMEndpointConfig{config.LLMSceneADK: {
			InputCostPerMillionUSD: &inputPrice, OutputCostPerMillionUSD: &outputPrice,
		}}
	}))
	m := &streamingADKLLM{responses: []*model.LLMResponse{
		{Content: genai.NewContentFromText("partial", genai.RoleModel), Partial: true, UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 5, ToolUsePromptTokenCount: 1, CandidatesTokenCount: 2, ThoughtsTokenCount: 4, TotalTokenCount: 12,
		}},
		{Content: genai.NewContentFromText("usage complete", genai.RoleModel), TurnComplete: true, UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 5, CachedContentTokenCount: 2, ToolUsePromptTokenCount: 3, CandidatesTokenCount: 7, ThoughtsTokenCount: 11, TotalTokenCount: 26,
		}},
	}}
	engine := &Engine{Mode: ModeAdk, AdkModel: m}
	task := &types.Task{ID: "adk-thinking-usage", Goal: "usage fixture", Status: types.StatusCreated, MaxSteps: 5, ToolBudget: 5, Workspace: "./workspace", LLMCostBudgetUSD: 1}
	if err := engine.Next(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	usage := aggregateTaskTokenUsage(task)
	if usage != (types.TokenUsage{PromptTokens: 8, CompletionTokens: 18, TotalTokens: 26}) || task.LLMCalls != 1 || math.Abs(task.LLMEstimatedCostUSD-0.000044) > 1e-12 || task.FinalAnswer != "usage complete" {
		t.Fatalf("usage=%+v calls=%d cost=%g answer=%q", usage, task.LLMCalls, task.LLMEstimatedCostUSD, task.FinalAnswer)
	}
}

func TestAdkUnableAnswerIsPartial(t *testing.T) {
	m := &mockLLM{response: &model.LLMResponse{
		Content:      genai.NewContentFromText("I am unable to retrieve any information, so I cannot answer.", genai.RoleModel),
		TurnComplete: true,
	}}
	engine := &Engine{Mode: ModeAdk, AdkModel: m}
	task := &types.Task{ID: "task-adk-unable", Goal: "lookup", Status: types.StatusCreated, MaxSteps: 5, ToolBudget: 5}
	if err := engine.Next(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if task.Status != types.StatusPartial || task.FinalAnswer == "" {
		t.Fatalf("status=%s answer=%q", task.Status, task.FinalAnswer)
	}
}

func TestAdkUnableToAnswerMarkers(t *testing.T) {
	for _, answer := range []string{
		"I am unable to retrieve any information.",
		"未检索到足够证据，无法回答。",
	} {
		if !adkUnableToAnswer(answer) {
			t.Fatalf("did not recognize unsupported answer %q", answer)
		}
	}
	if adkUnableToAnswer("根据检索证据，数学竞赛设置金奖。") {
		t.Fatal("valid answer was classified as unsupported")
	}
}

func TestAdkExhaustedBudgetIsPartial(t *testing.T) {
	engine := &Engine{Mode: ModeAdk, AdkModel: &mockLLM{}}
	task := &types.Task{ID: "task-adk-budget", Goal: "lookup", Status: types.StatusRunning, MaxSteps: 5, ToolBudget: 0}
	if err := engine.Next(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if task.Status != types.StatusPartial {
		t.Fatalf("status=%s, want partial", task.Status)
	}
}

func TestAdkRAGToolRetrievesEvidence(t *testing.T) {
	oldSearch, _ := tools.Get("rag_search")
	oldFetch, _ := tools.Get("rag_fetch")
	tools.RegisterRetrievalTools(tools.RetrievalDependencies{
		SearchRAG: func(context.Context, string) ([]types.Memory, error) {
			return []types.Memory{{Goal: "数学竞赛", KeyFindings: "数学竞赛设置金奖、银奖和铜奖。"}}, nil
		},
	})
	t.Cleanup(func() {
		if oldSearch != nil {
			tools.Register(oldSearch)
		}
		if oldFetch != nil {
			tools.Register(oldFetch)
		}
	})

	toolCall := &model.LLMResponse{
		Content: &genai.Content{
			Role: string(genai.RoleModel),
			Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{
					ID:   "rag-call-1",
					Name: "rag_search",
					Args: map[string]any{"query": "数学竞赛奖项", "top_k": float64(5)},
				},
			}},
		},
		TurnComplete: true,
	}
	answer := &model.LLMResponse{
		Content:      genai.NewContentFromText("数学竞赛设有金奖、银奖和铜奖。", genai.RoleModel),
		TurnComplete: true,
	}
	m := &sequenceADKLLM{responses: []*model.LLMResponse{toolCall, answer}}
	engine := &Engine{Mode: ModeAdk, AdkModel: m}
	task := &types.Task{ID: "task-adk-rag", TenantID: "default", Goal: "数学竞赛有哪些奖项", Status: types.StatusCreated, MaxSteps: 5, ToolBudget: 5}
	if err := engine.Next(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if task.Status != types.StatusCompleted || m.calls != 2 {
		t.Fatalf("status=%s calls=%d answer=%q", task.Status, m.calls, task.FinalAnswer)
	}
	if len(task.Trace) == 0 || task.Trace[0].Action != "rag_search" || len(task.Trace[0].Evidence) == 0 {
		t.Fatalf("RAG evidence trace not recorded: %+v", task.Trace)
	}
}

func TestBuildADKMCPToolsIncludesDynamicRegistryTools(t *testing.T) {
	const name = "custom_adk_mcp_tool"
	old, existed := tools.Get(name)
	tools.Register(fakeADKMCPTool{})
	t.Cleanup(func() {
		if existed {
			tools.Register(old)
		} else {
			tools.Unregister(name)
		}
	})

	dynamic, err := buildADKMCPTools()
	if err != nil {
		t.Fatalf("buildADKMCPTools: %v", err)
	}
	for _, candidate := range dynamic {
		if candidate.Name() == name {
			return
		}
	}
	t.Fatalf("dynamic ADK tools do not contain %q", name)
}

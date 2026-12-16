package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/api"
	"github.com/wuxujun/ai-agent/internal/askpipeline"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/promptguard"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

type askScriptLLM struct{ answer string }

func (l askScriptLLM) CallJSON(_ context.Context, scene, _, user string, _ map[string]any, dest any) (types.TokenUsage, error) {
	var v any
	switch scene {
	case askpipeline.SceneRefine:
		v = map[string]any{"queries": []string{"PBL 导师"}, "must_keep_terms": []string{"PBL"}}
	case askpipeline.SceneReview:
		v = map[string]any{"sufficient": strings.Contains(user, "张老师"), "coverage": 0.9, "missing": []string{}}
	default:
		v = map[string]any{"answer": l.answer, "citations": []string{"E1"}, "confidence": "high"}
	}
	b, _ := json.Marshal(v)
	return types.TokenUsage{TotalTokens: 7}, json.Unmarshal(b, dest)
}

type askNoopGuard struct{}

func (askNoopGuard) Detect(context.Context, *types.Task, []promptguard.Source) (*promptguard.Result, types.TokenUsage, error) {
	return &promptguard.Result{}, types.TokenUsage{}, nil
}

type askMCPTool struct{}

func (askMCPTool) Name() string               { return "mcp_xkt_rag_search" }
func (askMCPTool) Description() string        { return "" }
func (askMCPTool) Parameters() map[string]any { return nil }
func (askMCPTool) RiskLevel() types.RiskLevel { return types.RiskLevelLow }
func (askMCPTool) IsMCPTool() bool            { return true }
func (askMCPTool) IsReadOnly() bool           { return true }
func (askMCPTool) Execute(context.Context, string, map[string]any) (*tools.ToolResult, error) {
	return &tools.ToolResult{Structured: json.RawMessage(`{"ok":true,"chunks":[{"chunk_id":"c1","title":"PBL 指南","url":"https://kb/pbl","score":0.9,"content":"导师是张老师"}]}`)}, nil
}

func askRouter(t *testing.T, st store.Store, extra ...func(*config.Config)) http.Handler {
	t.Helper()
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = ""
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", WorkspaceRoot: "./testdata"},
			"tenant-b": {APIKey: "key-b", WorkspaceRoot: "./testdata"},
		}
		cfg.Ask.Enabled = true
		cfg.Ask.MaxRounds = 2
		cfg.Ask.MinCoverage = 0.7
		cfg.Ask.Sources.RAG = false
		cfg.Ask.Sources.Wiki = false
		cfg.Ask.Sources.History = true
		cfg.Ask.History.IncludeTenant = true
		cfg.Ask.Sources.MCP = []config.AskSourceMCPConfig{{Tool: "mcp_xkt_rag_search", Parser: "xkt_rag", Label: "mcp:xkt:rag",
			Defaults: map[string]any{"top_k": 5, "min_score": 0.3, "rewrite": false}}}
		// Apply per-test changes inside the same override: nested overrides
		// would leave the outer one unrestored and leak tenant keys.
		for _, mutate := range extra {
			mutate(cfg)
		}
	}))
	lookup := func(name string) (tools.Tool, bool) {
		if name == "mcp_xkt_rag_search" {
			return askMCPTool{}, true
		}
		return nil, false
	}
	t.Cleanup(api.SetAskTestHooks(askScriptLLM{answer: "导师是张老师。[E1]"}, lookup, nil, askNoopGuard{}))
	return setupTestRouter(t, st, nil)
}

func doAsk(t *testing.T, r http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/ask", strings.NewReader(body))
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestAskEndToEndSavesTask(t *testing.T) {
	st := store.NewMemoryStore()
	r := askRouter(t, st)
	w := doAsk(t, r, "key-a", `{"goal":"PBL 的导师是谁？","token_budget":5000}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("ask: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID             string            `json:"id"`
		TenantID       string            `json:"tenant_id"`
		Goal           string            `json:"goal"`
		Status         string            `json:"status"`
		Mode           string            `json:"mode"`
		FinalAnswer    string            `json:"final_answer"`
		Unresolved     []string          `json:"unresolved"`
		TokenBudget    int               `json:"token_budget"`
		LLMCalls       int               `json:"llm_calls"`
		Trace          []types.StepTrace `json:"trace"`
		AllowedActions []string          `json:"allowed_actions"`
		Ask            struct {
			Confidence string `json:"confidence"`
			Supported  bool   `json:"supported"`
			Citations  []struct {
				Label  string `json:"label"`
				Source string `json:"source"`
				URI    string `json:"uri"`
			} `json:"citations"`
			Rounds []json.RawMessage `json:"rounds"`
		} `json:"ask"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ID == "" || resp.TenantID != "tenant-a" || resp.Goal != "PBL 的导师是谁？" || resp.Status != "completed" || resp.Mode != api.TaskModeAsk ||
		resp.FinalAnswer == "" || resp.Unresolved == nil || resp.TokenBudget != 5000 || resp.LLMCalls == 0 || len(resp.Trace) == 0 {
		t.Fatalf("task fields = %s", w.Body.String())
	}
	if resp.Ask.Confidence != "high" || !resp.Ask.Supported || len(resp.Ask.Citations) != 1 || resp.Ask.Citations[0].URI != "https://kb/pbl" || len(resp.Ask.Rounds) == 0 {
		t.Fatalf("ask fields = %s", w.Body.String())
	}
	for _, action := range resp.AllowedActions {
		if action == "run_all" {
			t.Fatal("ask task must not offer run_all")
		}
	}
	task, err := st.GetTask(context.Background(), resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Mode != api.TaskModeAsk || task.Status != types.StatusCompleted || task.FinalAnswer != resp.FinalAnswer || task.TokenBudget != 5000 {
		t.Fatalf("task = %+v", task)
	}
	actions := map[string]bool{}
	for _, tr := range task.Trace {
		actions[tr.Action] = true
		for _, e := range tr.Evidence {
			for _, line := range e.Lines {
				if strings.Contains(line, "导师是张老师") {
					t.Fatal("evidence body must not be persisted in the trace")
				}
			}
		}
	}
	for _, want := range []string{"ask_refine", "ask_retrieve", "ask_review", "ask_compose"} {
		if !actions[want] {
			t.Fatalf("trace missing %s: %+v", want, task.Trace)
		}
	}
}

func TestAskAcceptsQuestionAliasAndClientID(t *testing.T) {
	r := askRouter(t, store.NewMemoryStore())
	w := doAsk(t, r, "key-a", `{"id":"ask-fixed","question":"PBL 的导师是谁？"}`)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"id":"ask-fixed"`) {
		t.Fatalf("alias: %d %s", w.Code, w.Body.String())
	}
	if w := doAsk(t, r, "key-a", `{"id":"ask-fixed","goal":"again"}`); w.Code != http.StatusConflict {
		t.Fatalf("duplicate id: %d %s", w.Code, w.Body.String())
	}
	if w := doAsk(t, r, "key-a", `{"goal":"a","question":"b"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("conflicting goal/question: %d", w.Code)
	}
	if w := doAsk(t, r, "key-a", `{"goal":"a","token_budget":-1}`); w.Code != http.StatusBadRequest {
		t.Fatalf("negative budget: %d", w.Code)
	}
}

func TestAskTaskCannotBeExecuted(t *testing.T) {
	st := store.NewMemoryStore()
	r := askRouter(t, st)
	w := doAsk(t, r, "key-a", `{"question":"PBL 的导师是谁？"}`)
	var resp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	for _, path := range []string{"/run", "/run-all"} {
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+resp.ID+path, nil)
		req.Header.Set("X-API-Key", "key-a")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s on ask task: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestAskValidationAndDisabled(t *testing.T) {
	st := store.NewMemoryStore()
	r := askRouter(t, st)
	for _, body := range []string{`{"goal":""}`, `{"goal":"x","max_rounds":9}`, `{"goal":"x","sources":["web"]}`, `{"goal":"x","session_id":"bad id"}`, `{"goal":"x","id":"bad id"}`} {
		if w := doAsk(t, r, "key-a", body); w.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d", body, w.Code)
		}
	}
}

func TestAskDisabled(t *testing.T) {
	r := askRouter(t, store.NewMemoryStore(), func(cfg *config.Config) { cfg.Ask.Enabled = false })
	if w := doAsk(t, r, "key-a", `{"goal":"x"}`); w.Code != http.StatusNotFound {
		t.Fatalf("disabled: %d", w.Code)
	}
}

func TestAskSessionBelongsToTenant(t *testing.T) {
	st := store.NewMemoryStore()
	r := askRouter(t, st)
	if err := st.CreateSession(context.Background(), &types.Session{ID: "sess-b", TenantID: "tenant-b", Status: types.SessionStatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if w := doAsk(t, r, "key-a", `{"goal":"x","session_id":"sess-b"}`); w.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant session: %d %s", w.Code, w.Body.String())
	}
}

func TestAskHistoryIsTenantScoped(t *testing.T) {
	st := store.NewMemoryStore()
	ctx := context.Background()
	_ = st.SaveMemory(ctx, &types.Memory{ID: "m-b", TenantID: "tenant-b", Goal: "PBL", FinalAnswer: "租户B的秘密答案", Timestamp: time.Now()})
	r := askRouter(t, st, func(cfg *config.Config) { cfg.Ask.Sources.MCP = nil })
	w := doAsk(t, r, "key-a", `{"question":"PBL 的导师是谁？","sources":["history"]}`)
	if strings.Contains(w.Body.String(), "租户B") || strings.Contains(w.Body.String(), "m-b") {
		t.Fatalf("other tenant memory leaked: %s", w.Body.String())
	}
}

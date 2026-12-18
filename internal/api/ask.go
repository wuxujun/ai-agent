package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/wuxujun/ai-agent/internal/askpipeline"
	"github.com/wuxujun/ai-agent/internal/config"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/memory"
	"github.com/wuxujun/ai-agent/internal/promptguard"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

// TaskModeAsk marks tasks created by POST /api/ask. They are records of a
// completed read-only pipeline and are never executed by run/run-all.
const TaskModeAsk = "ask"

const maxAskQuestionRunes = 2000

// askRequest mirrors CreateTaskRequest field names. goal is the question;
// question is accepted as an alias. max_rounds and sources are ask-specific.
type askRequest struct {
	ID               string   `json:"id"`
	TenantID         string   `json:"tenant_id"`
	SessionID        string   `json:"session_id"`
	Goal             string   `json:"goal"`
	Question         string   `json:"question"`
	TokenBudget      int      `json:"token_budget"`
	LLMCallBudget    int      `json:"llm_call_budget"`
	LLMCostBudgetUSD float64  `json:"llm_cost_budget_usd"`
	MaxRounds        int      `json:"max_rounds"`
	Sources          []string `json:"sources"`
	// Stream returns text/event-stream progress events followed by the task.
	Stream bool `json:"stream"`
}

// askResponse is the task JSON returned by /api/tasks, plus allowed_actions
// (as in the task summary view) and the ask-specific result under "ask".
// The answer is task.final_answer and the gaps are task.unresolved.
type askResponse struct {
	*types.Task
	AllowedActions []string  `json:"allowed_actions"`
	Ask            askResult `json:"ask"`
}

type askResult struct {
	Confidence   string                    `json:"confidence"`
	Supported    bool                      `json:"supported"`
	Citations    []askpipeline.Evidence    `json:"citations"`
	Rounds       []askpipeline.RoundReport `json:"rounds"`
	SourceErrors map[string]string         `json:"source_errors,omitempty"`
	TokenUsage   types.TokenUsage          `json:"token_usage"`
	Expansions   int                       `json:"expansions"`
}

// askHooks lets tests replace the model, tool registry, embedding and prompt
// guard without touching process-wide registries.
type askHooks struct {
	llm    askpipeline.LLM
	lookup askpipeline.ToolLookup
	embed  func(context.Context, string) ([]float32, error)
	guard  promptguard.Detector
}

var askTestHooks *askHooks

func (h *Handler) ask(c *gin.Context) {
	cfg := config.Get()
	if !cfg.Ask.Enabled {
		c.JSON(http.StatusNotFound, gin.H{"error": "ask endpoint is disabled"})
		return
	}
	var req askRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ask JSON"})
		return
	}
	req.Goal = strings.TrimSpace(req.Goal)
	req.Question = strings.TrimSpace(req.Question)
	if req.Goal != "" && req.Question != "" && req.Goal != req.Question {
		c.JSON(http.StatusBadRequest, gin.H{"error": "goal and question must not differ; use goal"})
		return
	}
	if req.Goal == "" {
		req.Goal = req.Question
	}
	if req.Goal == "" || len([]rune(req.Goal)) > maxAskQuestionRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("goal must be 1-%d characters", maxAskQuestionRunes)})
		return
	}
	if req.TokenBudget < 0 || req.LLMCallBudget < 0 || req.LLMCostBudgetUSD < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token and LLM budgets must be greater than or equal to zero"})
		return
	}
	if req.LLMCostBudgetUSD > 0 {
		if err := cfg.ValidateLLMCostBudgetCoverage(); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if req.MaxRounds < 0 || req.MaxRounds > 3 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "max_rounds must be between 1 and 3"})
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID != "" && !validRequestID(req.SessionID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid session id"})
		return
	}
	principal, ok := applyRequestTenant(c, req.TenantID)
	if !ok {
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID != "" {
		if !validRequestID(req.ID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
			return
		}
		if cfg.API.Auth.DisallowClientTaskID && !principal.Admin {
			c.JSON(http.StatusBadRequest, gin.H{"error": "client-supplied task id is not allowed; omit id to have one generated"})
			return
		}
	}
	tenantID := principal.TenantID
	if tenantID == "" {
		tenantID = "default"
	}

	hooks := askTestHooks
	if hooks == nil {
		hooks = &askHooks{}
	}
	lookup := hooks.lookup
	if lookup == nil {
		lookup = tools.Get
	}
	sources := askpipeline.SourcesFromConfig(cfg.Ask, lookup)
	if cfg.Ask.Sources.History {
		embed := hooks.embed
		if embed == nil {
			embed = memory.GetEmbedding
		}
		history := &askpipeline.HistorySource{
			Store: h.store, Embed: embed, TenantID: tenantID, SessionID: req.SessionID,
			RecentTasks: cfg.Ask.History.RecentTasks, IncludeTenant: cfg.Ask.History.IncludeTenant,
			TenantTopK: cfg.Ask.History.TenantTopK, TenantWeight: cfg.Ask.History.TenantWeight,
		}
		if strings.EqualFold(strings.TrimSpace(cfg.Store.VectorSearch), "meilisearch") {
			history.DefaultIndex = cfg.Store.Meilisearch.DefaultIndex
			history.SessionIndex = cfg.Store.Meilisearch.SessionIndex
		}
		sources = append(sources, history)
	}
	sources, err := filterAskSources(sources, req.Sources)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(sources) == 0 {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no ask sources are configured"})
		return
	}

	total := time.Duration(cfg.Ask.TotalTimeoutSeconds) * time.Second
	if total <= 0 {
		total = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), total)
	defer cancel()

	creator, ok := h.store.(store.TaskCreationStore)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "atomic task creation is not supported by this store"})
		return
	}
	opts := askpipeline.OptionsFromConfig(cfg.Ask)
	if req.MaxRounds > 0 {
		opts.MaxRounds = req.MaxRounds
	}
	taskID := req.ID
	if taskID == "" {
		taskID = uuid.NewString()
	}
	task := &types.Task{
		ID: taskID, TenantID: principal.TenantID, CreatorActorID: principal.ActorID,
		SessionID: req.SessionID, Goal: req.Goal, Mode: TaskModeAsk, Status: types.StatusRunning,
		MaxSteps: opts.MaxRounds, ToolBudget: 0, TokenBudget: req.TokenBudget,
		LLMCallBudget: req.LLMCallBudget, LLMCostBudgetUSD: req.LLMCostBudgetUSD,
	}
	if task.SessionID != "" {
		sessions, ok := h.store.(store.SessionStore)
		if !ok {
			c.JSON(http.StatusNotImplemented, gin.H{"error": "session storage is not supported"})
			return
		}
		sequence, err := sessions.NextSessionTaskSequence(ctx, task.SessionID, task.TenantID)
		switch {
		case errors.Is(err, store.ErrSessionNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
			return
		case errors.Is(err, store.ErrSessionArchived):
			c.JSON(http.StatusConflict, gin.H{"error": "session is archived"})
			return
		case err != nil:
			c.Error(err)
			return
		}
		task.SequenceNo = sequence
	}
	if err := creator.CreateTask(ctx, task); err != nil {
		if errors.Is(err, store.ErrTaskExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "task already exists", "task_id": taskID})
			return
		}
		c.Error(err)
		return
	}
	for _, s := range sources {
		if hs, ok := s.(*askpipeline.HistorySource); ok {
			hs.ExcludeTaskID = task.ID
		}
	}

	// Bind tenant scope for every source and the task budget for every LLM call.
	runCtx := tools.WithRetrievalExecutionContext(ctx, task.ID, task.TenantID)
	runCtx = store.WithTenantScope(runCtx, tenantID)
	if ledger, ok := h.store.(types.TenantUsageLedger); ok {
		runCtx = llmcore.WithTenantUsageLedger(runCtx, ledger)
	}
	runCtx = llmcore.WithTaskBudget(runCtx, task)

	detector := hooks.guard
	if detector == nil {
		detector = promptguard.NewLLMDetector(config.LLMScenePromptInjectionDetector)
	}
	pageTools := map[string]string{}
	for _, m := range cfg.Ask.Sources.MCP {
		label := strings.TrimSpace(m.Label)
		if label == "" {
			label = "mcp:" + m.Tool
		}
		if m.PageTool != "" && (len(req.Sources) == 0 || containsFold(req.Sources, "mcp")) {
			pageTools[label] = m.PageTool
		}
	}
	wikiActive := cfg.Ask.Sources.Wiki && (len(req.Sources) == 0 || containsFold(req.Sources, "wiki"))
	pipelineReq := askpipeline.Request{
		Question: req.Goal, Sources: sources, Options: opts, LLM: hooks.llm,
		Guard:     askpipeline.PromptGuard(detector, task),
		Expanders: askpipeline.ExpandersFromConfig(wikiActive, pageTools, lookup),
	}
	var stream *askStream
	if req.Stream {
		stream = startAskStream(c, task.ID, task.SessionID)
		pipelineReq.OnEvent = stream.event
	}
	askStarted := time.Now()
	result, runErr := askpipeline.Run(runCtx, pipelineReq)
	logAskOutcome(task, result, runErr, askStarted, req.Stream)
	recordAskTask(task, result, runErr)
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	saveErr := h.store.SaveFullTask(saveCtx, task)
	saveCancel()
	if saveErr != nil {
		log.Error("save ask task failed", "task_id", task.ID, "error", saveErr)
	}

	if stream != nil {
		stream.finish(h, task, result, runErr)
		return
	}
	if runErr != nil {
		status := http.StatusBadGateway
		message := "ask pipeline failed"
		switch {
		case errors.Is(runErr, askpipeline.ErrAllSourcesFailed):
			status, message = http.StatusServiceUnavailable, "all retrieval sources are unavailable"
		case errors.Is(runErr, context.DeadlineExceeded):
			status, message = http.StatusGatewayTimeout, "ask timed out"
		case llmcore.IsTaskBudgetError(runErr):
			status, message = http.StatusTooManyRequests, "LLM budget exhausted"
		}
		body := gin.H{"error": message, "task_id": task.ID}
		if result != nil && len(result.SourceErrors) > 0 {
			body["source_errors"] = result.SourceErrors
		}
		c.JSON(status, body)
		return
	}
	c.Set(taskIDKey, task.ID)
	c.JSON(http.StatusCreated, h.askResponseFor(task, result))
}

func (h *Handler) askResponseFor(task *types.Task, result *askpipeline.Result) askResponse {
	if task.Unresolved == nil {
		task.Unresolved = []string{}
	}
	task.Memories = nil
	return askResponse{
		Task:           task,
		AllowedActions: h.allowedTaskActions(task),
		Ask: askResult{
			Confidence: result.Confidence, Supported: result.Supported, Citations: nonNilEvidence(result.Citations),
			Rounds: result.Rounds, SourceErrors: result.SourceErrors, TokenUsage: result.Usage, Expansions: result.Expansions,
		},
	}
}

func containsFold(items []string, want string) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), want) {
			return true
		}
	}
	return false
}

func filterAskSources(sources []askpipeline.Source, requested []string) ([]askpipeline.Source, error) {
	if len(requested) == 0 {
		return sources, nil
	}
	want := map[string]bool{}
	for _, name := range requested {
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "rag" && name != "wiki" && name != "history" && name != "mcp" {
			return nil, fmt.Errorf("unknown source %q; use rag, wiki, history or mcp", name)
		}
		want[name] = true
	}
	out := make([]askpipeline.Source, 0, len(sources))
	for _, s := range sources {
		kind := s.Name()
		if strings.HasPrefix(kind, "mcp:") {
			kind = "mcp"
		}
		if want[kind] {
			out = append(out, s)
		}
	}
	return out, nil
}

// recordAskTask stores each pipeline step as a trace entry. Evidence text is
// not persisted; only labels, sources, titles and URIs.
func recordAskTask(task *types.Task, result *askpipeline.Result, runErr error) {
	step := 0
	add := func(action, query, observation string, evidence []types.Evidence, errText string) {
		task.Trace = append(task.Trace, types.StepTrace{Step: step, Goal: task.Goal, Action: action, Query: query, Observation: observation, Evidence: evidence, Error: errText})
		step++
	}
	if result != nil {
		for _, round := range result.Rounds {
			add("ask_refine", fmt.Sprintf("round=%d", round.Round), strings.Join(round.Queries, " | "), nil, "")
			observation := fmt.Sprintf("new_evidence=%d counts=%v", round.NewEvidence, round.EvidenceCount)
			if len(round.IndexCount) > 0 {
				observation += fmt.Sprintf(" index_counts=%v", round.IndexCount)
			}
			add("ask_retrieve", fmt.Sprintf("round=%d", round.Round), observation, nil, "")
			if round.Review != nil {
				add("ask_review", fmt.Sprintf("round=%d", round.Round), fmt.Sprintf("sufficient=%t coverage=%.2f missing=%s", round.Review.Sufficient, round.Review.Coverage, strings.Join(round.Review.Missing, "; ")), nil, "")
			}
		}
		for name, msg := range result.SourceErrors {
			add("ask_source_error", name, "", nil, msg)
		}
		if result.Answer != "" {
			citations := make([]types.Evidence, 0, len(result.Citations))
			for _, ev := range result.Citations {
				query := ev.Label + " " + ev.Source
				if ev.Index != "" {
					query += " index=" + ev.Index
				}
				citations = append(citations, types.Evidence{Path: ev.URI, Query: query, Lines: []string{ev.Title}})
			}
			last := len(task.Trace)
			add("ask_compose", "confidence="+result.Confidence, fmt.Sprintf("citations=%d", len(result.Citations)), citations, "")
			task.Trace[last].TokenUsage = result.Usage
		}
		task.FinalAnswer = result.Answer
		task.Unresolved = append([]string(nil), result.Gaps...)
		task.LLMCalls += result.LLMCalls
	}
	task.StepCount = step
	switch {
	case runErr != nil:
		task.Status = types.StatusFailed
		task.TerminationKind = types.TerminationBusinessFailed
		task.ErrorCode = "ask_failed"
		task.ErrorMessage = truncateAskError(runErr.Error())
		if errors.Is(runErr, context.DeadlineExceeded) {
			task.TerminationKind = types.TerminationTimeout
			task.ErrorCode = "execution_timeout"
		}
	case result.Supported && result.Confidence != "low":
		task.Status = types.StatusCompleted
	default:
		task.Status = types.StatusPartial
	}
}

func truncateAskError(s string) string {
	r := []rune(s)
	if len(r) > 300 {
		return string(r[:300])
	}
	return s
}

func nonNilEvidence(items []askpipeline.Evidence) []askpipeline.Evidence {
	if items == nil {
		return []askpipeline.Evidence{}
	}
	return items
}

// rejectAskTaskExecution prevents run/run-all from executing ask records.
func rejectAskTaskExecution(c *gin.Context, task *types.Task) bool {
	if task != nil && task.Mode == TaskModeAsk {
		c.JSON(http.StatusConflict, gin.H{"error": "ask tasks are read-only records and cannot be executed", "task_id": task.ID})
		return true
	}
	return false
}

// logAskOutcome writes one summary line per ask: duration, rounds, evidence and
// token use on success; the failing sources and the error on failure.
func logAskOutcome(task *types.Task, result *askpipeline.Result, runErr error, started time.Time, stream bool) {
	attrs := []any{
		"task_id", task.ID, "tenant_id", task.TenantID, "session_id", task.SessionID,
		"stream", stream, "duration_ms", time.Since(started).Milliseconds(),
	}
	if result != nil {
		attrs = append(attrs, "rounds", len(result.Rounds), "expansions", result.Expansions,
			"llm_calls", result.LLMCalls, "total_tokens", result.Usage.TotalTokens,
			"confidence", result.Confidence, "supported", result.Supported)
		if len(result.SourceErrors) > 0 {
			attrs = append(attrs, "source_errors", result.SourceErrors)
		}
	}
	if runErr != nil {
		code := "ask_failed"
		switch {
		case errors.Is(runErr, askpipeline.ErrAllSourcesFailed):
			code = "all_sources_failed"
		case errors.Is(runErr, context.DeadlineExceeded):
			code = "timeout"
		case errors.Is(runErr, context.Canceled):
			code = "canceled"
		case llmcore.IsTaskBudgetError(runErr):
			code = "budget_exhausted"
		}
		log.Warn("ask failed", append(attrs, "code", code, "error", runErr)...)
		return
	}
	log.Info("ask completed", attrs...)
}

package planner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/llmprovider"
	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/telemetry"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/genai"
)

var tracer = otel.Tracer("ai-agent/planner")
var log = logger.Component("planner")

type ProviderType string

const (
	ProviderOpenAIResponses ProviderType = llmprovider.OpenAIResponses
	ProviderOpenAI          ProviderType = llmprovider.OpenAI
	ProviderGemini          ProviderType = llmprovider.Gemini
	ProviderOllama          ProviderType = llmprovider.Ollama
	ProviderLiteLLM         ProviderType = llmprovider.LiteLLM
)

// LLMPlanner calls an LLM to produce a PlanDecision for each agent step.
//
// APIKey, Model, and BaseURL stored in the struct act as *static overrides*:
// if a field is non-empty it takes precedence over the live configuration.
// If a field is empty, PlanNext resolves the value from config.Get() at call
// time, so a hot-config-reload (e.g. API-key rotation) is picked up
// automatically without restarting the server.
type LLMPlanner struct {
	Scene            string
	Compressor       ContextCompressor
	ArgumentRepairer ToolArgumentRepairer
	Provider         ProviderType
	// APIKey overrides config.Get().ResolveLLMAPIKey when non-empty.
	APIKey string
	// Model overrides config.Get().ResolveLLMModel when non-empty.
	Model string
	// BaseURL overrides config.Get().ResolveLLMBaseURL when non-empty.
	BaseURL string
	Client  *http.Client
}

func NewLLMPlanner(apiKey, model, baseURL string) *LLMPlanner {
	return NewLLMPlannerWithProvider(ProviderOpenAIResponses, apiKey, model, baseURL)
}

func NewLLMPlannerWithProvider(provider ProviderType, apiKey, model, baseURL string) *LLMPlanner {
	cfg := config.Get()
	timeout := time.Duration(cfg.LLM.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &LLMPlanner{
		Provider: provider,
		APIKey:   apiKey,
		Model:    model,
		BaseURL:  baseURL,
		Client:   telemetry.NewHTTPClient(timeout),
	}
}

func NewLLMPlannerForScene(scene string) *LLMPlanner {
	p := NewLLMPlannerWithProvider("", "", "", "")
	p.Scene = scene
	return p
}

// resolveCredentials returns the effective (provider, apiKey, model, baseURL)
// for this call by merging the struct's static overrides with the current live
// config. This is called at the top of PlanNext so that any config hot-reload
// (e.g. API key rotation) is reflected immediately on the next LLM request.
func (p *LLMPlanner) resolveCredentials(scene string) (provider ProviderType, apiKey, model, baseURL string, timeout time.Duration) {
	cfg := config.Get() // always read the latest snapshot
	timeout = time.Duration(cfg.LLM.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if scene != "" && p.Provider == "" && p.APIKey == "" && p.Model == "" && p.BaseURL == "" {
		resolved := cfg.ResolveLLMScene(scene)
		return ProviderType(resolved.Provider), resolved.APIKey, resolved.Model, resolved.BaseURL, time.Duration(resolved.TimeoutSeconds) * time.Second
	}

	provider = p.Provider
	if provider == "" {
		provider = ProviderType(cfg.ResolveLLMProvider())
	}

	apiKey = p.APIKey
	if apiKey == "" {
		apiKey = cfg.ResolveLLMAPIKey(string(provider))
	}

	model = p.Model
	if model == "" {
		model = cfg.ResolveLLMModel(string(provider))
	}

	baseURL = p.BaseURL
	if baseURL == "" {
		baseURL = cfg.ResolveLLMBaseURL(string(provider))
	}
	return
}

func (p *LLMPlanner) PlanNext(ctx context.Context, task *types.Task, onChunk func(string)) (*PlanDecision, error) {
	ctx = llmcore.WithTaskBudget(ctx, task)
	ctx = llmcore.WithTaskRoutingHints(ctx, task)
	ctx, span := tracer.Start(ctx, "planner.plan_next")
	defer span.End()
	if decision, ok := NextJITRetrievalDecision(task); ok {
		if err := ValidateDecision(decision, task); err != nil {
			return nil, err
		}
		decision.DecisionSource = "jit_router"
		action := decision.Actions[0].Action
		span.SetAttributes(
			attribute.String("agent.task.id", task.ID),
			attribute.String("agent.planner.route", "jit_deterministic"),
			attribute.String("agent.planner.action", action),
		)
		log.Info("planning resolved by JIT retrieval router",
			"task_id", task.ID,
			"step", task.StepCount+1,
			"action", action,
			"rag_configured", strings.TrimSpace(config.Get().RAG.SearchURL) != "",
		)
		return decision, nil
	}
	activeScene := p.Scene
	if p.Provider == "" && p.APIKey == "" && p.Model == "" && p.BaseURL == "" {
		activeScene = llmcore.ResolveRoutedScene(ctx, p.Scene)
	}
	if err := llmcore.ReserveTaskLLMCallForConfig(ctx, llmcore.ConfigForScene(activeScene)); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		llmcore.ObserveReliabilityContext(ctx, llmcore.ReliabilityEvent{Kind: llmcore.ReliabilityTaskBudgetRejected, Scene: activeScene})
		return nil, err
	}

	// Resolve credentials at call time so hot-reloaded config (e.g. rotated API
	// keys) is picked up without restarting the server.
	provider, apiKey, model, baseURL, timeout := p.resolveCredentials(activeScene)
	client := p.Client
	if activeScene != "" {
		client = telemetry.NewHTTPClient(timeout)
	}

	span.SetAttributes(
		attribute.String("agent.task.id", task.ID),
		attribute.String("llm.provider", string(provider)),
		attribute.String("llm.model", model),
		attribute.String("llm.logical_scene", p.Scene),
		attribute.String("llm.scene", activeScene),
		attribute.Int("agent.task.step_count", task.StepCount),
	)

	log.Info("starting LLM planning", "task_id", task.ID, "step", task.StepCount+1, "step_count", task.StepCount, "scene", activeScene, "provider", provider, "model", model)
	promptTask := task
	var compressionUsage types.TokenUsage
	threshold := config.Get().LLM.ContextCompressionTraceThreshold
	tokenThreshold := config.Get().LLM.ContextCompressionTokenThreshold
	_, compressionEnabled := config.Get().LLM.Scenes[config.LLMSceneContextCompressor]
	previousSummary, traceStart := traceSinceSummary(task)
	newTraces := task.Trace[traceStart:]

	// Calculate accumulated tokens across new traces for token-budget-based trigger.
	var accumulatedTokens int
	for _, tr := range newTraces {
		accumulatedTokens += tr.TokenUsage.TotalTokens
	}
	traceLimitHit := threshold > 0 && len(newTraces) >= threshold
	tokenLimitHit := tokenThreshold > 0 && accumulatedTokens >= tokenThreshold

	if p.Compressor != nil && compressionEnabled && llmcore.AllowedForTask(config.LLMSceneContextCompressor, task) && (traceLimitHit || tokenLimitHit) {
		reason := "trace_count"
		if tokenLimitHit && !traceLimitHit {
			reason = "token_budget"
		}
		log.Info("triggering context compression", "task_id", task.ID, "reason", reason, "new_traces", len(newTraces), "accumulated_tokens", accumulatedTokens)
		span.AddEvent("context_compression_triggered", trace.WithAttributes(
			attribute.String("compression.reason", reason),
			attribute.Int("compression.new_trace_count", len(newTraces)),
			attribute.Int("compression.accumulated_tokens", accumulatedTokens),
		))

		if summary, usage, compressErr := p.Compressor.Compress(ctx, task); compressErr != nil {
			log.Warn("context compression failed; using original trace", "task_id", task.ID, "error", compressErr)
		} else {
			compressionUsage = usage
			task.Trace = append(task.Trace, types.StepTrace{Step: task.StepCount, Action: "context_summary", Observation: summary})
			copyTask := *task
			copyTask.Trace = []types.StepTrace{{Step: task.StepCount, Action: "context_summary", Observation: summary}}
			promptTask = &copyTask
		}
	} else if previousSummary != "" {
		copyTask := *task
		copyTask.Trace = []types.StepTrace{{Step: task.StepCount, Action: "context_summary", Observation: combinedTraceContext(previousSummary, newTraces)}}
		promptTask = &copyTask
	}

	prov, err := lookupProvider(provider)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "lookup provider failed")
		return nil, err
	}

	userPrompt, promptStats := buildUserPromptWithStats(promptTask)
	if promptTask != task {
		userPrompt += activeSkillPrompt(task)
	}
	req := PlanRequest{
		Client:       client,
		Model:        model,
		APIKey:       apiKey,
		BaseURL:      baseURL,
		SystemPrompt: BuildSystemPrompt(),
		UserPrompt:   userPrompt,
	}

	log.Info("planner prompt prepared",
		"task_id", task.ID,
		"step", task.StepCount+1,
		"user_prompt_bytes", promptStats.UserPromptBytes,
		"memory_count_available", promptStats.MemoryAvailable,
		"memory_count_included", promptStats.MemoryIncluded,
		"memory_bytes_original", promptStats.MemoryOriginalBytes,
		"memory_bytes_included", promptStats.MemoryIncludedBytes,
		"memory_budget_bytes", promptStats.MemoryBudgetBytes,
		"memory_truncated", promptStats.MemoryTruncated,
		"trace_bytes_original", promptStats.TraceOriginalBytes,
		"trace_bytes_included", promptStats.TraceIncludedBytes,
		"trace_truncated", promptStats.TraceTruncated,
	)
	log.Info("sending planning request to provider", "task_id", task.ID, "step", task.StepCount+1, "scene", activeScene, "provider", provider, "base_url", baseURL, "model", model)
	maxRetries, fallbackScene := 0, ""
	if activeScene != "" {
		policy := config.Get().ResolveLLMScene(activeScene)
		maxRetries, fallbackScene = policy.MaxRetries, policy.FallbackScene
	}
	var textValue string
	var usage types.TokenUsage
	primaryStarted := time.Now()
	primaryAttempts := 0
	var primaryUsage types.TokenUsage
	primaryResilience := llmcore.ConfigForScene(activeScene)
	primaryResilience.Provider = string(provider)
	primaryResilience.APIKey = apiKey
	primaryResilience.Model = model
	primaryResilience.BaseURL = baseURL
	for attempt := 0; attempt <= maxRetries; attempt++ {
		primaryAttempts++
		if err = llmcore.BeforeAttempt(ctx, primaryResilience); err != nil {
			break
		}
		var attemptUsage types.TokenUsage
		textValue, attemptUsage, err = prov.Plan(ctx, req, onChunk)
		llmcore.RecordAttempt(ctx, primaryResilience, err)
		usage.PromptTokens += attemptUsage.PromptTokens
		usage.CompletionTokens += attemptUsage.CompletionTokens
		usage.TotalTokens += attemptUsage.TotalTokens
		primaryUsage.PromptTokens += attemptUsage.PromptTokens
		primaryUsage.CompletionTokens += attemptUsage.CompletionTokens
		primaryUsage.TotalTokens += attemptUsage.TotalTokens
		if err == nil {
			break
		}
		if attempt == maxRetries || !llmcore.IsRetryable(err) {
			break
		}
		if budgetErr := llmcore.ConsumeRetryForConfig(ctx, primaryResilience, err); budgetErr != nil {
			err = budgetErr
			break
		}
		if waitErr := llmcore.WaitRetry(ctx, attempt, err); waitErr != nil {
			err = waitErr
			break
		}
	}
	primaryCostUSD := llmcore.EstimateCostUSD(primaryResilience, primaryUsage)
	if costErr := llmcore.RecordTaskLLMCost(ctx, primaryCostUSD); costErr != nil {
		err = costErr
		fallbackScene = ""
	}
	llmcore.ObserveContext(ctx, llmcore.CallEvent{Scene: activeScene, Provider: string(provider), Model: model, Usage: primaryUsage, Duration: time.Since(primaryStarted), Err: err, Attempts: primaryAttempts, FallbackUsed: err != nil && fallbackScene != "", EstimatedCostUSD: primaryCostUSD})
	fallbackAttempted := err != nil && fallbackScene != ""
	activeFallback := fallbackScene
	for err != nil && activeFallback != "" {
		if budgetErr := llmcore.ReserveTaskLLMCallForConfig(ctx, llmcore.ConfigForScene(activeFallback)); budgetErr != nil {
			err = budgetErr
			llmcore.ObserveReliabilityContext(ctx, llmcore.ReliabilityEvent{Kind: llmcore.ReliabilityTaskBudgetRejected, Scene: activeFallback})
			break
		}
		span.SetAttributes(attribute.Bool("llm.fallback.triggered", true), attribute.String("llm.fallback.scene", activeFallback))
		fallback := config.Get().ResolveLLMScene(activeFallback)
		fallbackProvider, lookupErr := lookupProvider(ProviderType(fallback.Provider))
		if lookupErr == nil {
			fallbackReq := req
			fallbackReq.Model, fallbackReq.APIKey, fallbackReq.BaseURL = fallback.Model, fallback.APIKey, fallback.BaseURL
			fallbackReq.Client = telemetry.NewHTTPClient(time.Duration(fallback.TimeoutSeconds) * time.Second)
			fallbackStarted := time.Now()
			fallbackAttempts := 0
			var sceneUsage types.TokenUsage
			fallbackResilience := llmcore.ConfigForScene(activeFallback)
			for attempt := 0; attempt <= fallback.MaxRetries; attempt++ {
				fallbackAttempts++
				if err = llmcore.BeforeAttempt(ctx, fallbackResilience); err != nil {
					break
				}
				var fallbackUsage types.TokenUsage
				textValue, fallbackUsage, err = fallbackProvider.Plan(ctx, fallbackReq, onChunk)
				llmcore.RecordAttempt(ctx, fallbackResilience, err)
				usage.PromptTokens += fallbackUsage.PromptTokens
				usage.CompletionTokens += fallbackUsage.CompletionTokens
				usage.TotalTokens += fallbackUsage.TotalTokens
				sceneUsage.PromptTokens += fallbackUsage.PromptTokens
				sceneUsage.CompletionTokens += fallbackUsage.CompletionTokens
				sceneUsage.TotalTokens += fallbackUsage.TotalTokens
				if err == nil {
					break
				}
				if attempt == fallback.MaxRetries || !llmcore.IsRetryable(err) {
					break
				}
				if budgetErr := llmcore.ConsumeRetryForConfig(ctx, fallbackResilience, err); budgetErr != nil {
					err = budgetErr
					break
				}
				if waitErr := llmcore.WaitRetry(ctx, attempt, err); waitErr != nil {
					err = waitErr
					break
				}
			}
			fallbackCostUSD := llmcore.EstimateCostUSD(fallbackResilience, sceneUsage)
			if costErr := llmcore.RecordTaskLLMCost(ctx, fallbackCostUSD); costErr != nil {
				err = costErr
			}
			llmcore.ObserveContext(ctx, llmcore.CallEvent{Scene: activeFallback, Provider: fallback.Provider, Model: fallback.Model, Usage: sceneUsage, Duration: time.Since(fallbackStarted), Err: err, Attempts: fallbackAttempts, FallbackUsed: err != nil && fallback.FallbackScene != "", EstimatedCostUSD: fallbackCostUSD})
		} else {
			err = lookupErr
			llmcore.ObserveContext(ctx, llmcore.CallEvent{Scene: activeFallback, Provider: fallback.Provider, Model: fallback.Model, Err: err, Attempts: 1, FallbackUsed: fallback.FallbackScene != ""})
		}
		if llmcore.IsTaskBudgetError(err) {
			break
		}
		activeFallback = fallback.FallbackScene
	}
	if fallbackAttempted {
		kind := llmcore.ReliabilityFallbackSucceeded
		if err != nil {
			kind = llmcore.ReliabilityFallbackFailed
		}
		llmcore.ObserveReliabilityContext(ctx, llmcore.ReliabilityEvent{Kind: kind, Scene: activeScene, Provider: string(provider), Model: model, FallbackScene: fallbackScene})
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "planner provider failed")
		log.Error("provider Plan failed", "task_id", task.ID, "provider", provider, "error", err)
		return nil, err
	}
	if fallbackScene != "" {
		span.SetStatus(codes.Ok, "planner call succeeded")
	}

	var decision PlanDecision
	if err := unmarshalDecision(textValue, &decision); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "decision unmarshal failed")
		log.Error("failed to unmarshal decision JSON", "task_id", task.ID, "raw", textValue, "error", err)
		return nil, fmt.Errorf("invalid planner decision: %w", err)
	}
	decision.DecisionSource = "llm"
	if enforceJITRetrieval(task, &decision) {
		log.Warn("planner factual stop adjusted by JIT evidence policy", "task_id", task.ID, "step", task.StepCount+1, "action", decision.Actions[0].Action, "stop", decision.Stop)
	}
	for _, normalized := range normalizeRetrievalActionParameters(task, &decision) {
		log.Info("normalized retrieval action parameters",
			"task_id", task.ID,
			"step", task.StepCount+1,
			"action", normalized.Action,
			"original_id_count", normalized.OriginalCount,
			"pending_id_count", normalized.PendingCount,
			"included_id_count", normalized.IncludedCount,
			"all_already_fetched", normalized.AllAlreadyFetched,
		)
	}

	if validationErr := ValidateDecision(&decision, task); validationErr != nil {
		var argumentErr *ToolArgumentValidationError
		if p.ArgumentRepairer != nil && toolArgumentRepairConfigured() && llmcore.AllowedForTask(config.LLMSceneToolArgumentRepair, task) && errors.As(validationErr, &argumentErr) {
			repaired, repairUsage, repairErr := p.ArgumentRepairer.Repair(ctx, task.Goal, argumentErr.Action, decision.Actions[argumentErr.ActionIndex].Parameters, argumentErr)
			addTokenUsage(&usage, repairUsage)
			if repairErr == nil {
				decision.Actions[argumentErr.ActionIndex].Parameters = repaired
				validationErr = ValidateDecision(&decision, task)
				if validationErr == nil {
					span.AddEvent("tool_arguments_repaired", trace.WithAttributes(attribute.String("tool.action", argumentErr.Action), attribute.Int("tool.action_index", argumentErr.ActionIndex)))
				}
			} else {
				validationErr = fmt.Errorf("%w; tool argument repair failed: %v", validationErr, repairErr)
			}
		}
		if validationErr != nil {
			span.RecordError(validationErr)
			span.SetStatus(codes.Error, "decision validation failed")
			log.Error("validation failed for decision", "task_id", task.ID, "decision", decision, "error", validationErr)
			return nil, validationErr
		}
	}

	var actionNames []string
	for _, ac := range decision.Actions {
		actionNames = append(actionNames, ac.Action)
	}
	span.SetAttributes(
		attribute.StringSlice("agent.planner.actions", actionNames),
		attribute.Bool("agent.planner.stop", decision.Stop),
		attribute.Int("llm.usage.prompt_tokens", usage.PromptTokens),
		attribute.Int("llm.usage.completion_tokens", usage.CompletionTokens),
		attribute.Int("llm.usage.total_tokens", usage.TotalTokens),
	)

	decision.TokenUsage = usage
	decision.TokenUsage.PromptTokens += compressionUsage.PromptTokens
	decision.TokenUsage.CompletionTokens += compressionUsage.CompletionTokens
	decision.TokenUsage.TotalTokens += compressionUsage.TotalTokens
	log.Info("planning completed",
		"task_id", task.ID,
		"step", task.StepCount+1,
		"thought", decision.ThoughtSummary,
		"planned_steps", plannedStepsForLog(task.StepCount+1, decision.Actions),
		"stop", decision.Stop,
		"final_answer", decision.FinalAnswer,
		"num_actions", len(decision.Actions),
		"prompt_tokens", decision.TokenUsage.PromptTokens,
		"completion_tokens", decision.TokenUsage.CompletionTokens,
		"total_tokens", decision.TokenUsage.TotalTokens,
	)
	return &decision, nil
}

func addTokenUsage(total *types.TokenUsage, additional types.TokenUsage) {
	total.PromptTokens += additional.PromptTokens
	total.CompletionTokens += additional.CompletionTokens
	total.TotalTokens += additional.TotalTokens
}

func extractStructuredText(raw map[string]any) (string, error) {
	output, ok := raw["output"].([]any)
	if !ok || len(output) == 0 {
		return "", errors.New("missing output")
	}

	for _, item := range output {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		content, ok := obj["content"].([]any)
		if !ok {
			continue
		}
		for _, c := range content {
			part, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := part["text"].(string); ok && txt != "" {
				return txt, nil
			}
		}
	}

	return "", errors.New("structured text not found")
}

// PlannerDecisionGenAISchema is the genai (Gemini) equivalent of
// PlannerDecisionSchema. Its action enum and parameter set are likewise derived
// from the tool registry, so the OpenAI and Gemini planner paths stay in sync
// automatically as tools are added.
func PlannerDecisionGenAISchema() *genai.Schema {
	registered := tools.DefaultRegistry.List() // sorted by name

	variants := make([]*genai.Schema, 0, len(registered)+1)
	for _, t := range registered {
		paramProps := map[string]*genai.Schema{}
		for name, spec := range t.Parameters() {
			// Derive the genai parameter type from the tool's JSON-Schema spec
			// instead of hardcoding TypeString. This keeps the Gemini schema
			// structurally aligned with the OpenAI PlannerDecisionSchema (which
			// uses the raw spec) so a non-string parameter added to any tool is
			// reflected on both planner paths automatically.
			paramProps[name] = genaiSchemaFromSpec(spec)
		}
		variants = append(variants, genaiActionVariant(t.Name(), paramProps))
	}
	variants = append(variants, genaiActionVariant("none", map[string]*genai.Schema{}))

	// Each element of the actions array mirrors ActionCall (action + parameters).
	// This MUST stay structurally identical to the OpenAI PlannerDecisionSchema:
	// PlanDecision unmarshals into Actions []ActionCall, so a singular
	// action/parameters shape (the previous version) deserialised to zero
	// actions and failed ValidateDecision on every Gemini turn.
	actionItem := &genai.Schema{Type: genai.TypeObject, AnyOf: variants}

	return &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"thought_summary": {
				Type:        genai.TypeString,
				Description: "A brief internal summary of why this next step was chosen, under 30 words.",
			},
			"stop": {
				Type:        genai.TypeBoolean,
				Description: "Whether the agent should stop now.",
			},
			"final_answer": {
				Type:        genai.TypeString,
				Description: "If stop is true, provide a concise final answer; otherwise empty string.",
			},
			"actions": {
				Type:        genai.TypeArray,
				Description: "One or more independent tool actions to execute in parallel. If no tools are needed, use a single 'none' action.",
				Items:       actionItem,
			},
		},
		Required: []string{"thought_summary", "stop", "final_answer", "actions"},
	}
}

func genaiActionVariant(action string, parameters map[string]*genai.Schema) *genai.Schema {
	required := make([]string, 0, len(parameters))
	for name := range parameters {
		required = append(required, name)
	}
	slices.Sort(required)
	return &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"action": {
				Type:        genai.TypeString,
				Enum:        []string{action},
				Description: "The single next action to execute. Use none only when stop is true.",
			},
			"parameters": {
				Type:       genai.TypeObject,
				Properties: parameters,
				Required:   required,
			},
		},
		Required: []string{"action", "parameters"},
	}
}

// genaiSchemaFromSpec converts a tool parameter's JSON-Schema fragment (as
// returned by Tool.Parameters(), e.g. {"type":"string","description":"..."})
// into the equivalent *genai.Schema. Unknown or missing types fall back to
// string, preserving the previous behaviour for tools that omit a type.
func genaiSchemaFromSpec(spec any) *genai.Schema {
	m, ok := spec.(map[string]any)
	if !ok {
		return &genai.Schema{Type: genai.TypeString}
	}

	out := &genai.Schema{Type: genai.TypeString}
	if desc, ok := m["description"].(string); ok {
		out.Description = desc
	}
	switch t, _ := m["type"].(string); t {
	case "integer":
		out.Type = genai.TypeInteger
	case "number":
		out.Type = genai.TypeNumber
	case "boolean":
		out.Type = genai.TypeBoolean
	case "array":
		out.Type = genai.TypeArray
		if items, ok := m["items"]; ok {
			out.Items = genaiSchemaFromSpec(items)
		}
	case "object":
		out.Type = genai.TypeObject
	default: // "string", "", or unknown
		out.Type = genai.TypeString
	}
	return out
}

func unmarshalDecision(textValue string, decision *PlanDecision) error {
	if err := decodeDecisionJSON(textValue, decision); err == nil {
		return nil
	}

	// OpenAI-compatible models occasionally wrap structured output in prose or
	// Markdown. Inspect each complete JSON object instead of taking everything
	// between the first and last braces; the latter can merge a schema echo and
	// a later decision into one invalid candidate.
	var candidateErr error
	for _, candidate := range jsonObjectCandidates(textValue) {
		if err := decodeDecisionJSON(candidate, decision); err == nil {
			log.Info("successfully parsed decision JSON after extracting from raw response")
			return nil
		} else {
			candidateErr = err
		}
	}

	if candidateErr != nil {
		return candidateErr
	}
	return fmt.Errorf("planner response does not contain a JSON object")
}

func decodeDecisionJSON(raw string, decision *PlanDecision) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		// Some compatible providers emit literal newlines in Markdown answers.
		// Escape only string control characters; never guess missing quotes,
		// delimiters, or values. The repaired object still needs full validation.
		repaired := escapeJSONStringControls(raw)
		if repaired == raw {
			return err
		}
		fields = nil
		if repairErr := json.Unmarshal([]byte(repaired), &fields); repairErr != nil {
			return err
		}
		raw = repaired
	}
	for _, required := range []string{"thought_summary", "stop", "final_answer", "actions"} {
		if _, ok := fields[required]; !ok {
			return fmt.Errorf("planner decision missing required field %q", required)
		}
	}
	var parsed PlanDecision
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return err
	}
	*decision = parsed
	return nil
}

func escapeJSONStringControls(raw string) string {
	var out strings.Builder
	inString, escaped := false, false
	start := 0
	const hex = "0123456789abcdef"
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '"' {
			inString = !inString
		} else if inString && c == '\\' {
			escaped = true
		} else if inString && c < 0x20 {
			out.WriteString(raw[start:i])
			out.WriteString(`\u00`)
			out.WriteByte(hex[c>>4])
			out.WriteByte(hex[c&0xf])
			start = i + 1
		}
	}
	if start == 0 {
		return raw
	}
	out.WriteString(raw[start:])
	return out.String()
}

func jsonObjectCandidates(value string) []string {
	var result []string
	start := -1
	depth := 0
	inString := false
	escaped := false
	for index := 0; index < len(value); index++ {
		current := value[index]
		if start < 0 {
			if current == '{' {
				start = index
				depth = 1
				inString = false
				escaped = false
			}
			continue
		}
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch current {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch current {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				result = append(result, value[start:index+1])
				start = -1
			}
		}
	}
	return result
}

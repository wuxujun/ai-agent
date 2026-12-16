package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type Config struct {
	Scene                          string
	Provider                       string
	APIKey                         string
	Model                          string
	BaseURL                        string
	Timeout                        time.Duration
	FallbackScene                  string
	MaxRetries                     int
	MinRemainingTokens             int
	CircuitBreakerFailureThreshold int
	CircuitBreakerCooldown         time.Duration
	RetryBudgetPerMinute           int
	InputCostPerMillionUSD         float64
	OutputCostPerMillionUSD        float64
	MaxOutputTokens                int
	// StrictJSONSchema asks native transports that cannot fully express a JSON
	// schema to apply deterministic local schema validation to the provider's
	// raw response before decoding it. The zero value preserves the historic
	// permissive decoding behavior for existing callers.
	StrictJSONSchema bool
}

// ErrStructuredOutput marks a provider response that could not be parsed into
// the caller's declared structured-output contract. It deliberately carries no
// provider response text.
var ErrStructuredOutput = errors.New("structured LLM output is invalid")

type StructuredCaller interface {
	CallJSON(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error)
}

// StreamingStructuredCaller optionally exposes raw structured JSON deltas.
// Callers that do not implement it continue to work through CallJSON.
type StreamingStructuredCaller interface {
	CallJSONStream(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any, onChunk func(string)) (types.TokenUsage, error)
}

type streamingOutputError struct{ cause error }

func (e *streamingOutputError) Error() string {
	return "structured stream interrupted after output began: " + e.cause.Error()
}
func (e *streamingOutputError) Unwrap() error { return e.cause }

type VisionInput struct {
	MIMEType string
	Data     []byte
}

type VisionStructuredCaller interface {
	CallVisionJSON(ctx context.Context, cfg Config, systemPrompt, userPrompt string, image VisionInput, schema map[string]any, dest any) (types.TokenUsage, error)
}

type CallEvent struct {
	Scene, Provider, Model string
	Usage                  types.TokenUsage
	Duration               time.Duration
	Err                    error
	Attempts               int
	FallbackUsed           bool
	EstimatedCostUSD       float64
}

type Observer interface{ ObserveLLMCall(CallEvent) }

type ContextObserver interface {
	ObserveLLMCallContext(context.Context, CallEvent)
}

type ReliabilityEventKind string

const (
	ReliabilityCircuitOpened        ReliabilityEventKind = "circuit_opened"
	ReliabilityCircuitRejected      ReliabilityEventKind = "circuit_rejected"
	ReliabilityRetryBudgetExhausted ReliabilityEventKind = "retry_budget_exhausted"
	ReliabilityFallbackSucceeded    ReliabilityEventKind = "fallback_succeeded"
	ReliabilityFallbackFailed       ReliabilityEventKind = "fallback_failed"
	ReliabilityTaskBudgetRejected   ReliabilityEventKind = "task_budget_rejected"
)

type ReliabilityEvent struct {
	Kind                   ReliabilityEventKind
	Scene, Provider, Model string
	FallbackScene          string
}

type ReliabilityObserver interface {
	ObserveLLMReliability(context.Context, ReliabilityEvent)
}

type runtimeContextKey struct{}
type maxOutputTokensContextKey struct{}

// Runtime owns the caller and observer used for a set of LLM calls. Create an
// instance when dependency isolation matters; package-level functions below
// delegate to defaultRuntime for backward compatibility.
type Runtime struct {
	mu               sync.RWMutex
	caller           StructuredCaller
	observer         Observer
	callerRevision   uint64
	observerRevision uint64
	resilienceMu     sync.Mutex
	breakers         map[string]*circuitState
	retryWindowStart time.Time
	retriesUsed      int
	now              func() time.Time
}

var defaultRuntime = NewRuntime(nativeStructuredCaller{}, nil)

func NewRuntime(caller StructuredCaller, observer Observer) *Runtime {
	if caller == nil {
		panic("llm: cannot create a runtime with a nil structured caller")
	}
	return &Runtime{caller: caller, observer: observer, breakers: make(map[string]*circuitState), now: time.Now}
}

// NewDefaultRuntime creates an isolated runtime backed by the built-in HTTP
// structured caller.
func NewDefaultRuntime(observer Observer) *Runtime {
	return NewRuntime(nativeStructuredCaller{}, observer)
}

// WithRuntime binds an LLM runtime to a context. Derived contexts retain the
// runtime, allowing request-scoped dependencies to reach background helpers.
func WithRuntime(ctx context.Context, runtime *Runtime) context.Context {
	if runtime == nil {
		panic("llm: cannot bind a nil runtime")
	}
	return context.WithValue(ctx, runtimeContextKey{}, runtime)
}

func RuntimeFromContext(ctx context.Context) *Runtime {
	if ctx != nil {
		if runtime, ok := ctx.Value(runtimeContextKey{}).(*Runtime); ok && runtime != nil {
			return runtime
		}
	}
	return defaultRuntime
}

// WithMaxOutputTokens applies a per-call hard output bound without mutating a
// frozen scene configuration. Native transports receive the stricter of this
// bound and any bound already present in Config.
func WithMaxOutputTokens(ctx context.Context, limit int) context.Context {
	if limit <= 0 {
		return ctx
	}
	return context.WithValue(ctx, maxOutputTokensContextKey{}, limit)
}

func MaxOutputTokensFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	limit, _ := ctx.Value(maxOutputTokensContextKey{}).(int)
	return limit
}

// RegisterStructuredCaller replaces the process-wide caller and returns an
// idempotent restore function. A stale restore cannot overwrite a caller that
// was registered later.
func RegisterStructuredCaller(value StructuredCaller) func() {
	return defaultRuntime.registerCaller(value)
}

func (r *Runtime) registerCaller(value StructuredCaller) func() {
	if value == nil {
		panic("llm: cannot register a nil structured caller")
	}
	r.mu.Lock()
	previous := r.caller
	r.caller = value
	r.callerRevision++
	revision := r.callerRevision
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.callerRevision == revision {
				r.caller = previous
				r.callerRevision++
			}
		})
	}
}

// RegisterObserver replaces the process-wide observer and returns an
// idempotent restore function. Passing nil intentionally disables observation.
func RegisterObserver(value Observer) func() {
	return defaultRuntime.registerObserver(value)
}

func (r *Runtime) registerObserver(value Observer) func() {
	r.mu.Lock()
	previous := r.observer
	r.observer = value
	r.observerRevision++
	revision := r.observerRevision
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.observerRevision == revision {
				r.observer = previous
				r.observerRevision++
			}
		})
	}
}

func ConfigForScene(scene string) Config {
	return ConfigForSceneFrom(config.Get(), scene)
}

// ConfigForSceneFrom resolves one scene from the supplied immutable
// configuration snapshot without reading the process-wide configuration.
func ConfigForSceneFrom(current *config.Config, scene string) Config {
	if current == nil {
		return Config{Scene: scene}
	}
	resolved := current.ResolveLLMScene(scene)
	return Config{
		Scene:                          scene,
		Provider:                       resolved.Provider,
		APIKey:                         resolved.APIKey,
		Model:                          resolved.Model,
		BaseURL:                        resolved.BaseURL,
		Timeout:                        time.Duration(resolved.TimeoutSeconds) * time.Second,
		FallbackScene:                  resolved.FallbackScene,
		MaxRetries:                     resolved.MaxRetries,
		MinRemainingTokens:             resolved.MinRemainingTokens,
		CircuitBreakerFailureThreshold: current.LLM.CircuitBreakerFailureThreshold,
		CircuitBreakerCooldown:         time.Duration(current.LLM.CircuitBreakerCooldownSeconds) * time.Second,
		RetryBudgetPerMinute:           current.LLM.RetryBudgetPerMinute,
		InputCostPerMillionUSD:         resolved.InputCostPerMillionUSD,
		OutputCostPerMillionUSD:        resolved.OutputCostPerMillionUSD,
	}
}

func CallJSON(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error) {
	return RuntimeFromContext(ctx).CallJSON(ctx, cfg, systemPrompt, userPrompt, schema, dest)
}

// CallJSONExact invokes the supplied configuration without applying context
// routing. It is intended for callers that already resolved and froze a scene.
func CallJSONExact(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error) {
	return RuntimeFromContext(ctx).CallJSONExact(ctx, cfg, systemPrompt, userPrompt, schema, dest)
}

func CallJSONStream(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any, onChunk func(string)) (types.TokenUsage, error) {
	return RuntimeFromContext(ctx).CallJSONStream(ctx, cfg, systemPrompt, userPrompt, schema, dest, onChunk)
}

func CallVisionJSON(ctx context.Context, cfg Config, systemPrompt, userPrompt string, image VisionInput, schema map[string]any, dest any) (types.TokenUsage, error) {
	return RuntimeFromContext(ctx).CallVisionJSON(ctx, cfg, systemPrompt, userPrompt, image, schema, dest)
}

func Observe(event CallEvent) {
	defaultRuntime.Observe(event)
}

func ObserveContext(ctx context.Context, event CallEvent) {
	RuntimeFromContext(ctx).ObserveContext(ctx, event)
}

func (r *Runtime) Observe(event CallEvent) {
	r.ObserveContext(context.Background(), event)
}

func (r *Runtime) ObserveContext(ctx context.Context, event CallEvent) {
	logLLMCall(ctx, event)
	r.mu.RLock()
	activeObserver := r.observer
	r.mu.RUnlock()
	if activeObserver == nil {
		return
	}
	if contextual, ok := activeObserver.(ContextObserver); ok {
		contextual.ObserveLLMCallContext(ctx, event)
		return
	}
	activeObserver.ObserveLLMCall(event)
}

func ObserveReliabilityContext(ctx context.Context, event ReliabilityEvent) {
	RuntimeFromContext(ctx).ObserveReliability(ctx, event)
}

func (r *Runtime) ObserveReliability(ctx context.Context, event ReliabilityEvent) {
	r.mu.RLock()
	activeObserver := r.observer
	r.mu.RUnlock()
	if observer, ok := activeObserver.(ReliabilityObserver); ok {
		observer.ObserveLLMReliability(ctx, event)
	}
}

func EstimateCostUSD(cfg Config, usage types.TokenUsage) float64 {
	return float64(usage.PromptTokens)*cfg.InputCostPerMillionUSD/1_000_000 + float64(usage.CompletionTokens)*cfg.OutputCostPerMillionUSD/1_000_000
}

// ConservativeInputTokenUpperBound bounds structured-request input without
// relying on a provider tokenizer. A tokenizer cannot emit more tokens than
// the UTF-8 byte count; schema and framing overhead are included explicitly.
func ConservativeInputTokenUpperBound(systemPrompt, userPrompt string, schema map[string]any) (int, error) {
	rawSchema, err := json.Marshal(schema)
	if err != nil {
		return 0, fmt.Errorf("marshal structured schema for token bound: %w", err)
	}
	const framingBytes = 1024
	// Some compatible transports include the schema in both the prompt and
	// response_format, so count it twice for a protocol-neutral upper bound.
	return len([]byte(systemPrompt)) + len([]byte(userPrompt)) + 2*len(rawSchema) + framingBytes, nil
}

func (r *Runtime) CallJSON(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error) {
	logicalScene := cfg.Scene
	cfg = ResolveRoutedConfig(ctx, cfg)
	if logicalScene != cfg.Scene {
		trace.SpanFromContext(ctx).AddEvent("llm.route.selected", trace.WithAttributes(
			attribute.String("llm.logical_scene", logicalScene),
			attribute.String("llm.scene", cfg.Scene),
		))
	}
	return r.callStructured(ctx, cfg, map[string]bool{}, func(callCtx context.Context, caller StructuredCaller, active Config) (types.TokenUsage, error) {
		return caller.CallJSON(callCtx, active, systemPrompt, userPrompt, schema, dest)
	})
}

// CallJSONExact invokes the supplied configuration without applying context
// routing. Retry, budget, fallback, telemetry, and observation behavior remain
// identical to CallJSON.
func (r *Runtime) CallJSONExact(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error) {
	return r.callStructured(ctx, cfg, map[string]bool{}, func(callCtx context.Context, caller StructuredCaller, active Config) (types.TokenUsage, error) {
		return caller.CallJSON(callCtx, active, systemPrompt, userPrompt, schema, dest)
	})
}

func (r *Runtime) CallJSONStream(ctx context.Context, cfg Config, systemPrompt, userPrompt string, schema map[string]any, dest any, onChunk func(string)) (types.TokenUsage, error) {
	logicalScene := cfg.Scene
	cfg = ResolveRoutedConfig(ctx, cfg)
	if logicalScene != cfg.Scene {
		trace.SpanFromContext(ctx).AddEvent("llm.route.selected", trace.WithAttributes(
			attribute.String("llm.logical_scene", logicalScene),
			attribute.String("llm.scene", cfg.Scene),
		))
	}
	streamStarted := false
	wrappedChunk := func(chunk string) {
		if chunk == "" {
			return
		}
		streamStarted = true
		onChunk(chunk)
	}
	return r.callStructured(ctx, cfg, map[string]bool{}, func(callCtx context.Context, caller StructuredCaller, active Config) (types.TokenUsage, error) {
		if streamStarted {
			return types.TokenUsage{}, &streamingOutputError{cause: errors.New("retry suppressed to avoid duplicate streamed output")}
		}
		if streaming, ok := caller.(StreamingStructuredCaller); ok && onChunk != nil {
			usage, err := streaming.CallJSONStream(callCtx, active, systemPrompt, userPrompt, schema, dest, wrappedChunk)
			if err != nil && streamStarted {
				return usage, &streamingOutputError{cause: err}
			}
			return usage, err
		}
		return caller.CallJSON(callCtx, active, systemPrompt, userPrompt, schema, dest)
	})
}

func (r *Runtime) CallVisionJSON(ctx context.Context, cfg Config, systemPrompt, userPrompt string, image VisionInput, schema map[string]any, dest any) (types.TokenUsage, error) {
	logicalScene := cfg.Scene
	cfg = ResolveRoutedConfig(ctx, cfg)
	if logicalScene != cfg.Scene {
		trace.SpanFromContext(ctx).AddEvent("llm.route.selected", trace.WithAttributes(attribute.String("llm.logical_scene", logicalScene), attribute.String("llm.scene", cfg.Scene)))
	}
	return r.callStructured(ctx, cfg, map[string]bool{}, func(callCtx context.Context, caller StructuredCaller, active Config) (types.TokenUsage, error) {
		visionCaller, ok := caller.(VisionStructuredCaller)
		if !ok {
			return types.TokenUsage{}, fmt.Errorf("structured LLM caller does not support vision input")
		}
		return visionCaller.CallVisionJSON(callCtx, active, systemPrompt, userPrompt, image, schema, dest)
	})
}

type structuredInvocation func(context.Context, StructuredCaller, Config) (types.TokenUsage, error)

func (r *Runtime) callStructured(ctx context.Context, cfg Config, visited map[string]bool, invoke structuredInvocation) (types.TokenUsage, error) {
	if limit := MaxOutputTokensFromContext(ctx); limit > 0 && (cfg.MaxOutputTokens <= 0 || limit < cfg.MaxOutputTokens) {
		cfg.MaxOutputTokens = limit
	}
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}
	started := time.Now()
	ctx, span := otel.Tracer("ai-agent/llm").Start(ctx, "llm.structured_call")
	defer span.End()
	span.SetAttributes(attribute.String("llm.scene", cfg.Scene), attribute.String("llm.provider", cfg.Provider), attribute.String("llm.model", cfg.Model))
	applyLangfuseSpanAttributes(ctx, span, cfg)
	if err := ReserveTaskLLMCallForConfig(ctx, cfg); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		r.ObserveReliability(ctx, reliabilityEvent(ReliabilityTaskBudgetRejected, cfg, ""))
		return types.TokenUsage{}, err
	}
	r.mu.RLock()
	active := r.caller
	r.mu.RUnlock()
	if active == nil {
		err := fmt.Errorf("structured LLM caller is not registered")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		r.ObserveContext(ctx, CallEvent{Scene: cfg.Scene, Provider: cfg.Provider, Model: cfg.Model, Duration: time.Since(started), Err: err})
		return types.TokenUsage{}, err
	}
	var usage types.TokenUsage
	var err error
	attempts := 0
	for attempt := 0; attempt <= cfg.MaxRetries; attempt++ {
		attempts++
		if err = r.beforeAttempt(cfg); err != nil {
			var circuitErr *CircuitOpenError
			if errors.As(err, &circuitErr) {
				r.ObserveReliability(ctx, reliabilityEvent(ReliabilityCircuitRejected, cfg, ""))
			}
			break
		}
		var attemptUsage types.TokenUsage
		attemptUsage, err = invoke(ctx, active, cfg)
		if r.recordAttempt(cfg, err) {
			r.ObserveReliability(ctx, reliabilityEvent(ReliabilityCircuitOpened, cfg, ""))
		}
		usage.PromptTokens += attemptUsage.PromptTokens
		usage.CompletionTokens += attemptUsage.CompletionTokens
		usage.TotalTokens += attemptUsage.TotalTokens
		if err == nil {
			break
		}
		span.SetAttributes(attribute.Int("llm.retry.attempt", attempt))
		if attempt == cfg.MaxRetries || !IsRetryable(err) {
			break
		}
		if !r.consumeRetry(cfg.RetryBudgetPerMinute) {
			err = &RetryBudgetError{Cause: err}
			r.ObserveReliability(ctx, reliabilityEvent(ReliabilityRetryBudgetExhausted, cfg, ""))
			break
		}
		if waitErr := WaitRetry(ctx, attempt, err); waitErr != nil {
			err = waitErr
			break
		}
	}
	span.SetAttributes(attribute.Int("llm.usage.prompt_tokens", usage.PromptTokens), attribute.Int("llm.usage.completion_tokens", usage.CompletionTokens), attribute.Int("llm.usage.total_tokens", usage.TotalTokens))
	estimatedCostUSD := EstimateCostUSD(cfg, usage)
	if costErr := RecordTaskLLMCost(ctx, estimatedCostUSD); costErr != nil {
		err = costErr
	}
	r.ObserveContext(ctx, CallEvent{Scene: cfg.Scene, Provider: cfg.Provider, Model: cfg.Model, Usage: usage, Duration: time.Since(started), Err: err, Attempts: attempts, FallbackUsed: err != nil && cfg.FallbackScene != "", EstimatedCostUSD: estimatedCostUSD})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		var streamErr *streamingOutputError
		if cfg.FallbackScene != "" && !visited[cfg.FallbackScene] && !IsTaskBudgetError(err) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil &&
			!errors.As(err, &streamErr) {
			visited[cfg.Scene] = true
			visited[cfg.FallbackScene] = true
			span.SetAttributes(attribute.Bool("llm.fallback.triggered", true), attribute.String("llm.fallback.scene", cfg.FallbackScene))
			fallbackUsage, fallbackErr := r.callStructured(ctx, ConfigForScene(cfg.FallbackScene), visited, invoke)
			usage.PromptTokens += fallbackUsage.PromptTokens
			usage.CompletionTokens += fallbackUsage.CompletionTokens
			usage.TotalTokens += fallbackUsage.TotalTokens
			if fallbackErr == nil {
				r.ObserveReliability(ctx, reliabilityEvent(ReliabilityFallbackSucceeded, cfg, cfg.FallbackScene))
				span.SetStatus(codes.Ok, "fallback succeeded")
				return usage, nil
			}
			r.ObserveReliability(ctx, reliabilityEvent(ReliabilityFallbackFailed, cfg, cfg.FallbackScene))
			return usage, fmt.Errorf("scene %s failed: %v; fallback scene %s failed: %w", cfg.Scene, err, cfg.FallbackScene, fallbackErr)
		}
	}
	return usage, err
}

func AllowedForTask(scene string, task *types.Task) bool {
	return allowedForTaskWithReserve(scene, task, 0)
}

func allowedForTaskWithReserve(scene string, task *types.Task, auditReserve int) bool {
	if task == nil || task.TokenBudget <= 0 {
		return true
	}
	limit := task.TokenBudget
	if !IsAnswerAuditScene(scene) {
		if auditReserve > limit {
			auditReserve = limit
		}
		limit -= auditReserve
	}
	minimum := ConfigForScene(scene).MinRemainingTokens
	used := 0
	for _, trace := range task.Trace {
		used += trace.TokenUsage.TotalTokens
	}
	if used >= limit {
		return false
	}
	return limit-used >= minimum
}

func IsAnswerAuditScene(scene string) bool {
	switch scene {
	case config.LLMSceneCitationVerifier,
		config.LLMSceneFactFreshnessChecker,
		config.LLMSceneNumericConsistencyChecker,
		config.LLMSceneAnswerUncertaintyCalibrator,
		config.LLMSceneSafetyGuard:
		return true
	default:
		return false
	}
}

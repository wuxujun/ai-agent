package llm

import (
	"context"

	"github.com/wuxujun/ai-agent/internal/logger"
)

// logLLMCall writes one line per completed LLM call (after retries), so the
// latency and token usage seen by metrics also appear in the logs. Prompts
// and completions are never logged.
func logLLMCall(ctx context.Context, event CallEvent) {
	log := logger.Component("llm")
	attrs := []any{
		"task_id", logger.TaskID(ctx),
		"scene", event.Scene,
		"provider", event.Provider,
		"model", event.Model,
		"duration_ms", event.Duration.Milliseconds(),
		"attempts", event.Attempts,
		"prompt_tokens", event.Usage.PromptTokens,
		"completion_tokens", event.Usage.CompletionTokens,
		"total_tokens", event.Usage.TotalTokens,
	}
	if event.FallbackUsed {
		attrs = append(attrs, "fallback_used", true)
	}
	if event.EstimatedCostUSD > 0 {
		attrs = append(attrs, "estimated_cost_usd", event.EstimatedCostUSD)
	}
	if event.Err != nil {
		log.WarnContext(ctx, "llm call failed", append(attrs, "error", event.Err)...)
		return
	}
	log.InfoContext(ctx, "llm call completed", attrs...)
}

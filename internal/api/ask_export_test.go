package api

import (
	"context"

	"github.com/wuxujun/ai-agent/internal/askpipeline"
	"github.com/wuxujun/ai-agent/internal/promptguard"
)

// SetAskTestHooks replaces the ask model, tool lookup, embedding and prompt
// guard for HTTP tests.
func SetAskTestHooks(llm askpipeline.LLM, lookup askpipeline.ToolLookup, embed func(context.Context, string) ([]float32, error), guard promptguard.Detector) func() {
	previous := askTestHooks
	askTestHooks = &askHooks{llm: llm, lookup: lookup, embed: embed, guard: guard}
	return func() { askTestHooks = previous }
}

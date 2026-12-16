// Package askpipeline implements the read-only question pipeline behind
// POST /api/ask: refine the question, search several sources in parallel,
// review whether the evidence answers the original question, iterate on the
// gaps, and compose a cited answer. It never executes side-effecting tools.
package askpipeline

import (
	"context"

	"github.com/wuxujun/ai-agent/internal/config"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/types"
)

// Evidence is one retrieved item. Label (E1, E2, ...) is assigned by the
// pipeline and is the only identifier the LLM may cite.
type Evidence struct {
	Label   string  `json:"label"`
	ID      string  `json:"id"`
	Source  string  `json:"source"`
	Title   string  `json:"title,omitempty"`
	URI     string  `json:"uri,omitempty"`
	Snippet string  `json:"-"`
	Score   float64 `json:"score,omitempty"`
	// Index is the Meilisearch index a history memory is routed to (session
	// index when it has a session_id, default index otherwise). Empty when the
	// item is not a memory or Meilisearch is not the configured memory search.
	Index string `json:"index,omitempty"`
	// Expanded is true when the snippet was replaced by fuller text.
	Expanded bool `json:"expanded,omitempty"`
}

// Query is one search request sent to a Source.
type Query struct {
	Text  string
	TopK  int
	Round int
}

// Source searches one backend. Implementations must be read-only and must
// scope results to the tenant bound in ctx.
type Source interface {
	Name() string
	Search(ctx context.Context, q Query) ([]Evidence, error)
}

// multiQuery marks sources that may be called once per refined query. Other
// sources receive only the first query of each round, which keeps local
// retrieval tools within their per-task call limits.
type multiQuery interface{ MultiQuery() bool }

// Expander replaces a short snippet (e.g. a Wiki summary) with fuller text.
// The pipeline calls it for a bounded number of items when review reports
// gaps. Implementations must be read-only and tenant-scoped like sources.
type Expander interface {
	// CanExpand reports whether ev belongs to this expander.
	CanExpand(ev Evidence) bool
	Expand(ctx context.Context, ev Evidence) (string, error)
}

// LLM is the structured model call used by the three LLM steps.
type LLM interface {
	CallJSON(ctx context.Context, scene, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error)
}

// DefaultLLM routes through the shared llm runtime and scene configuration.
type DefaultLLM struct{}

func (DefaultLLM) CallJSON(ctx context.Context, scene, systemPrompt, userPrompt string, schema map[string]any, dest any) (types.TokenUsage, error) {
	return llmcore.CallJSON(ctx, llmcore.ConfigForScene(scene), systemPrompt, userPrompt, schema, dest)
}

// StreamingLLM is optionally implemented by an LLM that can stream the raw
// structured output. onChunk receives raw model text (JSON fragments).
// Providers without streaming fall back to a single non-streamed call.
type StreamingLLM interface {
	CallJSONStream(ctx context.Context, scene, systemPrompt, userPrompt string, schema map[string]any, dest any, onChunk func(string)) (types.TokenUsage, error)
}

func (DefaultLLM) CallJSONStream(ctx context.Context, scene, systemPrompt, userPrompt string, schema map[string]any, dest any, onChunk func(string)) (types.TokenUsage, error) {
	return llmcore.CallJSONStream(ctx, llmcore.ConfigForScene(scene), systemPrompt, userPrompt, schema, dest, onChunk)
}

const (
	SceneRefine  = config.LLMSceneRAGQueryRewriter
	SceneReview  = config.LLMSceneAnswerVerifier
	SceneCompose = config.LLMSceneTaskFinalizer
)

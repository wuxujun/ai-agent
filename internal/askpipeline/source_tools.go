package askpipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/tools"
)

// ToolLookup resolves a registered tool; tests inject a fake registry.
type ToolLookup func(name string) (tools.Tool, bool)

// ToolSource adapts a registered read-only tool to Source. The tool runs with
// the retrieval execution context already bound to ctx (task + tenant), so
// tool-level tenant checks, caches and call limits still apply.
type ToolSource struct {
	Label      string
	Tool       string
	QueryParam string
	TopKParam  string
	Defaults   map[string]any
	Parser     string
	Lookup     ToolLookup
	// Multi allows one call per refined query (remote MCP sources).
	Multi bool
}

func (s *ToolSource) Name() string     { return s.Label }
func (s *ToolSource) MultiQuery() bool { return s.Multi }

func (s *ToolSource) Search(ctx context.Context, q Query) ([]Evidence, error) {
	lookup := s.Lookup
	if lookup == nil {
		lookup = tools.Get
	}
	tool, ok := lookup(s.Tool)
	if !ok {
		return nil, fmt.Errorf("tool %s is not registered", s.Tool)
	}
	if !tools.IsParallelSafe(tool) {
		// Refuse anything that is not explicitly low-risk (and read-only for
		// MCP). The ask pipeline never routes through the approval flow.
		return nil, fmt.Errorf("tool %s is not a read-only low-risk tool", s.Tool)
	}
	params := make(map[string]any, len(s.Defaults)+2)
	for k, v := range s.Defaults {
		params[k] = v
	}
	queryParam := s.QueryParam
	if queryParam == "" {
		queryParam = "query"
	}
	params[queryParam] = q.Text
	if s.TopKParam != "" && q.TopK > 0 {
		params[s.TopKParam] = q.TopK
	}
	type validator interface{ Validate(map[string]any) error }
	if v, ok := tool.(validator); ok {
		if err := v.Validate(params); err != nil {
			return nil, err
		}
	}
	result, err := tool.Execute(ctx, "", params)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	items, err := parseToolResult(s.Parser, s.Label, result)
	if err != nil {
		return nil, err
	}
	if q.TopK > 0 && len(items) > q.TopK {
		items = items[:q.TopK]
	}
	return items, nil
}

func parseToolResult(parser, label string, result *tools.ToolResult) ([]Evidence, error) {
	switch parser {
	case "xkt_rag":
		return parseXKTRAG(label, result.Structured, result.Observation)
	case "xkt_wiki":
		return parseXKTWiki(label, result.Structured, result.Observation)
	case "local_candidates":
		return parseLocalCandidates(label, result.Observation)
	case "", "text":
		text := strings.TrimSpace(result.Observation)
		if text == "" {
			return nil, nil
		}
		return []Evidence{{ID: result.Query, Source: label, Title: label, Snippet: text}}, nil
	default:
		return nil, fmt.Errorf("unknown ask parser %q", parser)
	}
}

// structuredOrText prefers structuredContent; some servers only return the
// same JSON as text content.
func structuredOrText(structured json.RawMessage, observation string) []byte {
	if len(structured) > 0 && string(structured) != "null" {
		return structured
	}
	return []byte(strings.TrimSpace(observation))
}

func parseXKTRAG(label string, structured json.RawMessage, observation string) ([]Evidence, error) {
	var payload struct {
		OK     bool `json:"ok"`
		Chunks []struct {
			ChunkID string  `json:"chunk_id"`
			Title   string  `json:"title"`
			URL     string  `json:"url"`
			Score   float64 `json:"score"`
			Content string  `json:"content"`
		} `json:"chunks"`
		Sources []struct {
			SourceID string  `json:"source_id"`
			Title    string  `json:"title"`
			URL      string  `json:"url"`
			Score    float64 `json:"score"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(structuredOrText(structured, observation), &payload); err != nil {
		return nil, fmt.Errorf("decode rag_search result: %w", err)
	}
	if !payload.OK {
		return nil, nil
	}
	items := make([]Evidence, 0, len(payload.Chunks))
	for _, c := range payload.Chunks {
		items = append(items, Evidence{ID: c.ChunkID, Source: label, Title: c.Title, URI: c.URL, Snippet: c.Content, Score: c.Score})
	}
	if len(items) == 0 {
		// Source-level metadata only: usable for citations, weak as evidence.
		for _, s := range payload.Sources {
			items = append(items, Evidence{ID: s.SourceID, Source: label, Title: s.Title, URI: s.URL, Snippet: "(source metadata only) " + s.Title, Score: s.Score * 0.5})
		}
	}
	return items, nil
}

func parseXKTWiki(label string, structured json.RawMessage, observation string) ([]Evidence, error) {
	var payload struct {
		Items []struct {
			PageID   string  `json:"page_id"`
			Title    string  `json:"title"`
			Summary  string  `json:"summary"`
			Category string  `json:"category"`
			Score    float64 `json:"score"`
		} `json:"items"`
	}
	if err := json.Unmarshal(structuredOrText(structured, observation), &payload); err != nil {
		return nil, fmt.Errorf("decode wiki_search result: %w", err)
	}
	items := make([]Evidence, 0, len(payload.Items))
	for _, it := range payload.Items {
		uri := ""
		if it.PageID != "" {
			uri = "xkt-wiki://" + it.PageID
		}
		title := it.Title
		if it.Category != "" {
			title = it.Category + " / " + it.Title
		}
		items = append(items, Evidence{ID: it.PageID, Source: label, Title: title, URI: uri, Snippet: it.Summary, Score: it.Score})
	}
	return items, nil
}

// parseLocalCandidates decodes the {"results":[...]} observation produced by
// the built-in rag_search, memory_search and wiki_search tools.
func parseLocalCandidates(label, observation string) ([]Evidence, error) {
	var payload struct {
		Results []struct {
			ID      string  `json:"id"`
			Title   string  `json:"title"`
			Snippet string  `json:"snippet"`
			Source  string  `json:"source"`
			Score   float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(observation)), &payload); err != nil {
		return nil, fmt.Errorf("decode %s candidates: %w", label, err)
	}
	items := make([]Evidence, 0, len(payload.Results))
	for _, r := range payload.Results {
		items = append(items, Evidence{ID: r.ID, Source: label, Title: r.Title, URI: r.Source, Snippet: r.Snippet, Score: r.Score})
	}
	return items, nil
}

// SourcesFromConfig builds the configured tool-backed sources. History is
// built separately because it needs the store and session.
func SourcesFromConfig(cfg config.AskConfig, lookup ToolLookup) []Source {
	var sources []Source
	if cfg.Sources.RAG {
		sources = append(sources, &ToolSource{Label: "rag", Tool: "rag_search", TopKParam: "top_k", Parser: "local_candidates", Lookup: lookup})
	}
	if cfg.Sources.Wiki {
		sources = append(sources, &ToolSource{Label: "wiki", Tool: "wiki_search", TopKParam: "top_k", Parser: "local_candidates", Lookup: lookup})
	}
	for _, m := range cfg.Sources.MCP {
		label := strings.TrimSpace(m.Label)
		if label == "" {
			label = "mcp:" + m.Tool
		}
		topKParam := ""
		if _, ok := m.Defaults["top_k"]; ok {
			topKParam = "top_k"
		}
		sources = append(sources, &ToolSource{
			Label: label, Tool: strings.TrimSpace(m.Tool), QueryParam: m.QueryParam, TopKParam: topKParam,
			Defaults: m.Defaults, Parser: m.Parser, Lookup: lookup, Multi: true,
		})
	}
	return sources
}

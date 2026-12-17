package askpipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/tools"
)

// LocalWikiExpander reads full pages through the built-in wiki_fetch tool.
// wiki_fetch only accepts candidate IDs that wiki_search returned within the
// same task, so it can never read a page the search did not surface.
type LocalWikiExpander struct {
	Label  string // evidence Source handled, default "wiki"
	Lookup ToolLookup
}

func (e *LocalWikiExpander) label() string {
	if e.Label == "" {
		return "wiki"
	}
	return e.Label
}

func (e *LocalWikiExpander) CanExpand(ev Evidence) bool {
	return ev.Source == e.label() && strings.HasPrefix(ev.ID, "wiki-")
}

func (e *LocalWikiExpander) Expand(ctx context.Context, ev Evidence) (string, error) {
	result, err := runReadOnlyTool(ctx, e.Lookup, "wiki_fetch", map[string]any{"ids": []any{ev.ID}})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, item := range result.Evidence {
		for _, line := range item.Lines {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String()), nil
}

// MCPWikiPageExpander reads a full page through an MCP wiki_get_page tool
// using the page_id from a xkt_wiki search result.
type MCPWikiPageExpander struct {
	Label  string // evidence Source handled, e.g. "mcp:xkt:wiki"
	Tool   string // e.g. "mcp_xkt_wiki_get_page"
	Lookup ToolLookup
}

func (e *MCPWikiPageExpander) CanExpand(ev Evidence) bool {
	return ev.Source == e.Label && ev.ID != ""
}

func (e *MCPWikiPageExpander) Expand(ctx context.Context, ev Evidence) (string, error) {
	result, err := runReadOnlyTool(ctx, e.Lookup, e.Tool, map[string]any{"page_id": ev.ID})
	if err != nil {
		return "", err
	}
	var page struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(structuredOrText(result.Structured, result.Observation), &page); err != nil {
		return "", fmt.Errorf("decode wiki_get_page result: %w", err)
	}
	return strings.TrimSpace(page.Content), nil
}

func runReadOnlyTool(ctx context.Context, lookup ToolLookup, name string, params map[string]any) (*tools.ToolResult, error) {
	if lookup == nil {
		lookup = tools.Get
	}
	tool, ok := lookup(name)
	if !ok {
		return nil, fmt.Errorf("tool %s is not registered", name)
	}
	if !tools.IsParallelSafe(tool) {
		return nil, fmt.Errorf("tool %s is not a read-only low-risk tool", name)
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
		return nil, fmt.Errorf("tool %s returned no result", name)
	}
	return result, nil
}

// ExpandersFromConfig builds expanders for configured Wiki sources.
func ExpandersFromConfig(wikiEnabled bool, mcpWikiPages map[string]string, lookup ToolLookup) []Expander {
	var out []Expander
	if wikiEnabled {
		out = append(out, &LocalWikiExpander{Lookup: lookup})
	}
	for label, tool := range mcpWikiPages {
		if strings.TrimSpace(tool) != "" {
			out = append(out, &MCPWikiPageExpander{Label: label, Tool: tool, Lookup: lookup})
		}
	}
	return out
}

package askpipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

// HistorySource searches the current session first, then other sessions of
// the same tenant. Every query runs under store.WithTenantScope, so backends
// filter by tenant in storage.
type HistorySource struct {
	Store         store.Store
	Embed         func(context.Context, string) ([]float32, error)
	TenantID      string
	SessionID     string
	ExcludeTaskID string
	RecentTasks   int
	IncludeTenant bool
	TenantTopK    int
	TenantWeight  float64
	// DefaultIndex / SessionIndex label which Meilisearch index each memory is
	// routed to. Leave empty when Meilisearch is not used.
	DefaultIndex string
	SessionIndex string
}

func (s *HistorySource) indexFor(sessionID string) string {
	if sessionID != "" {
		return s.SessionIndex
	}
	return s.DefaultIndex
}

func (s *HistorySource) Name() string     { return "history" }
func (s *HistorySource) MultiQuery() bool { return true }

func (s *HistorySource) Search(ctx context.Context, q Query) ([]Evidence, error) {
	if s.Store == nil {
		return nil, fmt.Errorf("history store is not configured")
	}
	tenantCtx := store.WithTenantScope(ctx, s.TenantID)
	var embedding []float32
	if s.Embed != nil {
		if vec, err := s.Embed(ctx, q.Text); err == nil {
			embedding = vec
		}
	}
	var items []Evidence
	if s.SessionID != "" {
		sessionCtx := store.WithSessionScope(tenantCtx, s.SessionID)
		mems, err := s.Store.QueryMemories(sessionCtx, q.Text, embedding, q.TopK)
		if err != nil {
			return nil, err
		}
		items = append(items, memoryEvidence(mems, "history:session", 1.0, s.TenantID, "", s.indexFor)...)
		if q.Round == 1 && s.RecentTasks > 0 {
			tasks, err := s.Store.ListTasks(tenantCtx, store.ListFilter{TenantID: s.TenantID, SessionID: s.SessionID, Limit: 200})
			if err != nil {
				return nil, err
			}
			items = append(items, recentTaskEvidence(tasks, s.ExcludeTaskID, s.TenantID, s.RecentTasks)...)
		}
	}
	if s.IncludeTenant {
		topK := s.TenantTopK
		if topK <= 0 {
			topK = 3
		}
		weight := s.TenantWeight
		if weight <= 0 || weight > 1 {
			weight = 0.7
		}
		mems, err := s.Store.QueryMemories(tenantCtx, q.Text, embedding, topK+q.TopK)
		if err != nil {
			if len(items) > 0 {
				return items, nil
			}
			return nil, err
		}
		tenantItems := memoryEvidence(mems, "history:tenant", weight, s.TenantID, s.SessionID, s.indexFor)
		if len(tenantItems) > topK {
			tenantItems = tenantItems[:topK]
		}
		items = append(items, tenantItems...)
	}
	return items, nil
}

// memoryEvidence converts memories, re-checking tenant ownership and
// optionally excluding one session (already covered by the session layer).
func memoryEvidence(mems []*types.Memory, label string, weight float64, tenantID, excludeSession string, indexFor func(string) string) []Evidence {
	items := make([]Evidence, 0, len(mems))
	n := len(mems)
	for i, m := range mems {
		if m == nil || !sameTenant(m.TenantID, tenantID) {
			continue
		}
		if excludeSession != "" && m.SessionID == excludeSession {
			continue
		}
		content := strings.TrimSpace(strings.Join([]string{m.KeyFindings, m.FinalAnswer}, "\n"))
		if content == "" {
			continue
		}
		// Backends return memories best-first without a score; derive a rank score.
		score := weight * float64(n-i) / float64(n)
		items = append(items, Evidence{ID: m.ID, Source: label, Title: m.Goal, URI: "memory://" + m.ID, Snippet: content, Score: score, Index: indexFor(m.SessionID)})
	}
	return items
}

func recentTaskEvidence(tasks []*types.Task, excludeTaskID, tenantID string, limit int) []Evidence {
	var items []Evidence
	for i := len(tasks) - 1; i >= 0 && len(items) < limit; i-- {
		t := tasks[i]
		if t == nil || t.ID == excludeTaskID || !sameTenant(t.TenantID, tenantID) {
			continue
		}
		if t.Status != types.StatusCompleted && t.Status != types.StatusPartial {
			continue
		}
		answer := strings.TrimSpace(t.FinalAnswer)
		if answer == "" {
			continue
		}
		score := 0.9 * float64(limit-len(items)) / float64(limit)
		// Recent tasks come from the task table, not from a memory index.
		items = append(items, Evidence{ID: t.ID, Source: "history:session_task", Title: t.Goal, URI: "task://" + t.ID, Snippet: answer, Score: score})
	}
	return items
}

func sameTenant(value, tenantID string) bool {
	return value == tenantID || (tenantID == "default" && value == "")
}

package meili

import (
	"context"

	"github.com/wuxujun/ai-agent/internal/store"
)

// StoreAdapter exposes Index as store.SecondaryMemoryIndex.
type StoreAdapter struct{ *Index }

var _ store.SecondaryMemoryIndex = StoreAdapter{}

func (a StoreAdapter) SearchMemories(ctx context.Context, tenantID, sessionID, query string, embedding []float32, limit int) ([]store.SecondaryMemoryHit, error) {
	hits, err := a.Index.Search(ctx, Query{Text: query, Vector: embedding, TenantID: tenantID, SessionID: sessionID, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]store.SecondaryMemoryHit, 0, len(hits))
	for _, h := range hits {
		out = append(out, store.SecondaryMemoryHit{MemoryID: h.MemoryID, Score: h.Score})
	}
	return out, nil
}

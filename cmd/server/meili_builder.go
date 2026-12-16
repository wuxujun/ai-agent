package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/meili"
	"github.com/wuxujun/ai-agent/internal/store"
)

// configureMemoryIndex attaches Meilisearch to the PostgreSQL store when
// store.vector_search is "meilisearch". Unless store.meilisearch.required is
// set, an unreachable index only logs a warning: queries fall back to the
// PostgreSQL ranking configured by fallback_vector_search.
func configureMemoryIndex(ctx context.Context, cfg *config.Config, st store.Store) error {
	if !strings.EqualFold(strings.TrimSpace(cfg.Store.VectorSearch), "meilisearch") {
		return nil
	}
	pg, ok := st.(*store.PostgresStore)
	if !ok {
		return errors.New("store.vector_search meilisearch requires the postgres store")
	}
	ms := cfg.Store.Meilisearch
	apiKey := ""
	if env := strings.TrimSpace(ms.APIKeyEnv); env != "" {
		apiKey = os.Getenv(env)
	}
	index, err := meili.New(meili.Config{
		URL: ms.URL, APIKey: apiKey, DefaultIndex: ms.DefaultIndex, SessionIndex: ms.SessionIndex,
		Embedder: ms.Embedder, Dimensions: ms.Dimensions, SemanticRatio: ms.SemanticRatio,
		Timeout: time.Duration(ms.RequestTimeoutSeconds) * time.Second, MaxTextBytes: ms.MaxTextBytes,
		AllowPrivateNetwork: ms.AllowPrivateNetwork,
	})
	if err != nil {
		return fmt.Errorf("configure meilisearch memory index: %w", err)
	}
	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := index.Init(initCtx); err != nil {
		if ms.Required {
			return fmt.Errorf("initialize meilisearch memory index: %w", err)
		}
		slog.Warn("meilisearch memory index unavailable; using PostgreSQL ranking until it recovers", "fallback", ms.FallbackVectorSearch, "error", err)
	} else if !index.VectorsEnabled() {
		slog.Warn("meilisearch vector search disabled (pre-1.13 without vectorStore, or embedder dimension mismatch); keyword-only until fixed", "dimensions", ms.Dimensions)
	}
	pg.SetSecondaryMemoryIndex(meili.StoreAdapter{Index: index})
	slog.Info("meilisearch memory index attached", "default_index", ms.DefaultIndex, "session_index", ms.SessionIndex, "dimensions", ms.Dimensions, "fallback", ms.FallbackVectorSearch)
	return nil
}

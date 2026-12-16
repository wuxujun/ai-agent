package config

import "testing"

func TestEffectivePostgresVectorSearch(t *testing.T) {
	c := &Config{}
	c.Store.VectorSearch = "meilisearch"
	c.Store.Meilisearch.FallbackVectorSearch = "paradedb"
	if got := c.EffectivePostgresVectorSearch(); got != "paradedb" {
		t.Fatalf("got %q", got)
	}
	c.Store.VectorSearch = "pgvector"
	if got := c.EffectivePostgresVectorSearch(); got != "pgvector" {
		t.Fatalf("got %q", got)
	}
}

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/wuxujun/ai-agent/internal/types"
)

type stubIndex struct {
	hits []SecondaryMemoryHit
	err  error
}

func (s *stubIndex) Upsert(context.Context, *types.Memory) error { return nil }
func (s *stubIndex) SearchMemories(context.Context, string, string, string, []float32, int) ([]SecondaryMemoryHit, error) {
	return s.hits, s.err
}
func (s *stubIndex) DeleteMemoryIDs(context.Context, []string) error { return nil }
func (s *stubIndex) DeleteTask(context.Context, string) error        { return nil }
func (s *stubIndex) DeleteTenant(context.Context, string) error      { return nil }
func (s *stubIndex) DeleteAllTaskMemories(context.Context) error      { return nil }

func TestSecondaryIndexRequiresTenantScope(t *testing.T) {
	p := &PostgresStore{secondaryIndex: &stubIndex{}}
	if _, err := p.querySecondaryIndex(context.Background(), "q", nil, 5); err == nil {
		t.Fatal("query without tenant scope must be refused so the caller falls back")
	}
}

func TestSecondaryIndexErrorIsReturnedForFallback(t *testing.T) {
	p := &PostgresStore{secondaryIndex: &stubIndex{err: errors.New("down")}}
	ctx := WithTenantScope(context.Background(), "t1")
	if _, err := p.querySecondaryIndex(ctx, "q", nil, 5); err == nil {
		t.Fatal("index errors must propagate so QueryMemories falls back to PostgreSQL")
	}
}

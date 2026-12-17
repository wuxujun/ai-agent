package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/memory"
	"github.com/wuxujun/ai-agent/internal/types"
)

// SecondaryMemoryHit is one ranked memory ID returned by a secondary index.
type SecondaryMemoryHit struct {
	MemoryID string
	Score    float64
}

// SecondaryMemoryIndex is a rebuildable search index kept in sync with the
// authoritative memories table (implemented by internal/meili). It ranks
// only; content is always re-read from PostgreSQL.
type SecondaryMemoryIndex interface {
	Upsert(ctx context.Context, mem *types.Memory) error
	SearchMemories(ctx context.Context, tenantID, sessionID, query string, embedding []float32, limit int) ([]SecondaryMemoryHit, error)
	DeleteMemoryIDs(ctx context.Context, ids []string) error
	DeleteTask(ctx context.Context, taskID string) error
	DeleteTenant(ctx context.Context, tenantID string) error
	DeleteAllTaskMemories(ctx context.Context) error
}

// SetSecondaryMemoryIndex attaches the index before the store serves requests.
func (p *PostgresStore) SetSecondaryMemoryIndex(index SecondaryMemoryIndex) {
	p.secondaryIndex = index
	if index != nil && p.indexSync == nil {
		p.indexSync = newIndexSyncQueue(index)
	}
}

func (p *PostgresStore) querySecondaryIndex(ctx context.Context, query string, embedding []float32, limit int) ([]*types.Memory, error) {
	tenantID, scoped := tenantScope(ctx)
	if !scoped || strings.TrimSpace(tenantID) == "" {
		return nil, errors.New("secondary index requires a tenant scope")
	}
	sessionID, _ := sessionScope(ctx)
	if limit <= 0 {
		return []*types.Memory{}, nil
	}
	multiplier := 4
	if cfg := config.Get(); cfg != nil && cfg.Store.Meilisearch.CandidateMultiplier > 0 {
		multiplier = cfg.Store.Meilisearch.CandidateMultiplier
	}
	candidates := limit * multiplier
	if max := resolveMemoryCandidateLimit(); candidates > max {
		candidates = max
	}
	if candidates < limit {
		candidates = limit
	}
	hits, err := p.secondaryIndex.SearchMemories(ctx, tenantID, sessionID, query, embedding, candidates)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return []*types.Memory{}, nil
	}
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.MemoryID)
	}
	byID, err := p.getMemoriesByIDs(ctx, ids, tenantID, sessionID)
	if err != nil {
		return nil, err
	}
	decayRate := 0.0
	if cfg := config.Get(); cfg != nil {
		decayRate = cfg.Store.MemoryDecayRate
	}
	now := time.Now()
	type ranked struct {
		mem   *types.Memory
		score float32
	}
	out := make([]ranked, 0, len(hits))
	for _, h := range hits {
		mem, ok := byID[h.MemoryID]
		if !ok {
			continue // deleted in PostgreSQL but not yet removed from the index
		}
		delete(byID, h.MemoryID)
		out = append(out, ranked{mem: mem, score: memory.ApplyTimeDecay(float32(h.Score), mem.Timestamp, now, decayRate)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]*types.Memory, 0, len(out))
	for _, r := range out {
		res = append(res, r.mem)
	}
	return res, nil
}

// getMemoriesByIDs re-reads authoritative rows, re-applying tenant and
// session scope so a stale or tampered index cannot widen visibility.
func (p *PostgresStore) getMemoriesByIDs(ctx context.Context, ids []string, tenantID, sessionID string) (map[string]*types.Memory, error) {
	query := `SELECT id, tenant_id, session_id, task_id, goal, final_answer, key_findings, timestamp, embedding_json FROM memories
WHERE id = ANY($1) AND (tenant_id = $2 OR ($2 = 'default' AND tenant_id = ''))`
	args := []any{pq.Array(ids), tenantID}
	if sessionID != "" {
		query += ` AND session_id = $3`
		args = append(args, sessionID)
	}
	rows, err := p.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*types.Memory, len(ids))
	for rows.Next() {
		var mem types.Memory
		var embJSON sql.NullString
		if err := rows.Scan(&mem.ID, &mem.TenantID, &mem.SessionID, &mem.TaskID, &mem.Goal, &mem.FinalAnswer, &mem.KeyFindings, &mem.Timestamp, &embJSON); err != nil {
			return nil, err
		}
		if embJSON.Valid && embJSON.String != "" {
			_ = jsonUnmarshalEmbedding(embJSON.String, &mem.Embedding)
		}
		out[mem.ID] = &mem
	}
	return out, rows.Err()
}

// indexSyncQueue applies index writes asynchronously so a Meilisearch outage
// never fails or slows primary writes. Failed operations are retried with
// backoff; the queue is bounded and drops (with a log) when full.
type indexSyncQueue struct {
	index SecondaryMemoryIndex
	ops   chan indexOp
	once  sync.Once
	done  chan struct{}
}

type indexOp struct {
	name    string
	run     func(context.Context, SecondaryMemoryIndex) error
	attempt int
}

const indexSyncQueueSize = 4096

func newIndexSyncQueue(index SecondaryMemoryIndex) *indexSyncQueue {
	q := &indexSyncQueue{index: index, ops: make(chan indexOp, indexSyncQueueSize), done: make(chan struct{})}
	go q.loop()
	return q
}

func (q *indexSyncQueue) enqueue(op indexOp) {
	if q == nil {
		return
	}
	select {
	case q.ops <- op:
	default:
		log.Warn("memory index sync queue full; dropping operation (reconcile or reindex will repair)", "op", op.name)
	}
}

func (q *indexSyncQueue) loop() {
	for {
		select {
		case <-q.done:
			return
		case op := <-q.ops:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := op.run(ctx, q.index)
			cancel()
			if err == nil {
				continue
			}
			op.attempt++
			if op.attempt >= 5 {
				log.Warn("memory index sync gave up", "op", op.name, "attempts", op.attempt, "error", err)
				continue
			}
			delay := time.Duration(1<<op.attempt) * time.Second
			go func(op indexOp) {
				select {
				case <-time.After(delay):
					q.enqueue(op)
				case <-q.done:
				}
			}(op)
		}
	}
}

func (q *indexSyncQueue) close() {
	if q == nil {
		return
	}
	q.once.Do(func() { close(q.done) })
}

func (p *PostgresStore) syncUpsert(mem *types.Memory) {
	if p.indexSync == nil || mem == nil {
		return
	}
	copyMem := *mem
	copyMem.Embedding = append([]float32(nil), mem.Embedding...)
	p.indexSync.enqueue(indexOp{name: "upsert", run: func(ctx context.Context, x SecondaryMemoryIndex) error { return x.Upsert(ctx, &copyMem) }})
}

func (p *PostgresStore) syncDelete(name string, run func(context.Context, SecondaryMemoryIndex) error) {
	if p.indexSync == nil {
		return
	}
	p.indexSync.enqueue(indexOp{name: name, run: run})
}

// The exported memory/task mutators keep the primary write authoritative and
// then schedule the matching index change. Index failures never surface.

func (p *PostgresStore) SaveMemory(ctx context.Context, mem *types.Memory) error {
	if err := p.saveMemoryPrimary(ctx, mem); err != nil {
		return err
	}
	p.syncUpsert(mem)
	return nil
}

func (p *PostgresStore) DeleteMemory(ctx context.Context, id, tenantID string) (bool, error) {
	deleted, err := p.deleteMemoryPrimary(ctx, id, tenantID)
	if err == nil && deleted {
		p.syncDelete("delete_memory", func(ctx context.Context, x SecondaryMemoryIndex) error { return x.DeleteMemoryIDs(ctx, []string{id}) })
	}
	return deleted, err
}

func (p *PostgresStore) DeleteAllMemories(ctx context.Context, tenantID string) (int64, error) {
	count, err := p.deleteAllMemoriesPrimary(ctx, tenantID)
	if err == nil {
		p.syncDelete("delete_tenant", func(ctx context.Context, x SecondaryMemoryIndex) error { return x.DeleteTenant(ctx, tenantID) })
	}
	return count, err
}

func (p *PostgresStore) DeleteTask(ctx context.Context, id string) (bool, error) {
	deleted, err := p.deleteTaskPrimary(ctx, id)
	if err == nil && deleted {
		p.syncDelete("delete_task", func(ctx context.Context, x SecondaryMemoryIndex) error { return x.DeleteTask(ctx, id) })
	}
	return deleted, err
}

func (p *PostgresStore) DeleteAllTasks(ctx context.Context) (int64, error) {
	count, err := p.deleteAllTasksPrimary(ctx)
	if err == nil {
		p.syncDelete("delete_all_task_memories", func(ctx context.Context, x SecondaryMemoryIndex) error { return x.DeleteAllTaskMemories(ctx) })
	}
	return count, err
}

func jsonUnmarshalEmbedding(raw string, dest *[]float32) error {
	return json.Unmarshal([]byte(raw), dest)
}

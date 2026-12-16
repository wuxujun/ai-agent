package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/wuxujun/ai-agent/internal/types"
)

// ScanMemories visits every memory in id order, in pages. It is used by
// offline rebuilds and reconciliation; it does not apply tenant scope.
func (p *PostgresStore) ScanMemories(ctx context.Context, pageSize int, visit func([]*types.Memory) error) error {
	if pageSize <= 0 || pageSize > 1000 {
		pageSize = 200
	}
	after := ""
	for {
		rows, err := p.db.QueryContext(ctx, `SELECT id, tenant_id, session_id, task_id, goal, final_answer, key_findings, timestamp, embedding_json
FROM memories WHERE id > $1 ORDER BY id LIMIT $2`, after, pageSize)
		if err != nil {
			return err
		}
		var page []*types.Memory
		for rows.Next() {
			var mem types.Memory
			var embJSON string
			if err := rows.Scan(&mem.ID, &mem.TenantID, &mem.SessionID, &mem.TaskID, &mem.Goal, &mem.FinalAnswer, &mem.KeyFindings, &mem.Timestamp, &embJSON); err != nil {
				rows.Close()
				return err
			}
			if embJSON != "" {
				_ = json.Unmarshal([]byte(embJSON), &mem.Embedding)
			}
			page = append(page, &mem)
		}
		closeErr := rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if len(page) == 0 {
			return nil
		}
		if err := visit(page); err != nil {
			return err
		}
		after = page[len(page)-1].ID
		if len(page) < pageSize {
			return nil
		}
	}
}

// UpdateMemoryEmbedding replaces one memory's vector without touching other
// fields, keeping pgvector in sync when it is enabled. The secondary index is
// not updated here; reindex writes it in bulk.
func (p *PostgresStore) UpdateMemoryEmbedding(ctx context.Context, id string, embedding []float32) error {
	embJSON, err := json.Marshal(embedding)
	if err != nil {
		return err
	}
	if usePostgresPGVector() {
		if err := p.ensurePGVector(ctx); err != nil {
			return err
		}
		var vec any
		if len(embedding) > 0 {
			vec = pgVectorLiteral(embedding)
		}
		_, err = p.db.ExecContext(ctx, `UPDATE memories SET embedding_json = $2, embedding_vector = $3::vector WHERE id = $1`, id, string(embJSON), vec)
	} else {
		_, err = p.db.ExecContext(ctx, `UPDATE memories SET embedding_json = $2 WHERE id = $1`, id, string(embJSON))
	}
	if err != nil {
		return fmt.Errorf("update memory embedding %s: %w", id, err)
	}
	return nil
}

// CountMemoriesByTenant returns memory counts keyed by tenant ID.
func (p *PostgresStore) CountMemoriesByTenant(ctx context.Context) (map[string]int64, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT tenant_id, COUNT(*) FROM memories GROUP BY tenant_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var tenant string
		var n int64
		if err := rows.Scan(&tenant, &n); err != nil {
			return nil, err
		}
		out[tenant] = n
	}
	return out, rows.Err()
}

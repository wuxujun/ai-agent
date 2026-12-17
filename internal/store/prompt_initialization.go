package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// PromptInitialization records the last complete bootstrap for a tenant and
// Langfuse project. The scope is a digest of that pair.
type PromptInitialization struct {
	InitializedAt time.Time `json:"initialized_at"`
	Existing      int       `json:"existing"`
	Created       int       `json:"created"`
}

type PromptInitializationStore interface {
	GetPromptInitialization(ctx context.Context, scope string) (PromptInitialization, error)
	AcquirePromptInitLease(ctx context.Context, scope, owner string, ttl time.Duration) (bool, error)
	ReleasePromptInitLease(ctx context.Context, scope, owner string) error
	SavePromptInitialization(ctx context.Context, scope, owner string, record PromptInitialization) error
}

var ErrPromptInitLeaseLost = errors.New("prompt initialization lease lost")

const promptInitializationSchema = `
CREATE TABLE IF NOT EXISTS prompt_initializations (
	scope TEXT PRIMARY KEY,
	initialized_at BIGINT NOT NULL,
	existing_count INTEGER NOT NULL,
	created_count INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS prompt_init_leases (
	scope TEXT PRIMARY KEY,
	owner TEXT NOT NULL,
	expires_at BIGINT NOT NULL
);
`

func (s *SQLiteStore) GetPromptInitialization(ctx context.Context, scope string) (PromptInitialization, error) {
	return getPromptInitializationSQL(ctx, s.db, scope)
}

func (s *PostgresStore) GetPromptInitialization(ctx context.Context, scope string) (PromptInitialization, error) {
	return getPromptInitializationSQL(ctx, s.db, scope)
}

func getPromptInitializationSQL(ctx context.Context, db *sql.DB, scope string) (PromptInitialization, error) {
	var record PromptInitialization
	var timestamp int64
	err := db.QueryRowContext(ctx, `SELECT initialized_at, existing_count, created_count
		FROM prompt_initializations WHERE scope = $1`, scope).Scan(&timestamp, &record.Existing, &record.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return record, nil
	}
	if err == nil {
		record.InitializedAt = time.Unix(0, timestamp).UTC()
	}
	return record, err
}

func (s *SQLiteStore) AcquirePromptInitLease(ctx context.Context, scope, owner string, ttl time.Duration) (bool, error) {
	return acquirePromptInitLeaseSQL(ctx, s.db, scope, owner, ttl)
}

func (s *PostgresStore) AcquirePromptInitLease(ctx context.Context, scope, owner string, ttl time.Duration) (bool, error) {
	return acquirePromptInitLeaseSQL(ctx, s.db, scope, owner, ttl)
}

func acquirePromptInitLeaseSQL(ctx context.Context, db *sql.DB, scope, owner string, ttl time.Duration) (bool, error) {
	now := time.Now()
	result, err := db.ExecContext(ctx, `INSERT INTO prompt_init_leases (scope, owner, expires_at)
		VALUES ($1, $2, $3) ON CONFLICT (scope) DO UPDATE
		SET owner = excluded.owner, expires_at = excluded.expires_at
		WHERE prompt_init_leases.expires_at <= $4`, scope, owner, now.Add(ttl).UnixNano(), now.UnixNano())
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (s *SQLiteStore) ReleasePromptInitLease(ctx context.Context, scope, owner string) error {
	return releasePromptInitLeaseSQL(ctx, s.db, scope, owner)
}

func (s *PostgresStore) ReleasePromptInitLease(ctx context.Context, scope, owner string) error {
	return releasePromptInitLeaseSQL(ctx, s.db, scope, owner)
}

func releasePromptInitLeaseSQL(ctx context.Context, db *sql.DB, scope, owner string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM prompt_init_leases WHERE scope = $1 AND owner = $2`, scope, owner)
	return err
}

func (s *SQLiteStore) SavePromptInitialization(ctx context.Context, scope, owner string, record PromptInitialization) error {
	return savePromptInitializationSQL(ctx, s.db, scope, owner, record, "")
}

func (s *PostgresStore) SavePromptInitialization(ctx context.Context, scope, owner string, record PromptInitialization) error {
	return savePromptInitializationSQL(ctx, s.db, scope, owner, record, " FOR UPDATE")
}

func savePromptInitializationSQL(ctx context.Context, db *sql.DB, scope, owner string, record PromptInitialization, leaseLock string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var expiresAt int64
	err = tx.QueryRowContext(ctx, `SELECT expires_at FROM prompt_init_leases WHERE scope = $1 AND owner = $2`+leaseLock, scope, owner).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPromptInitLeaseLost
	}
	if err != nil {
		return err
	}
	if expiresAt <= time.Now().UnixNano() {
		return ErrPromptInitLeaseLost
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO prompt_initializations (scope, initialized_at, existing_count, created_count)
		VALUES ($1, $2, $3, $4) ON CONFLICT (scope) DO UPDATE SET
		initialized_at = excluded.initialized_at, existing_count = excluded.existing_count, created_count = excluded.created_count`,
		scope, record.InitializedAt.UnixNano(), record.Existing, record.Created); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *MemoryStore) GetPromptInitialization(ctx context.Context, scope string) (PromptInitialization, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.promptInitialization[scope], ctx.Err()
}

func (m *MemoryStore) AcquirePromptInitLease(ctx context.Context, scope, owner string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := time.Now()
	if m.promptInitLeases[scope].expiresAt.After(now) {
		return false, nil
	}
	m.promptInitLeases[scope] = memoryLease{owner: owner, expiresAt: now.Add(ttl)}
	return true, nil
}

func (m *MemoryStore) ReleasePromptInitLease(ctx context.Context, scope, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.promptInitLeases[scope].owner == owner {
		delete(m.promptInitLeases, scope)
	}
	return nil
}

func (m *MemoryStore) SavePromptInitialization(ctx context.Context, scope, owner string, record PromptInitialization) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	lease := m.promptInitLeases[scope]
	if lease.owner != owner || !lease.expiresAt.After(time.Now()) {
		return ErrPromptInitLeaseLost
	}
	m.promptInitialization[scope] = record
	return nil
}

func promptInitializationKey(scope string) string {
	return "prompt:init:{" + scope + "}:record"
}

func promptInitLeaseKey(scope string) string {
	return "prompt:init:{" + scope + "}:lease"
}

func (r *RedisStore) GetPromptInitialization(ctx context.Context, scope string) (PromptInitialization, error) {
	var record PromptInitialization
	raw, err := r.client.Get(ctx, promptInitializationKey(scope)).Bytes()
	if errors.Is(err, redis.Nil) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	err = json.Unmarshal(raw, &record)
	return record, err
}

func (r *RedisStore) AcquirePromptInitLease(ctx context.Context, scope, owner string, ttl time.Duration) (bool, error) {
	return r.client.SetNX(ctx, promptInitLeaseKey(scope), owner, ttl).Result()
}

func (r *RedisStore) ReleasePromptInitLease(ctx context.Context, scope, owner string) error {
	return releaseLeaseScript.Run(ctx, r.client, []string{promptInitLeaseKey(scope)}, owner).Err()
}

var savePromptInitializationScript = redis.NewScript(`
	if redis.call('GET', KEYS[1]) ~= ARGV[1] then
		return 0
	end
	redis.call('SET', KEYS[2], ARGV[2])
	return 1
`)

func (r *RedisStore) SavePromptInitialization(ctx context.Context, scope, owner string, record PromptInitialization) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	saved, err := savePromptInitializationScript.Run(ctx, r.client,
		[]string{promptInitLeaseKey(scope), promptInitializationKey(scope)}, owner, raw).Int64()
	if err == nil && saved == 0 {
		return ErrPromptInitLeaseLost
	}
	return err
}

package store

import (
	"context"
	"errors"
	"time"

	"github.com/wuxujun/ai-agent/internal/types"
)

type indexedMemoryKey struct{}

type tenantScopeContextKey struct{}
type sessionScopeContextKey struct{}
type taskLeaseContextKey struct{}

type taskLeaseScope struct {
	id    string
	owner string
}

var (
	ErrTaskExists           = errors.New("task already exists")
	ErrTaskCreatorImmutable = errors.New("task creator identity is immutable")
	ErrTaskLeaseBusy        = errors.New("task execution lease is held by another owner")
	ErrTaskLeaseLost        = errors.New("task execution lease lost")
	ErrSessionExists        = errors.New("session already exists")
	ErrSessionNotFound      = errors.New("session not found")
	ErrSessionArchived      = errors.New("session is archived")
)

// WithTaskLease requires SaveFullTask and TryTransitionTaskStatus to verify this live execution lease
// atomically with persistence. The scope survives context.WithoutCancel.
func WithTaskLease(ctx context.Context, id, owner string) context.Context {
	return context.WithValue(ctx, taskLeaseContextKey{}, taskLeaseScope{id: id, owner: owner})
}

// TaskLeaseStore renews an existing, unexpired lease without reacquiring it
// after a gap. Callers must use a unique owner for each execution attempt.
type TaskLeaseStore interface {
	RenewTaskLease(ctx context.Context, id, owner string, ttl time.Duration) (bool, error)
}

func WithTenantScope(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, tenantScopeContextKey{}, tenantID)
}

func tenantScope(ctx context.Context) (string, bool) {
	tenantID, ok := ctx.Value(tenantScopeContextKey{}).(string)
	return tenantID, ok
}

// WithSessionScope restricts memory retrieval to one session. Tenant scope
// remains mandatory and is applied independently by each backend.
func WithSessionScope(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sessionScopeContextKey{}, sessionID)
}

func sessionScope(ctx context.Context) (string, bool) {
	sessionID, ok := ctx.Value(sessionScopeContextKey{}).(string)
	return sessionID, ok && sessionID != ""
}

func memoryTenantMatches(scope, tenantID string) bool {
	return tenantID == scope || (scope == "default" && tenantID == "")
}

// ListFilter controls the result set returned by ListTasks.
// Zero values are safe: an empty Status means "all statuses", Limit=0 is
// coerced by each implementation to its own default (50), and Offset=0 means
// the first page.
type ListFilter struct {
	TenantID  string
	SessionID string
	// Status, if non-empty, restricts results to tasks with this status
	// (e.g. "created", "running", "completed", "failed").
	Status types.TaskStatus

	// Limit is the maximum number of tasks to return. 0 → implementation default (50).
	// The absolute maximum accepted by any implementation is 500.
	Limit int

	// Offset is the number of tasks to skip (cursor-style pagination).
	Offset int
}

// TaskSummaryFilter selects a stable page in descending creation order.
// BeforeCreatedAt and BeforeID form an exclusive cursor when both are set.
type TaskSummaryFilter struct {
	TenantID        string
	SessionID       string
	Status          types.TaskStatus
	BeforeCreatedAt time.Time
	BeforeID        string
	Limit           int
}

// TaskSummary contains only the fields needed by the task list.
type TaskSummary struct {
	ID                  string           `json:"id"`
	TenantID            string           `json:"tenant_id"`
	SessionID           string           `json:"session_id,omitempty"`
	Goal                string           `json:"goal"`
	Status              types.TaskStatus `json:"status"`
	Mode                string           `json:"mode,omitempty"`
	Team                string           `json:"team,omitempty"`
	MaxSteps            int              `json:"max_steps"`
	StepCount           int              `json:"step_count"`
	LLMCalls            int              `json:"llm_calls"`
	LLMEstimatedCostUSD float64          `json:"llm_estimated_cost_usd"`
	CreatedAt           time.Time        `json:"created_at"`
	UpdatedAt           time.Time        `json:"updated_at"`
}

type TaskSummaryStore interface {
	ListTaskSummaries(ctx context.Context, filter TaskSummaryFilter) ([]TaskSummary, error)
	GetTaskWithoutTrace(ctx context.Context, id string) (*types.Task, error)
}

// TaskTraceEvent.Sequence is the physical, 1-based event position. StepTrace.Step
// is a logical execution step and may be repeated by multiple agents.
type TaskTraceEvent struct {
	Sequence   int64           `json:"sequence"`
	EventID    string          `json:"event_id"`
	RecordedAt *time.Time      `json:"recorded_at,omitempty"`
	Trace      types.StepTrace `json:"trace"`
}

type TaskTraceStore interface {
	ListTaskTraces(ctx context.Context, id string, afterSequence int64, limit int) ([]TaskTraceEvent, error)
}

type ListMemoryFilter struct {
	TenantID  string
	SessionID string
	Limit     int
	Offset    int
}

type ListSessionFilter struct {
	TenantID string
	Status   types.SessionStatus
	Limit    int
	Offset   int
}

// SessionStore is implemented by persistent stores that support multi-task
// conversations. Sequence allocation must be atomic across instances.
type SessionStore interface {
	CreateSession(ctx context.Context, session *types.Session) error
	GetSession(ctx context.Context, id, tenantID string) (*types.Session, error)
	ListSessions(ctx context.Context, filter ListSessionFilter) ([]*types.Session, error)
	UpdateSession(ctx context.Context, session *types.Session) error
	NextSessionTaskSequence(ctx context.Context, id, tenantID string) (int64, error)
}

// Store defines the interface for task, trace, and long-term memory storage.
type Store interface {
	// SaveFullTask persists a task and all its step traces atomically.
	SaveFullTask(ctx context.Context, task *types.Task) error

	// GetTask retrieves a task by ID. Returns sql.ErrNoRows if not found.
	GetTask(ctx context.Context, id string) (*types.Task, error)

	// ListTasks returns tasks matching f. Session-filtered results are ordered by
	// sequence number; other results retain the backend's stable task ordering.
	// Callers should use ListFilter{} (zero value) to list all tasks with the
	// default page size. Pagination is achieved by incrementing f.Offset.
	ListTasks(ctx context.Context, f ListFilter) ([]*types.Task, error)

	// ExistsTask returns true if a task with the given id already exists.
	ExistsTask(ctx context.Context, id string) (bool, error)

	// SaveMemory persists a memory entry.
	SaveMemory(ctx context.Context, mem *types.Memory) error

	// QueryMemories retrieves the most relevant memories matching a query.
	// If embedding is provided, it can perform vector similarity search.
	QueryMemories(ctx context.Context, query string, embedding []float32, limit int) ([]*types.Memory, error)

	// TryTransitionTaskStatus atomically transitions status and, when supplied,
	// termination kind. A failed status match leaves both fields unchanged.
	TryTransitionTaskStatus(ctx context.Context, id string, from []types.TaskStatus, to types.TaskStatus, kind ...types.TerminationKind) (bool, error)

	// AcquireTaskLease obtains or renews an execution lease for task id.
	// It succeeds when no lease exists, the existing lease expired, or owner
	// already holds it. Leases prevent the same task executing on two instances.
	AcquireTaskLease(ctx context.Context, id, owner string, ttl time.Duration) (bool, error)

	// ReleaseTaskLease removes a lease only when it is still owned by owner.
	ReleaseTaskLease(ctx context.Context, id, owner string) error

	// Close releases any resources held by the store.
	Close() error
}

// TaskCreationStore atomically inserts a complete task and its traces. A task ID
// is globally unique: duplicates return ErrTaskExists without modifying the
// original task or its indexes, even when the proposed tenant differs.
// Subsequent writes retain CreatorActorID; Redis rejects a changed value with
// ErrTaskCreatorImmutable. Legacy empty creators must not be backfilled by saves.
// This optional contract keeps existing Store adapters compatible; callers that
// require insert-only persistence must not fall back to SaveFullTask.
type TaskCreationStore interface {
	CreateTask(ctx context.Context, task *types.Task) error
}

// TaskDeletionStore is implemented by stores that can remove persisted tasks.
// Keeping deletion separate preserves compatibility with read/write Store
// adapters that do not provide destructive administration operations.
type TaskDeletionStore interface {
	DeleteTask(ctx context.Context, id string) (bool, error)
	DeleteAllTasks(ctx context.Context) (int64, error)
}

// DurableApprovalStore persists approval state independently from Task JSON.
// Implementations must enforce tenant scope, versioned CAS transitions, and
// owner-checked leases. Payload bytes are ciphertext produced above Store.
type DurableApprovalStore interface {
	CreateApproval(ctx context.Context, approval *types.DurableApproval) error
	GetApproval(ctx context.Context, id, tenantID string) (*types.DurableApproval, error)
	ListTaskApprovals(ctx context.Context, taskID, tenantID string, status types.DurableApprovalStatus) ([]*types.DurableApproval, error)
	TransitionApproval(ctx context.Context, id, tenantID string, expectedVersion int64, from, to types.DurableApprovalStatus, resolutionPayload []byte) (bool, error)
	AcquireApprovalLease(ctx context.Context, id, owner string, ttl time.Duration) (bool, error)
	ReleaseApprovalLease(ctx context.Context, id, owner string) error
}

// ApprovalListFilter selects a tenant-scoped page in descending creation order.
// BeforeCreatedAt and BeforeID form an exclusive cursor when both are set.
type ApprovalListFilter struct {
	TenantID        string
	Status          types.DurableApprovalStatus
	BeforeCreatedAt time.Time
	BeforeID        string
	Limit           int
}

// ApprovalListStore supports recoverable approval inboxes across instances.
// TenantID is mandatory; implementations must never return another tenant's rows.
type ApprovalListStore interface {
	ListApprovals(ctx context.Context, filter ApprovalListFilter) ([]*types.DurableApproval, error)
}

// ApprovalPayloadField identifies which encrypted payload column to CAS-update.
type ApprovalPayloadField string

const (
	ApprovalPayloadAction     ApprovalPayloadField = "action"
	ApprovalPayloadResolution ApprovalPayloadField = "resolution"
)

// ApprovalPayloadCASStore atomically replaces a legacy encrypted payload only
// if the stored bytes still match expectedOld.
type ApprovalPayloadCASStore interface {
	CompareAndSwapApprovalPayload(ctx context.Context, id, tenantID string, field ApprovalPayloadField, expectedOld, updated []byte) (bool, error)
}

// ApprovalMigrationStore scans approval records in batches for offline
// payload migration. When tenantID is empty, all tenants are scanned.
type ApprovalMigrationStore interface {
	ListApprovalsForMigration(ctx context.Context, tenantID string, afterCreatedAt time.Time, afterID string, limit int) ([]*types.DurableApproval, error)
}

// ApprovalStats contains tenant-scoped counts across the complete durable
// approval set, independent of inbox pagination.
type ApprovalStats struct {
	Pending         int64      `json:"pending"`
	Approved        int64      `json:"approved"`
	Rejected        int64      `json:"rejected"`
	Expired         int64      `json:"expired"`
	Consumed        int64      `json:"consumed"`
	OldestPendingAt *time.Time `json:"oldest_pending_at,omitempty"`
}

type ApprovalStatsStore interface {
	GetApprovalStats(ctx context.Context, tenantID string) (ApprovalStats, error)
}

// ApprovalCleanupStore removes only terminal approval records older than a
// cutoff. Implementations must preserve pending and recoverable checkpoints.
type ApprovalCleanupStore interface {
	DeleteTerminalApprovalsBefore(ctx context.Context, cutoff time.Time) (int64, error)
}

// MemoryManagementStore provides administrative listing and deletion without
// expanding the core Store contract used by lightweight adapters.
type MemoryManagementStore interface {
	ListMemories(ctx context.Context, filter ListMemoryFilter) ([]*types.Memory, error)
	DeleteMemory(ctx context.Context, id, tenantID string) (bool, error)
	DeleteAllMemories(ctx context.Context, tenantID string) (int64, error)
}

// resolveLimit normalises the caller-supplied limit: 0 → defaultLimit,
// above maxLimit → maxLimit.
func resolveLimit(limit, defaultLimit, maxLimit int) int {
	if limit <= 0 {
		return defaultLimit
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

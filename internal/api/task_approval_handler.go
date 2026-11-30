package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/wuxujun/ai-agent/internal/orchestrator"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

// approvalAction is the optional JSON body for /approve and /reject. When
// approval_id is empty, the unique pending approval for the task is resolved;
// when ambiguous (>1 pending) the handler returns 409 with the pending IDs.
type approvalAction struct {
	ApprovalID string         `json:"approval_id"`
	Message    string         `json:"message"`
	Parameters map[string]any `json:"parameters"`
}

func (h *Handler) approveTask(c *gin.Context) {
	h.resolveTaskApproval(c, true)
}

func (h *Handler) rejectTask(c *gin.Context) {
	h.resolveTaskApproval(c, false)
}

func (h *Handler) resolveTaskApproval(c *gin.Context, approved bool) {
	taskID := c.Param("id")
	if !h.authorizeIndependentApproval(c, taskID) {
		return
	}

	var body approvalAction
	// Distinguish an absent body from invalid nonempty input, including
	// chunked requests whose Content-Length is unknown.
	if c.Request.Body != nil && c.Request.Body != http.NoBody {
		data, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid approval JSON"})
			return
		}
		if len(data) > 0 {
			if bytes.Equal(bytes.TrimSpace(data), []byte("null")) || json.Unmarshal(data, &body) != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid approval JSON"})
				return
			}
		}
	}

	result := types.ApprovalResult{
		Approved:   approved,
		Message:    body.Message,
		Parameters: body.Parameters,
		ActorID:    principalFromGin(c).ActorID,
	}

	var review *types.ApprovalRequest
	if body.ApprovalID != "" {
		review, _ = orchestrator.GetApprovalByID(body.ApprovalID)
	} else {
		pending := orchestrator.ListPendingApprovals(taskID)
		if len(pending) == 1 {
			review = pending[0]
		}
	}
	if review == nil && h.engine != nil {
		if durable, ok := h.store.(store.DurableApprovalStore); ok {
			task, err := h.store.GetTask(c.Request.Context(), taskID)
			if err != nil {
				c.JSON(500, gin.H{"error": "cannot read approval task"})
				return
			}
			tenant := task.TenantID
			if tenant == "" {
				tenant = "default"
			}
			records, err := durable.ListTaskApprovals(c.Request.Context(), taskID, tenant, types.ApprovalPending)
			if err != nil {
				c.JSON(500, gin.H{"error": "cannot read approvals"})
				return
			}
			for _, record := range records {
				if body.ApprovalID == record.ID || (body.ApprovalID == "" && len(records) == 1) {
					request := record.Request
					review = &request
					break
				}
			}
		}
	}
	if review != nil && review.TaskID == taskID {
		result = orchestrator.ReviewApprovalResult(review, result)
		approved = result.Approved
	}

	if body.ApprovalID != "" {
		// Bind the local approval to the URL's task before any durable write or
		// signal. Otherwise another task's URL could bypass its self-check.
		if approval, ok := orchestrator.GetApprovalByID(body.ApprovalID); ok && (approval == nil || approval.TaskID != taskID) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no pending approval matches approval_id"})
			return
		}
		var durableApproval *types.ApprovalRequest
		var durableExists, persisted bool
		var persistErr error
		if h.engine != nil {
			durableApproval, durableExists, persisted, persistErr = h.engine.PersistApprovalResolution(c.Request.Context(), taskID, body.ApprovalID, result)
		}
		if persistErr != nil {
			if errors.Is(persistErr, orchestrator.ErrApprovalExpired) {
				c.JSON(http.StatusGone, gin.H{"error": "approval has expired", "approval_id": body.ApprovalID})
				return
			}
			log.Error("durable approval resolution failed", "task_id", taskID, "approval_id", body.ApprovalID, "error", persistErr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to persist approval decision"})
			return
		}
		if durableExists && !persisted {
			h.observeDurableApproval(c.Request.Context(), "conflict")
			c.JSON(http.StatusConflict, gin.H{"error": "approval was already resolved", "approval_id": body.ApprovalID})
			return
		}
		approval, ok := orchestrator.GetApprovalByID(body.ApprovalID)
		if !ok {
			if persisted {
				h.startDurableApprovalRecovery(taskID, body.ApprovalID)
			}
			// ── P0: Not found locally — broadcast via Redis so executing instance picks it up ──
			if h.approvalBus != nil {
				if pubErr := h.approvalBus.PublishApproval(c.Request.Context(), h.approvalTenantID(c, taskID), body.ApprovalID, taskID, result); pubErr != nil {
					log.Warn("approval bus publish failed", "task_id", taskID, "error", pubErr)
				}
				c.JSON(http.StatusAccepted, gin.H{"message": "approval signal forwarded to cluster", "approval_id": body.ApprovalID})
				return
			}
			if persisted {
				c.JSON(http.StatusAccepted, h.approvalResponseMessage(approved, durableApproval))
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "no pending approval matches approval_id"})
			return
		}
		if !orchestrator.ResolveApprovalByIDForTask(taskID, body.ApprovalID, result) {
			// Lost the race with another resolver between Get and Resolve.
			c.JSON(http.StatusNotFound, gin.H{"error": "no pending approval matches approval_id"})
			return
		}
		c.JSON(http.StatusOK, h.approvalResponseMessage(approved, approval))
		return
	}

	pending := orchestrator.ListPendingApprovals(taskID)
	switch len(pending) {
	case 0:
		if h.engine != nil {
			durableApproval, approvalID, durableCount, persisted, persistErr := h.engine.PersistUniqueApprovalResolution(c.Request.Context(), taskID, result)
			if persistErr != nil {
				if errors.Is(persistErr, orchestrator.ErrApprovalExpired) {
					c.JSON(http.StatusGone, gin.H{"error": "approval has expired", "approval_id": approvalID})
					return
				}
				log.Error("durable approval resolution failed", "task_id", taskID, "error", persistErr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to persist approval decision"})
				return
			}
			if durableCount > 1 {
				h.observeDurableApproval(c.Request.Context(), "conflict")
				c.JSON(http.StatusConflict, gin.H{"error": "multiple pending approvals; specify approval_id", "pending_count": durableCount})
				return
			}
			if durableCount == 1 && !persisted {
				h.observeDurableApproval(c.Request.Context(), "conflict")
				c.JSON(http.StatusConflict, gin.H{"error": "approval was already resolved", "approval_id": approvalID})
				return
			}
			if persisted {
				h.startDurableApprovalRecovery(taskID, approvalID)
				if h.approvalBus != nil {
					if pubErr := h.approvalBus.PublishApproval(c.Request.Context(), h.approvalTenantID(c, taskID), approvalID, taskID, result); pubErr != nil {
						log.Warn("approval bus publish failed", "task_id", taskID, "error", pubErr)
					}
				}
				c.JSON(http.StatusAccepted, h.approvalResponseMessage(approved, durableApproval))
				return
			}
		}
		// ── P0: Not found locally — broadcast via Redis ──
		if h.approvalBus != nil {
			if pubErr := h.approvalBus.PublishApproval(c.Request.Context(), h.approvalTenantID(c, taskID), "", taskID, result); pubErr != nil {
				log.Warn("approval bus publish failed", "task_id", taskID, "error", pubErr)
			}
			c.JSON(http.StatusAccepted, gin.H{"message": "approval signal forwarded to cluster", "task_id": taskID})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "no pending approval for this task"})
		return
	case 1:
		approval := pending[0]
		if h.engine != nil {
			_, durableExists, persisted, persistErr := h.engine.PersistApprovalResolution(c.Request.Context(), taskID, approval.ID, result)
			if persistErr != nil {
				if errors.Is(persistErr, orchestrator.ErrApprovalExpired) {
					c.JSON(http.StatusGone, gin.H{"error": "approval has expired", "approval_id": approval.ID})
					return
				}
				log.Error("durable approval resolution failed", "task_id", taskID, "approval_id", approval.ID, "error", persistErr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to persist approval decision"})
				return
			}
			if durableExists && !persisted {
				h.observeDurableApproval(c.Request.Context(), "conflict")
				c.JSON(http.StatusConflict, gin.H{"error": "approval was already resolved", "approval_id": approval.ID})
				return
			}
		}
		if !orchestrator.ResolveApproval(taskID, result) {
			// Lost the race — another resolver beat us between List and Resolve.
			c.JSON(http.StatusNotFound, gin.H{"error": "no pending approval for this task"})
			return
		}
		c.JSON(http.StatusOK, h.approvalResponseMessage(approved, approval))
		return
	default:
		// Multiple pending — the API contract requires explicit approval_id
		// to disambiguate. Surface the IDs so the caller can pick.
		ids := make([]string, 0, len(pending))
		for _, p := range pending {
			ids = append(ids, p.ID)
		}
		h.observeDurableApproval(c.Request.Context(), "conflict")
		c.JSON(http.StatusConflict, gin.H{
			"error":         "multiple pending approvals; specify approval_id",
			"pending_count": len(pending),
			"approval_ids":  ids,
			"pending":       pending,
		})
		return
	}
}

func (h *Handler) approvalTenantID(c *gin.Context, taskID string) string {
	if h.store != nil {
		var task *types.Task
		var err error
		if reader, ok := h.store.(store.TaskSummaryStore); ok {
			task, err = reader.GetTaskWithoutTrace(c.Request.Context(), taskID)
		} else {
			task, err = h.store.GetTask(c.Request.Context(), taskID)
		}
		if err == nil && task != nil && task.TenantID != "" {
			return task.TenantID
		}
	}
	if tenantID := principalFromGin(c).TenantID; tenantID != "" {
		return tenantID
	}
	return "default"
}

func (h *Handler) observeDurableApproval(ctx context.Context, event string) {
	if h.metrics != nil {
		h.metrics.ObserveDurableApproval(ctx, event)
	}
}

func (h *Handler) startDurableApprovalRecovery(taskID, approvalID string) {
	if h.engine == nil || taskID == "" || approvalID == "" {
		return
	}
	durableStore, ok := h.store.(store.DurableApprovalStore)
	if !ok {
		return
	}
	// Register every recovery before shutdown can snapshot workers or wait.
	recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), 90*time.Second)
	var token *activeRun
	if h.engine.HasOwnedSQLiteApprovalDispatcher() {
		if h.engine.Store != h.store {
			recoveryCancel()
			return
		}
		token = &activeRun{owned: true, cancel: recoveryCancel}
	}
	h.activeTasksMu.Lock()
	if h.shuttingDown || h.recoveryWorkers[approvalID] != nil {
		h.activeTasksMu.Unlock()
		recoveryCancel()
		return
	}
	if h.recoveryWorkers == nil {
		h.recoveryWorkers = make(map[string]context.CancelFunc)
	}
	h.recoveryWorkers[approvalID] = recoveryCancel
	if token != nil {
		if h.ownedApprovalWorkers == nil {
			h.ownedApprovalWorkers = make(map[string]ownedApprovalWorker)
		}
		h.ownedApprovalWorkers[approvalID] = ownedApprovalWorker{taskID, token}
	}
	h.wg.Add(1)
	h.activeTasksMu.Unlock()
	go func() {
		defer h.wg.Done()
		defer recoveryCancel()
		defer func() { h.activeTasksMu.Lock(); delete(h.recoveryWorkers, approvalID); h.activeTasksMu.Unlock() }()
		if token != nil {
			defer func() {
				h.activeTasksMu.Lock()
				if h.activeTasks[taskID] == token {
					delete(h.activeTasks, taskID)
				}
				if worker, ok := h.ownedApprovalWorkers[approvalID]; ok && worker.run == token {
					delete(h.ownedApprovalWorkers, approvalID)
				}
				h.activeTasksMu.Unlock()
			}()
			defer func() {
				if recover() != nil {
					h.observeDurableApproval(context.Background(), "recovery_failure")
					log.Error("owned approval recovery panicked", "task_id", taskID, "approval_id", approvalID)
				}
			}()
		}

		ctx := recoveryCtx
		owner := "approval-recovery-" + uuid.NewString()
		for {
			if ctx.Err() != nil {
				return
			}
			if token != nil {
				h.activeTasksMu.Lock()
				current := h.activeTasks[taskID]
				if current == nil {
					h.activeTasks[taskID] = token
				}
				h.activeTasksMu.Unlock()
				if current != nil && current != token {
					select {
					case <-ctx.Done():
						return
					case <-time.After(500 * time.Millisecond):
						continue
					}
				}
			}
			task, err := h.store.GetTask(ctx, taskID)
			if err != nil {
				h.observeDurableApproval(ctx, "recovery_failure")
				return
			}
			tenantID := task.TenantID
			if tenantID == "" {
				tenantID = "default"
			}
			approval, err := durableStore.GetApproval(ctx, approvalID, tenantID)
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					h.observeDurableApproval(ctx, "recovery_failure")
				}
				return
			}
			if approval.Status != types.ApprovalApproved && approval.Status != types.ApprovalRejected {
				return
			}
			recovered, err := h.engine.DispatchApprovalRecovery(ctx, task, approval, owner)
			if errors.Is(err, store.ErrTaskLeaseBusy) || (token != nil && !recovered && errors.Is(err, store.ErrSQLiteExecutionConflict)) {
				select {
				case <-ctx.Done():
					h.observeDurableApproval(ctx, "recovery_failure")
					return
				case <-time.After(500 * time.Millisecond):
					continue
				}
			}
			if err != nil {
				h.observeDurableApproval(ctx, "recovery_failure")
				log.Error("durable approval recovery failed", "task_id", taskID, "approval_id", approvalID, "error", err)
			} else if recovered {
				log.Info("durable approval recovered", "task_id", taskID, "approval_id", approvalID, "status", types.StatusPaused)
			}
			return
		}
	}()
}

func (h *Handler) approvalResponseMessage(approved bool, approval *types.ApprovalRequest) gin.H {
	if approved {
		return gin.H{"message": "task action approved", "approval": approval}
	}
	return gin.H{"message": "task action rejected", "approval": approval}
}

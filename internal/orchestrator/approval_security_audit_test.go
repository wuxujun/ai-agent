package orchestrator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/wuxujun/ai-agent/internal/approvalcrypto"
	"github.com/wuxujun/ai-agent/internal/config"
	projectlogger "github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/planner"
	storepkg "github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

func TestApprovalBusRejectsTenantMismatchAndMissingTenant(t *testing.T) {
	defaultApprovals.reset()
	t.Cleanup(defaultApprovals.reset)

	taskID := "bus-tenant-task"
	req := &types.ApprovalRequest{
		TaskID:   taskID,
		TenantID: "tenant-a",
		Action:   "write_file",
	}
	approvalID, resultCh := RegisterApproval(taskID, req)
	defer RemoveApproval(approvalID)

	bus := &ApprovalBus{}
	send := func(msg busMessage) {
		payload, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("marshal bus message: %v", err)
		}
		bus.dispatchApproval(&redis.Message{
			Channel: approvalChannel,
			Payload: string(payload),
		})
	}

	// Missing tenant_id must be rejected.
	send(busMessage{
		Type:       "approve",
		ApprovalID: approvalID,
		TaskID:     taskID,
		Result:     &types.ApprovalResult{Approved: true, ActorID: "attacker"},
	})
	// Mismatched tenant_id with explicit approval_id must be rejected.
	send(busMessage{
		Type:       "approve",
		TenantID:   "tenant-b",
		ApprovalID: approvalID,
		TaskID:     taskID,
		Result:     &types.ApprovalResult{Approved: true, ActorID: "attacker"},
	})
	// Mismatched tenant_id with empty approval_id fallback must be rejected.
	send(busMessage{
		Type:     "approve",
		TenantID: "tenant-b",
		TaskID:   taskID,
		Result:   &types.ApprovalResult{Approved: true, ActorID: "attacker"},
	})

	select {
	case got := <-resultCh:
		t.Fatalf("unexpectedly resolved approval for mismatched/missing tenant: %+v", got)
	default:
	}

	// Matching tenant_id must succeed.
	send(busMessage{
		Type:       "approve",
		TenantID:   "tenant-a",
		ApprovalID: approvalID,
		TaskID:     taskID,
		Result:     &types.ApprovalResult{Approved: true, ActorID: "reviewer-a"},
	})

	select {
	case got := <-resultCh:
		if !got.Approved || got.ActorID != "reviewer-a" {
			t.Fatalf("unexpected approval result: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("expected matching tenant approval to resolve")
	}
}

func TestRecoverApprovedApprovalExpiresAfterTTL(t *testing.T) {
	restore := config.OverrideForTesting(func(c *config.Config) {
		c.Approval.TTLSeconds = 60
	})
	defer restore()

	codec, err := approvalcrypto.New(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("dispatch_recovery_expires_stale_approved", func(t *testing.T) {
		st := storepkg.NewMemoryStore()
		exec := &recoveryExecutor{}
		engine := &Engine{Store: st, ApprovalCodec: codec, Executor: exec}

		task := &types.Task{
			ID:         "ttl-task-mem",
			TenantID:   "tenant-a",
			Goal:       "write file",
			Status:     types.StatusAwaitingApproval,
			MaxSteps:   5,
			ToolBudget: 5,
		}
		if err := st.SaveFullTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		actionPayload, err := codec.EncryptBound([]byte(`{"action":"write_file","parameters":{"path":"a.txt","content":"hello"}}`), approvalcrypto.Binding{
			Purpose: approvalcrypto.PurposeApprovalAction, TenantID: "tenant-a", TaskID: task.ID, ApprovalID: "ap-ttl-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		resPayload, err := codec.EncryptBound([]byte(`{"approved":true,"actor_id":"reviewer-1"}`), approvalcrypto.Binding{
			Purpose: approvalcrypto.PurposeApprovalResolution, TenantID: "tenant-a", TaskID: task.ID, ApprovalID: "ap-ttl-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		approval := &types.DurableApproval{
			ID:                "ap-ttl-1",
			TaskID:            task.ID,
			TenantID:          "tenant-a",
			Status:            types.ApprovalApproved,
			CreatedAt:         time.Now().Add(-5 * time.Minute),
			ResolvedAt:        time.Now().Add(-2 * time.Minute),
			Request:           types.ApprovalRequest{ID: "ap-ttl-1", TaskID: task.ID, TenantID: "tenant-a", Action: "write_file", RiskLevel: types.RiskLevelHigh},
			ActionPayload:     actionPayload,
			ResolutionPayload: resPayload,
		}
		if err := st.CreateApproval(t.Context(), approval); err != nil {
			t.Fatal(err)
		}

		recovered, recErr := engine.DispatchApprovalRecovery(t.Context(), task, approval, "owner-1")
		if recovered || !errors.Is(recErr, ErrApprovalExpired) {
			t.Fatalf("DispatchApprovalRecovery = (%v, %v), want (false, ErrApprovalExpired)", recovered, recErr)
		}
		if exec.calls != 0 {
			t.Fatalf("executor calls = %d, want 0", exec.calls)
		}
		stored, getErr := st.GetApproval(t.Context(), approval.ID, approval.TenantID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if stored.Status != types.ApprovalExpired {
			t.Fatalf("stored approval status = %s, want expired", stored.Status)
		}
	})

	t.Run("sqlite_owned_recovery_expires_stale_approved", func(t *testing.T) {
		engine, st, task, options := sqliteOwnedFixture(t)
		task.Status = types.StatusAwaitingApproval
		task.StepCount = 0
		if err := st.SaveFullTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		exec := &recoveryExecutor{}
		engine.ApprovalCodec = codec
		engine.Executor = exec

		actionPayload, err := codec.EncryptBound([]byte(`{"action":"write_file","parameters":{"path":"a.txt","content":"hello"}}`), approvalcrypto.Binding{
			Purpose: approvalcrypto.PurposeApprovalAction, TenantID: task.TenantID, TaskID: task.ID, ApprovalID: "ap-ttl-2",
		})
		if err != nil {
			t.Fatal(err)
		}
		resPayload, err := codec.EncryptBound([]byte(`{"approved":true,"actor_id":"reviewer-1"}`), approvalcrypto.Binding{
			Purpose: approvalcrypto.PurposeApprovalResolution, TenantID: task.TenantID, TaskID: task.ID, ApprovalID: "ap-ttl-2",
		})
		if err != nil {
			t.Fatal(err)
		}
		approval := &types.DurableApproval{
			ID:                "ap-ttl-2",
			TaskID:            task.ID,
			TenantID:          task.TenantID,
			Status:            types.ApprovalApproved,
			CreatedAt:         time.Now().Add(-5 * time.Minute),
			ResolvedAt:        time.Now().Add(-2 * time.Minute),
			Request:           types.ApprovalRequest{ID: "ap-ttl-2", TaskID: task.ID, TenantID: task.TenantID, Action: "write_file", RiskLevel: types.RiskLevelHigh},
			ActionPayload:     actionPayload,
			ResolutionPayload: resPayload,
		}
		if err := st.CreateApproval(t.Context(), approval); err != nil {
			t.Fatal(err)
		}
		options.Cleanup = func(context.Context, SQLiteOwnedExecutionIdentity) (string, error) {
			return strings.Repeat("c", 64), nil
		}
		recovered, recErr := engine.RunOwnedSQLiteApprovalRecovery(t.Context(), st, task, approval, options)
		if recovered || !errors.Is(recErr, ErrApprovalExpired) {
			t.Fatalf("RunOwnedSQLiteApprovalRecovery = (%v, %v), want (false, ErrApprovalExpired)", recovered, recErr)
		}
		if exec.calls != 0 {
			t.Fatalf("executor calls = %d, want 0", exec.calls)
		}
		stored, getErr := st.GetApproval(t.Context(), approval.ID, approval.TenantID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if stored.Status != types.ApprovalExpired {
			t.Fatalf("stored approval status = %s, want expired", stored.Status)
		}
	})
}

func TestPersistApprovalResolutionWritesStructuredAuditLogWithoutPlaintext(t *testing.T) {
	dir := t.TempDir()
	if err := projectlogger.Configure(projectlogger.Options{
		Level:         "info",
		Console:       false,
		FileEnabled:   true,
		Directory:     dir,
		RetentionDays: 7,
	}); err != nil {
		t.Fatalf("configure logger: %v", err)
	}
	t.Cleanup(func() {
		_ = projectlogger.Close()
		projectlogger.Reinit("info")
	})

	st := storepkg.NewMemoryStore()
	codec, err := approvalcrypto.New(bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatal(err)
	}
	workspace := "workspace/demo"
	engine := &Engine{Store: st, ApprovalCodec: codec}
	task := &types.Task{ID: "audit-task", TenantID: "tenant-audit", Goal: "write", Status: types.StatusAwaitingApproval, Workspace: workspace}
	if err := st.SaveFullTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}

	createPending := func(id string) {
		actionJSON, _ := json.Marshal(planner.ActionCall{
			Action:     "write_file",
			Parameters: map[string]any{"path": "secret.txt", "content": "super-secret-plaintext"},
		})
		cipher, encErr := codec.EncryptBound(actionJSON, approvalcrypto.Binding{
			Purpose: approvalcrypto.PurposeApprovalAction, TenantID: "tenant-audit", TaskID: task.ID, ApprovalID: id,
		})
		if encErr != nil {
			t.Fatal(encErr)
		}
		if err := st.CreateApproval(t.Context(), &types.DurableApproval{
			ID: id, TaskID: task.ID, TenantID: "tenant-audit", Status: types.ApprovalPending,
			Request:       types.ApprovalRequest{ID: id, TaskID: task.ID, TenantID: "tenant-audit", Action: "write_file", RiskLevel: types.RiskLevelHigh, Workspace: workspace},
			ActionPayload: cipher,
		}); err != nil {
			t.Fatal(err)
		}
	}

	createPending("ap-approve-mod")
	createPending("ap-reject")

	_, exists, persisted, err := engine.PersistApprovalResolution(t.Context(), task.ID, "ap-approve-mod", types.ApprovalResult{
		Approved:   true,
		ActorID:    "approver-1",
		Parameters: map[string]any{"path": "safe.txt", "content": "replacement-secret-plaintext"},
	})
	if err != nil || !exists || !persisted {
		t.Fatalf("PersistApprovalResolution(approve) = (%v, %v, %v)", exists, persisted, err)
	}

	_, exists, persisted, err = engine.PersistApprovalResolution(t.Context(), task.ID, "ap-reject", types.ApprovalResult{
		Approved: false,
		ActorID:  "reviewer-2",
		Message:  "not allowed",
	})
	if err != nil || !exists || !persisted {
		t.Fatalf("PersistApprovalResolution(reject) = (%v, %v, %v)", exists, persisted, err)
	}

	_ = projectlogger.Close()

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected log file in %s, err=%v", dir, err)
	}
	var auditRecords []map[string]any
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		f, openErr := os.Open(filepath.Join(dir, entry.Name()))
		if openErr != nil {
			t.Fatal(openErr)
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, "super-secret-plaintext") || strings.Contains(line, "replacement-secret-plaintext") {
				_ = f.Close()
				t.Fatalf("audit log leaked plaintext payload: %s", line)
			}
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "approval decision persisted" {
				auditRecords = append(auditRecords, rec)
			}
		}
		_ = f.Close()
	}

	if len(auditRecords) != 2 {
		t.Fatalf("got %d audit records, want 2", len(auditRecords))
	}

	first := auditRecords[0]
	if first["tenant_id"] != "tenant-audit" || first["task_id"] != task.ID || first["approval_id"] != "ap-approve-mod" ||
		first["actor_id"] != "approver-1" || first["approved"] != true || first["parameter_modified"] != true || first["timestamp"] == "" {
		t.Fatalf("unexpected approve audit record: %+v", first)
	}

	second := auditRecords[1]
	if second["tenant_id"] != "tenant-audit" || second["task_id"] != task.ID || second["approval_id"] != "ap-reject" ||
		second["actor_id"] != "reviewer-2" || second["approved"] != false || second["parameter_modified"] != false || second["timestamp"] == "" {
		t.Fatalf("unexpected reject audit record: %+v", second)
	}
}

func TestStepTraceActorIDRecordedOnRejectionAndModification(t *testing.T) {
	t.Parallel()
	st := storepkg.NewMemoryStore()
	codec, err := approvalcrypto.New(bytes.Repeat([]byte{0x66}, 32))
	if err != nil {
		t.Fatal(err)
	}
	registry := NewApprovalStore()
	engine := &Engine{Store: st, Approvals: registry, ApprovalCodec: codec}

	task := &types.Task{ID: "trace-actor-task", TenantID: "tenant-a", Goal: "write", Status: types.StatusRunning}
	if err := st.SaveFullTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, apErr := engine.SuspendForApproval(ctx, task, "write_file", map[string]any{"path": "a.txt", "content": "old"})
		done <- apErr
	}()

	var approvalID string
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if pending := registry.List(task.ID); len(pending) == 1 {
			approvalID = pending[0].ID
			break
		}
		time.Sleep(time.Millisecond)
	}
	if approvalID == "" {
		t.Fatal("timed out waiting for pending approval")
	}

	// Reject with modified parameters and ActorID.
	if !registry.ResolveByIDForTask(task.ID, approvalID, types.ApprovalResult{
		Approved:   false,
		ActorID:    "reviewer-trace",
		Message:    "unsafe target",
		Parameters: map[string]any{"path": "b.txt", "content": "new"},
	}) {
		t.Fatal("failed to resolve approval")
	}
	if err := <-done; err != nil {
		t.Fatalf("SuspendForApproval returned error: %v", err)
	}

	if len(task.Trace) < 2 {
		t.Fatalf("expected parameter review and rejection traces, got %d", len(task.Trace))
	}
	hasActorLine := func(tr types.StepTrace, want string) bool {
		for _, ev := range tr.Evidence {
			for _, line := range ev.Lines {
				if line == want {
					return true
				}
			}
		}
		return false
	}
	if task.Trace[0].Action != "approval_parameter_review" || !hasActorLine(task.Trace[0], "actor_id: reviewer-trace") {
		t.Fatalf("parameter review trace missing actor_id in evidence = %+v", task.Trace[0])
	}
	if task.Trace[1].Action != "write_file" || !hasActorLine(task.Trace[1], "actor_id: reviewer-trace") {
		t.Fatalf("rejection trace missing actor_id in evidence = %+v", task.Trace[1])
	}
}

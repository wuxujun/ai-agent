package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/approvalcrypto"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/planner"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

func newTestBoundCodec(t *testing.T) *approvalcrypto.Codec {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	codec, err := approvalcrypto.NewFromBase64Keyring(base64.StdEncoding.EncodeToString(key), nil)
	if err != nil {
		t.Fatal(err)
	}
	return codec
}

type boundTestExecutor struct {
	run func()
}

func (e *boundTestExecutor) Execute(context.Context, *types.Task, *planner.PlanDecision) ([]types.StepTrace, error) {
	if e.run != nil {
		e.run()
	}
	return []types.StepTrace{{Step: 1, Action: "write_file", Observation: "ok"}}, nil
}

type failingCASStore struct {
	*store.SQLiteStore
}

func (f *failingCASStore) CompareAndSwapApprovalPayload(context.Context, string, string, store.ApprovalPayloadField, []byte, []byte) (bool, error) {
	return false, errors.New("simulated CAS write-back failure")
}

func TestApprovalBoundPayload_CrossTaskCopyFails(t *testing.T) {
	codec := newTestBoundCodec(t)
	st := store.NewMemoryStore()

	actionJSON, _ := json.Marshal(struct {
		Action     string         `json:"action"`
		Parameters map[string]any `json:"parameters"`
	}{Action: "write_file", Parameters: map[string]any{"path": "a.txt", "content": "hi"}})
	resJSON, _ := json.Marshal(types.ApprovalResult{Approved: true})

	// Seal payloads for task-A
	actionCipherA, err := codec.EncryptBound(actionJSON, approvalcrypto.Binding{
		Purpose: approvalcrypto.PurposeApprovalAction, TenantID: "tenant-1", TaskID: "task-A", ApprovalID: "app-A",
	})
	if err != nil {
		t.Fatal(err)
	}
	resCipherA, err := codec.EncryptBound(resJSON, approvalcrypto.Binding{
		Purpose: approvalcrypto.PurposeApprovalResolution, TenantID: "tenant-1", TaskID: "task-A", ApprovalID: "app-A",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Copy task-A's ciphertext into task-B's record
	taskB := &types.Task{
		ID: "task-B", TenantID: "tenant-1", Workspace: "ws",
		Status: types.StatusAwaitingApproval, MaxSteps: 5, ToolBudget: 5,
	}
	if err := st.SaveFullTask(t.Context(), taskB); err != nil {
		t.Fatal(err)
	}
	approvalB := &types.DurableApproval{
		ID: "app-B", TaskID: "task-B", TenantID: "tenant-1",
		Status: types.ApprovalApproved, ActionPayload: actionCipherA, ResolutionPayload: resCipherA,
		Request: types.ApprovalRequest{ID: "app-B", TaskID: "task-B", Action: "write_file", RiskLevel: types.RiskLevelHigh},
	}
	if err := st.CreateApproval(t.Context(), approvalB); err != nil {
		t.Fatal(err)
	}

	executed := false
	eng := &Engine{
		Store: st, ApprovalCodec: codec,
		Executor: &boundTestExecutor{run: func() { executed = true }},
	}
	recovered, err := eng.RecoverApprovedApproval(t.Context(), taskB, approvalB, "owner-1")
	if err == nil || recovered {
		t.Fatalf("expected cross-task decryption failure, got recovered=%v err=%v", recovered, err)
	}
	if executed {
		t.Fatal("executor should not run on cross-task copied payload")
	}
}

func TestApprovalBoundPayload_LegacyAutoUpgradeAndCAS(t *testing.T) {
	codec := newTestBoundCodec(t)
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "legacy-upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	restore := config.OverrideForTesting(func(c *config.Config) {
		c.Approval.AllowLegacyPayloads = true
	})
	defer restore()

	actionJSON, _ := json.Marshal(struct {
		Action     string         `json:"action"`
		Parameters map[string]any `json:"parameters"`
	}{Action: "write_file", Parameters: map[string]any{"path": "ok.txt", "content": "v2"}})
	resJSON, _ := json.Marshal(types.ApprovalResult{Approved: true})

	legacyAction, err := codec.Encrypt(actionJSON)
	if err != nil {
		t.Fatal(err)
	}
	legacyRes, err := codec.Encrypt(resJSON)
	if err != nil {
		t.Fatal(err)
	}
	if legacyAction[0] != 2 || legacyRes[0] != 2 {
		t.Fatalf("expected v2 legacy header, got %d, %d", legacyAction[0], legacyRes[0])
	}

	task := &types.Task{
		ID: "task-legacy", TenantID: "tenant-1", Workspace: "ws",
		Status: types.StatusAwaitingApproval, MaxSteps: 5, ToolBudget: 5,
	}
	if err := st.SaveFullTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	approval := &types.DurableApproval{
		ID: "app-legacy", TaskID: task.ID, TenantID: task.TenantID,
		Status: types.ApprovalPending, ActionPayload: legacyAction,
		Request: types.ApprovalRequest{ID: "app-legacy", TaskID: task.ID, Action: "write_file", RiskLevel: types.RiskLevelHigh},
	}
	if err := st.CreateApproval(t.Context(), approval); err != nil {
		t.Fatal(err)
	}
	ok, err := st.TransitionApproval(t.Context(), approval.ID, approval.TenantID, 1, types.ApprovalPending, types.ApprovalApproved, legacyRes)
	if err != nil || !ok {
		t.Fatalf("TransitionApproval = %v, %v", ok, err)
	}
	approval.Status = types.ApprovalApproved
	approval.Version = 2

	executed := false
	eng := &Engine{
		Store: st, ApprovalCodec: codec,
		Executor: &boundTestExecutor{run: func() { executed = true }},
	}
	recovered, err := eng.RecoverApprovedApproval(t.Context(), task, approval, "owner-1")
	if err != nil || !recovered || !executed {
		t.Fatalf("RecoverApprovedApproval = %v, %v (executed=%v)", recovered, err, executed)
	}

	updated, err := st.GetApproval(t.Context(), approval.ID, approval.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.ActionPayload) == 0 || updated.ActionPayload[0] != 3 {
		t.Fatalf("expected ActionPayload upgraded to v3, got %v", updated.ActionPayload[:1])
	}
	if len(updated.ResolutionPayload) == 0 || updated.ResolutionPayload[0] != 3 {
		t.Fatalf("expected ResolutionPayload upgraded to v3, got %v", updated.ResolutionPayload[:1])
	}

	// Verify CAS write-back failure does not break read/recovery.
	stFail, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "legacy-cas-fail.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stFail.Close() }()
	task2 := &types.Task{
		ID: "task-legacy-2", TenantID: "tenant-1", Workspace: "ws",
		Status: types.StatusAwaitingApproval, MaxSteps: 5, ToolBudget: 5,
	}
	if err := stFail.SaveFullTask(t.Context(), task2); err != nil {
		t.Fatal(err)
	}
	app2 := &types.DurableApproval{
		ID: "app-legacy-2", TaskID: task2.ID, TenantID: task2.TenantID,
		Status: types.ApprovalPending, ActionPayload: legacyAction,
		Request: types.ApprovalRequest{ID: "app-legacy-2", TaskID: task2.ID, Action: "write_file", RiskLevel: types.RiskLevelHigh},
	}
	if err := stFail.CreateApproval(t.Context(), app2); err != nil {
		t.Fatal(err)
	}
	if ok, err := stFail.TransitionApproval(t.Context(), app2.ID, app2.TenantID, 1, types.ApprovalPending, types.ApprovalApproved, legacyRes); err != nil || !ok {
		t.Fatal(err)
	}
	app2.Status = types.ApprovalApproved
	app2.Version = 2
	executed2 := false
	engFail := &Engine{
		Store: &failingCASStore{stFail}, ApprovalCodec: codec,
		Executor: &boundTestExecutor{run: func() { executed2 = true }},
	}
	recovered2, err := engFail.RecoverApprovedApproval(t.Context(), task2, app2, "owner-2")
	if err != nil || !recovered2 || !executed2 {
		t.Fatalf("RecoverApprovedApproval with CAS error = %v, %v (executed=%v)", recovered2, err, executed2)
	}
}

func TestApprovalBoundPayload_LegacyDisabledReturnsError(t *testing.T) {
	codec := newTestBoundCodec(t)
	st := store.NewMemoryStore()

	restore := config.OverrideForTesting(func(c *config.Config) {
		c.Approval.AllowLegacyPayloads = false
	})
	defer restore()

	actionJSON, _ := json.Marshal(struct {
		Action     string         `json:"action"`
		Parameters map[string]any `json:"parameters"`
	}{Action: "write_file", Parameters: map[string]any{"path": "ok.txt"}})
	legacyAction, err := codec.Encrypt(actionJSON)
	if err != nil {
		t.Fatal(err)
	}

	task := &types.Task{
		ID: "task-no-legacy", TenantID: "tenant-1", Workspace: "ws",
		Status: types.StatusAwaitingApproval, MaxSteps: 5, ToolBudget: 5,
	}
	if err := st.SaveFullTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	approval := &types.DurableApproval{
		ID: "app-no-legacy", TaskID: task.ID, TenantID: task.TenantID,
		Status: types.ApprovalApproved, ActionPayload: legacyAction,
		Request: types.ApprovalRequest{ID: "app-no-legacy", TaskID: task.ID, Action: "write_file", RiskLevel: types.RiskLevelHigh},
	}
	if err := st.CreateApproval(t.Context(), approval); err != nil {
		t.Fatal(err)
	}

	eng := &Engine{
		Store: st, ApprovalCodec: codec,
		Executor: &boundTestExecutor{run: func() {}},
	}
	recovered, err := eng.RecoverApprovedApproval(t.Context(), task, approval, "owner-1")
	if recovered || !errors.Is(err, approvalcrypto.ErrLegacyPayloadDisabled) {
		t.Fatalf("expected ErrLegacyPayloadDisabled, got recovered=%v err=%v", recovered, err)
	}
}

func TestApprovalBoundPayload_PurposeIsolation(t *testing.T) {
	codec := newTestBoundCodec(t)
	st := store.NewMemoryStore()
	registry := NewApprovalStore()

	task := &types.Task{
		ID: "task-purpose", TenantID: "tenant-1", Workspace: "ws",
		Status: types.StatusRunning, MaxSteps: 5, ToolBudget: 5,
	}
	if err := st.SaveFullTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}

	var capturedApprovalID string
	eng := &Engine{
		Store: st, Approvals: registry, ApprovalCodec: codec,
		ApprovalCallback: func(_ string, req *types.ApprovalRequest) {
			capturedApprovalID = req.ID
			// Approve via PersistApprovalResolution (writes PurposeApprovalResolution),
			// then reject in-memory so consumeDurableApproval performs the rejection override
			// (writes PurposeApprovalRejectionOverride).
			if _, _, _, err := (&Engine{Store: st, ApprovalCodec: codec}).PersistApprovalResolution(
				context.Background(), task.ID, req.ID, types.ApprovalResult{Approved: true},
			); err != nil {
				t.Errorf("PersistApprovalResolution: %v", err)
			}
			registry.ResolveByID(req.ID, types.ApprovalResult{Approved: false, Message: "override reject"})
		},
	}

	approved, _, err := eng.SuspendForApproval(t.Context(), task, "write_file", map[string]any{"path": "x.txt", "content": "secret"})
	if err != nil || approved {
		t.Fatalf("SuspendForApproval = %v, %v", approved, err)
	}

	record, err := st.GetApproval(t.Context(), capturedApprovalID, task.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(record.ActionPayload) == 0 || record.ActionPayload[0] != 3 {
		t.Fatalf("ActionPayload not v3: %v", record.ActionPayload)
	}
	if len(record.ResolutionPayload) == 0 || record.ResolutionPayload[0] != 3 {
		t.Fatalf("ResolutionPayload (rejection override) not v3: %v", record.ResolutionPayload)
	}

	// Verify ActionPayload only opens with PurposeApprovalAction.
	for _, wrongPurpose := range []string{approvalcrypto.PurposeApprovalResolution, approvalcrypto.PurposeApprovalRejectionOverride} {
		if _, err := codec.DecryptBound(record.ActionPayload, approvalcrypto.Binding{
			Purpose: wrongPurpose, TenantID: record.TenantID, TaskID: record.TaskID, ApprovalID: record.ID,
		}, false); err == nil {
			t.Fatalf("ActionPayload decrypted with wrong purpose %q", wrongPurpose)
		}
	}

	// Verify rejection override payload only opens with PurposeApprovalRejectionOverride.
	for _, wrongPurpose := range []string{approvalcrypto.PurposeApprovalAction, approvalcrypto.PurposeApprovalResolution} {
		if _, err := codec.DecryptBound(record.ResolutionPayload, approvalcrypto.Binding{
			Purpose: wrongPurpose, TenantID: record.TenantID, TaskID: record.TaskID, ApprovalID: record.ID,
		}, false); err == nil {
			t.Fatalf("RejectionOverride payload decrypted with wrong purpose %q", wrongPurpose)
		}
	}

	// Verify normal ResolutionPayload only opens with PurposeApprovalResolution.
	normalRes, err := codec.EncryptBound([]byte(`{"approved":true}`), approvalcrypto.Binding{
		Purpose: approvalcrypto.PurposeApprovalResolution, TenantID: record.TenantID, TaskID: record.TaskID, ApprovalID: record.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, wrongPurpose := range []string{approvalcrypto.PurposeApprovalAction, approvalcrypto.PurposeApprovalRejectionOverride} {
		if _, err := codec.DecryptBound(normalRes, approvalcrypto.Binding{
			Purpose: wrongPurpose, TenantID: record.TenantID, TaskID: record.TaskID, ApprovalID: record.ID,
		}, false); err == nil {
			t.Fatalf("ResolutionPayload decrypted with wrong purpose %q", wrongPurpose)
		}
	}
	_ = planner.ActionCall{}
	_ = time.Second
}

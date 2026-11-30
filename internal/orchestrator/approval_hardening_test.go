package orchestrator

import (
	"encoding/json"
	"github.com/wuxujun/ai-agent/internal/approvalcrypto"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
	"strings"
	"testing"
)

func TestApprovalModifiedParametersRejectedBeforeResume(t *testing.T) {
	for _, params := range []map[string]any{
		{"command": "git", "args": "diff --ext-diff"},
		{"command": "git", "args": `diff "`},
		{"command": ""},
	} {
		e := &Engine{Approvals: NewApprovalStore()}
		task := &types.Task{ID: "modified", Workspace: "approval-workspace"}
		e.ApprovalCallback = func(_ string, req *types.ApprovalRequest) {
			e.Approvals.ResolveByID(req.ID, types.ApprovalResult{Approved: true, Parameters: params})
		}
		approved, _, err := e.SuspendForApproval(t.Context(), task, "execute_code", map[string]any{"command": "git", "args": "diff"})
		if err != nil {
			t.Fatal(err)
		}
		if approved {
			t.Fatal("invalid replacement approved")
		}
		if len(task.Trace) == 0 {
			t.Fatal("missing rejection audit")
		}
	}
}

func TestApprovalParameterAuditPersistsSafeSummaries(t *testing.T) {
	e, task, record, _ := recoveryParametersFixture(t)
	request := e.BuildApprovalRequest(task, "write_file", map[string]any{"path": "original.txt", "content": "original"})
	result := ReviewApprovalResult(request, types.ApprovalResult{Approved: true, Parameters: map[string]any{"path": "approved.txt", "content": "sensitive-contents", "api_key": "secret-value"}})
	if !result.Approved || len(result.OriginalParameterSummary) == 0 || len(result.ModifiedParameterSummary) == 0 {
		t.Fatalf("missing audit: %+v", result)
	}
	audit := strings.Join(result.ModifiedParameterSummary, ";")
	if strings.Contains(audit, "secret-value") || strings.Contains(audit, "sensitive-contents") {
		t.Fatal("audit exposes secrets")
	}
	if _, _, _, err := e.PersistApprovalResolution(t.Context(), task.ID, record.ID, result); err != nil {
		t.Fatal(err)
	}
	saved, err := e.Store.(store.DurableApprovalStore).GetApproval(t.Context(), record.ID, task.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.ApprovalCodec.DecryptBound(saved.ResolutionPayload, approvalcrypto.Binding{
		Purpose:    approvalcrypto.PurposeApprovalResolution,
		TenantID:   saved.TenantID,
		TaskID:     saved.TaskID,
		ApprovalID: saved.ID,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	plain := res.Plaintext
	var persisted types.ApprovalResult
	if err := json.Unmarshal(plain, &persisted); err != nil {
		t.Fatal(err)
	}
	// The persisted request metadata is authoritative, never client audit fields.
	if len(persisted.OriginalParameterSummary) == 0 || len(persisted.ModifiedParameterSummary) == 0 {
		t.Fatal("modified summary not persisted")
	}
}

func TestApprovalRejectsModifiedPathPolicy(t *testing.T) {
	for _, path := range []string{"../outside", ".git/config"} {
		result := ReviewApprovalResult(&types.ApprovalRequest{Action: "write_file", Workspace: "approval-workspace"}, types.ApprovalResult{Approved: true, Parameters: map[string]any{"path": path, "content": "x"}})
		if result.Approved {
			t.Fatalf("accepted modified path %s", path)
		}
	}
}

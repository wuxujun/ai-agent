package orchestrator

import (
	"testing"

	"github.com/wuxujun/ai-agent/internal/types"
)

// R-1: legacy rows (no TerminationKind) cancelled through the API must not
// resume an approved action; other legacy cancellations stay recoverable.
func TestLegacyAPICancellationIsNotApprovalRecoverable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		task    types.Task
		want    bool
	}{
		{"api cancel", types.Task{Status: types.StatusFailed, ErrorCode: "task_canceled", ErrorMessage: "Task was canceled via API."}, false},
		{"api cancel with context text", types.Task{Status: types.StatusFailed, ErrorCode: "task_canceled", ErrorMessage: "Task was canceled via API.", FinalAnswer: "context canceled"}, false},
		{"generic cancel", types.Task{Status: types.StatusFailed, ErrorCode: "task_canceled", ErrorMessage: "Task was canceled."}, true},
		{"client disconnect", types.Task{Status: types.StatusFailed, ErrorCode: "client_disconnected"}, true},
		{"timeout", types.Task{Status: types.StatusFailed, ErrorCode: "execution_timeout"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := tc.task
			if got := isRecoverableApprovalTask(&task); got != tc.want {
				t.Fatalf("recoverable = %t, want %t", got, tc.want)
			}
		})
	}
}

package orchestrator

import (
	"github.com/wuxujun/ai-agent/internal/planner"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

// ReviewApprovalResult derives audit summaries from trusted request metadata and
// rechecks replacement parameters before an approval can resume execution.
func ReviewApprovalResult(request *types.ApprovalRequest, result types.ApprovalResult) types.ApprovalResult {
	result.OriginalParameterSummary = append([]string(nil), request.ParameterSummary...)
	result.ModifiedParameterSummary = append([]string(nil), request.ParameterSummary...)
	if result.Parameters != nil {
		result.ModifiedParameterSummary = approvalParameterSummary(result.Parameters)
		if result.Approved {
			err := planner.ValidateToolArguments(request.Action, result.Parameters)
			if err == nil {
				err = tools.ValidateApprovalPolicy(request.Workspace, request.Action, result.Parameters)
			}
			if err != nil {
				result.Approved = false
				result.Message = "Approval rejected: modified parameters failed validation"
			}
		}
	}
	return result
}

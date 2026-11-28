package tools

import (
	"github.com/wuxujun/ai-agent/internal/policy"
	"path/filepath"
	"strings"
)

// ValidateApprovalPolicy performs side-effect-free path/command checks on
// replacement arguments. Execute still checks policy again at the point of use.
func ValidateApprovalPolicy(workspace, action string, params map[string]any) error {
	switch action {
	case "execute_code":
		if err := policy.ValidateWorkspace(workspace); err != nil {
			return err
		}
		command, _ := params["command"].(string)
		raw, _ := params["args"].(string)
		args, err := splitCommandArgs(raw)
		if err != nil {
			return err
		}
		return policy.ValidateCommandArgs(strings.TrimSpace(command), args)
	case "write_file", "apply_patch":
		if err := policy.ValidateWorkspace(workspace); err != nil {
			return err
		}
		path, _ := params["path"].(string)
		path = strings.TrimSpace(path)
		if err := policy.ValidateMutableWorkspacePath(workspace, path); err != nil {
			return err
		}
		return policy.ValidateWritePath(workspace, filepath.Join(workspace, path))
	}
	return nil
}

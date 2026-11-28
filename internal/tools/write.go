package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wuxujun/ai-agent/internal/policy"
	"github.com/wuxujun/ai-agent/internal/types"
)

type WriteFileTool struct{}

func (t *WriteFileTool) Name() string {
	return "write_file"
}

func (t *WriteFileTool) RiskLevel() types.RiskLevel {
	return types.RiskLevelHigh
}

func (t *WriteFileTool) Description() string {
	return "Write content to a file in the workspace"
}

func (t *WriteFileTool) Parameters() map[string]any {
	return map[string]any{
		"path":    map[string]any{"type": "string", "description": "Workspace-relative file path to write"},
		"content": map[string]any{"type": "string", "description": "Content to write to the file"},
	}
}

func (t *WriteFileTool) Validate(params map[string]any) error {
	path, _ := params["path"].(string)
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("write_file requires non-empty path")
	}
	if filepath.IsAbs(path) || hasParentPathSegment(path) {
		return fmt.Errorf("invalid write_file path")
	}
	if _, ok := params["content"].(string); !ok {
		return fmt.Errorf("write_file requires content string parameter")
	}
	return nil
}

func (t *WriteFileTool) Execute(ctx context.Context, workspace string, params map[string]interface{}) (*ToolResult, error) {
	if err := policy.ValidateWorkspace(workspace); err != nil {
		return nil, fmt.Errorf("write_file policy violation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := t.Validate(params); err != nil {
		return nil, err
	}
	path, _ := params["path"].(string)
	path = strings.TrimSpace(path)
	if err := policy.ValidateMutableWorkspacePath(workspace, path); err != nil {
		return nil, fmt.Errorf("write_file path violation: %w", err)
	}
	content, _ := params["content"].(string)
	err := writeFile(ctx, workspace, path, content)
	if err != nil {
		return nil, err
	}
	return &ToolResult{
		Query:       path,
		Observation: fmt.Sprintf("successfully wrote %d characters to %s", len(content), path),
	}, nil
}

func init() {
	Register(&WriteFileTool{})
}

// WriteFile writes the given content to a relative path inside the workspace.
// It automatically creates any parent directories that do not exist.
func WriteFile(workspace string, relativePath string, content string) error {
	return writeFile(context.Background(), workspace, relativePath, content)
}

func writeFile(ctx context.Context, workspace, relativePath, content string) error {
	if err := policy.ValidateMutableWorkspacePath(workspace, relativePath); err != nil {
		return err
	}
	full := filepath.Join(workspace, relativePath)
	if err := policy.ValidateWritePath(workspace, full); err != nil {
		return err
	}

	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeFileInRootFromReader(ctx, root, relativePath, strings.NewReader(content))
}

func writeFileInRoot(root *os.Root, relativePath, content string) error {
	return writeFileInRootFromReader(context.Background(), root, relativePath, strings.NewReader(content))
}

func writeFileInRootFromReader(ctx context.Context, root *os.Root, relativePath string, content io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := root.MkdirAll(filepath.Dir(relativePath), 0755); err != nil {
		return err
	}
	return replaceWorkspaceFileAtomically(ctx, root, relativePath, content, true)
}

func hasParentPathSegment(path string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(path), "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

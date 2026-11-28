package policy

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/wuxujun/ai-agent/internal/config"
	"golang.org/x/text/unicode/norm"
)

// ValidateMutableWorkspacePath protects executable VCS metadata in addition to
// workspace containment. Both the supplied and resolved paths are checked so
// an in-workspace symlink cannot alias protected metadata or a denied path.
// Denylist globs use path.Match syntax, / separators, NFC and case folding;
// matching an ancestor also denies all descendants. Invalid globs fail closed.
func ValidateMutableWorkspacePath(workspace, relativePath string) error {
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(relativePath) == "" || !utf8.ValidString(relativePath) || strings.ContainsRune(relativePath, 0) || filepath.IsAbs(relativePath) || filepath.VolumeName(relativePath) != "" {
		return errors.New("mutable workspace path must be non-empty and relative")
	}
	// Reject traversal before Clean can erase sensitive segments.
	for _, segment := range strings.Split(filepath.ToSlash(relativePath), "/") {
		if segment == ".." {
			return errors.New("mutable workspace path contains parent traversal")
		}
	}
	patterns := config.Get().Tool.WriteDenylist
	if err := validateMutableSegments(relativePath, patterns); err != nil {
		return err
	}
	full := filepath.Join(workspace, relativePath)
	if err := ValidateWritePath(workspace, full); err != nil {
		return err
	}
	wAbs, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	wReal, err := evalExistingPath(wAbs)
	if err != nil {
		return err
	}
	fullAbs, err := filepath.Abs(full)
	if err != nil {
		return err
	}
	resolved, err := evalExistingPath(fullAbs)
	if err != nil {
		return err
	}
	realRelative, err := filepath.Rel(wReal, resolved)
	if err != nil {
		return err
	}
	return validateMutableSegments(realRelative, patterns)
}

func validateMutableSegments(relativePath string, patterns []string) error {
	normalized := norm.NFC.String(filepath.ToSlash(relativePath))
	for _, segment := range strings.Split(normalized, "/") {
		for _, protected := range []string{".git", ".hg", ".svn", ".jj", ".gitmodules", ".gitattributes"} {
			if strings.EqualFold(segment, protected) {
				return errors.New("writing VCS metadata is forbidden")
			}
		}
	}
	// Validate every pattern before matching; a nonmatching invalid entry must
	// never silently disable protection.
	for _, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" || strings.HasPrefix(pattern, "/") || strings.ContainsRune(pattern, '\\') {
			return errors.New("invalid tool.write_denylist glob")
		}
		for _, segment := range strings.Split(pattern, "/") {
			if segment == ".." {
				return errors.New("invalid tool.write_denylist glob")
			}
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("invalid tool.write_denylist glob: %w", err)
		}
	}
	candidate := strings.ToLower(path.Clean(normalized))
	for candidate != "." {
		for _, pattern := range patterns {
			match, err := path.Match(strings.ToLower(norm.NFC.String(pattern)), candidate)
			if err != nil {
				return fmt.Errorf("invalid tool.write_denylist glob: %w", err)
			}
			if match {
				return errors.New("workspace path denied by tool.write_denylist")
			}
		}
		parent := path.Dir(candidate)
		if parent == candidate {
			break
		}
		candidate = parent
	}
	return nil
}

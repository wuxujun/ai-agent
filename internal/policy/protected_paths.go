package policy

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
)

var protectedPaths atomic.Pointer[ProtectedPaths]

// ProtectedPaths is an immutable, canonical service-data boundary. Preparing a
// candidate does not change the live policy, so failed reloads cannot expose data.
type ProtectedPaths struct {
	paths []string
}

// CanonicalPath resolves an absolute path, including existing symlink ancestors
// of a directory or file that has not been created yet.
func CanonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return evalExistingPath(abs)
}

func NewProtectedPaths(paths []string) (*ProtectedPaths, error) {
	p := &ProtectedPaths{}
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			return nil, fmt.Errorf("protected path must not be empty")
		}
		real, err := CanonicalPath(path)
		if err != nil {
			return nil, fmt.Errorf("resolve protected path: %w", err)
		}
		p.paths = append(p.paths, filepath.Clean(real))
	}
	return p, nil
}

// SetProtectedPaths replaces the live boundary only after every path resolves.
// Passing nil clears the boundary (primarily useful for isolated tests).
func SetProtectedPaths(paths []string) error {
	p, err := NewProtectedPaths(paths)
	if err != nil {
		return err
	}
	p.Install()
	return nil
}

// Install publishes an already validated candidate without fallible filesystem
// work. Reload callers must run all other fallible checks before calling it.
func (p *ProtectedPaths) Install() {
	protectedPaths.Store(p)
}

// ValidateWorkspace checks a tenant root against this candidate, not live state.
func (p *ProtectedPaths) ValidateWorkspace(root string) error {
	return validateWorkspace(root, p)
}

func pathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

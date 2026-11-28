package skills

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// readSkillFile pins every directory under an opened root, rejects symlinks
// and special files before opening, and bounds reads even if a file grows.
func readSkillFile(dir, name string, limit int) ([]byte, error) {
	if !validResourcePath(name) {
		return nil, fmt.Errorf("skills: invalid resource path")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("skills: invalid skill directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("skills: open skill directory failed")
	}
	defer func() { _ = root.Close() }()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("skills: skill directory changed")
	}
	parts := strings.Split(filepath.ToSlash(name), "/")
	for _, part := range parts[:len(parts)-1] {
		info, err := root.Lstat(part)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("skills: invalid resource directory")
		}
		next, err := root.OpenRoot(part)
		if err != nil {
			return nil, fmt.Errorf("skills: open resource directory failed")
		}
		stat, err := next.Stat(".")
		if err != nil || !os.SameFile(info, stat) {
			_ = next.Close()
			return nil, fmt.Errorf("skills: resource directory changed")
		}
		_ = root.Close()
		root = next
	}
	leaf := parts[len(parts)-1]
	info, err = root.Lstat(leaf)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("skills: resource must be a regular file")
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("skills: file exceeds %d bytes", limit)
	}
	f, err := openSkillFile(root, leaf)
	if err != nil {
		return nil, fmt.Errorf("skills: open resource failed")
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || !os.SameFile(info, stat) {
		return nil, fmt.Errorf("skills: resource changed")
	}
	// Recheck the pathname as well, so replacement with a same-target symlink
	// cannot turn a successful read into permission to follow symlinks.
	after, err := root.Lstat(leaf)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(stat, after) {
		return nil, fmt.Errorf("skills: resource changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("skills: read resource failed")
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("skills: file exceeds %d bytes", limit)
	}
	return raw, nil
}
func validResourcePath(name string) bool {
	if name == "" || !filepath.IsLocal(name) || strings.ContainsRune(name, '\\') {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// Resource reads one file beneath the named skill, without granting workspace
// access to the skill directory. Errors intentionally omit server paths.
func (r *Registry) Resource(name, resource string) (string, error) {
	s, ok := r.Get(name)
	if !ok {
		return "", fmt.Errorf("skills: unknown skill")
	}
	raw, err := readSkillFile(s.Dir, resource, MaxResourceBytes)
	return string(raw), err
}

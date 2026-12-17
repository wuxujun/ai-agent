// Package skills implements a lightweight "Agent Skills" capability layer for
// the planner. A skill is a directory containing a SKILL.md file whose YAML
// frontmatter declares the skill's name and description; the Markdown body
// holds the full, on-demand instructions.
//
// Progressive disclosure: only the frontmatter (name + description) is loaded
// into memory at startup and injected into the planner prompt. The full body is
// read on demand when the planner invokes the use_skill tool. This keeps the
// per-turn prompt small no matter how many skills are installed, mirroring the
// design of Claude Agent Skills.
//
// The Registry mirrors the style of tools.Registry (sorted, thread-safe,
// deterministic ordering) so the generated prompt stays stable across runs.
package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wuxujun/ai-agent/internal/logger"
)

// Skill holds the metadata parsed from a SKILL.md frontmatter. The body is NOT
// retained in memory; it is read on demand via Registry.Body.
type Skill struct {
	Name         string   // frontmatter "name"; the unique key and use_skill argument
	Description  string   // frontmatter "description"; one-line summary injected into the prompt
	AllowedTools []string // optional frontmatter "allowed-tools"; tool allowlist (enforced by the single-agent planner)
	Dir          string   // absolute path to the skill directory
	bodyPath     string   // absolute path to SKILL.md (body read lazily)
}

var skillLog = logger.Component("skills")
var skillNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

const MaxBodyBytes = 32 * 1024
const MaxFileBytes = 256 * 1024
const MaxResourceBytes = 64 * 1024

// Registry is a thread-safe collection of skills discovered under a root.
type Registry struct {
	root  string
	mu    sync.RWMutex
	items map[string]Skill
}

// NewRegistry creates an empty registry rooted at the given directory. Call
// Load to scan the directory.
func NewRegistry(root string) *Registry {
	return &Registry{
		root:  root,
		items: make(map[string]Skill),
	}
}

// Load scans root/*/SKILL.md, parsing each frontmatter into a Skill. A missing
// root directory is not an error (skills are optional); it yields an empty
// registry. Individual malformed skills are skipped, not fatal, so one bad
// skill cannot disable the whole layer.
func (r *Registry) Load() error {
	entries, err := os.ReadDir(r.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // skills are optional
		}
		return fmt.Errorf("skills: read root %q: %w", r.root, err)
	}

	loaded := make(map[string]Skill)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(r.root, e.Name())
		mdPath := filepath.Join(dir, "SKILL.md")
		raw, err := readSkillFile(dir, "SKILL.md", MaxFileBytes)
		if err != nil {
			continue // no SKILL.md in this dir; skip silently
		}
		meta, ok := parseFrontmatter(string(raw))
		if !ok || !skillNamePattern.MatchString(meta.Name) {
			continue // malformed or nameless; skip
		}
		if _, exists := loaded[meta.Name]; exists {
			skillLog.Warn("duplicate skill skipped", "skill", meta.Name, "directory", e.Name())
			continue
		}
		if utf8.RuneCountInString(meta.Description) > 1024 {
			meta.Description = string([]rune(meta.Description)[:1024])
			skillLog.Warn("skill description truncated", "skill", meta.Name, "limit_characters", 1024)
		}
		loaded[meta.Name] = Skill{
			Name:         meta.Name,
			Description:  meta.Description,
			AllowedTools: meta.AllowedTools,
			Dir:          dir,
			bodyPath:     mdPath,
		}
	}

	r.mu.Lock()
	r.items = loaded
	r.mu.Unlock()
	return nil
}

// List returns all skills ordered by name. Deterministic ordering keeps the
// generated prompt section stable across runs (same rationale as
// tools.Registry.List).
func (r *Registry) List() []Skill {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Skill, 0, len(r.items))
	for _, s := range r.items {
		s.AllowedTools = slices.Clone(s.AllowedTools)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get returns the skill with the given name.
func (r *Registry) Get(name string) (Skill, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.items[name]
	s.AllowedTools = slices.Clone(s.AllowedTools)
	return s, ok
}

// Body reads the SKILL.md body (everything after the frontmatter) on demand and
// returns it together with the list of sibling resource files (paths relative
// to the skill directory, excluding SKILL.md itself). This is the
// progressive-disclosure step: full instructions are only paid for when the
// planner actually loads the skill.
func (r *Registry) Body(name string) (body string, resources []string, err error) {
	_, body, resources, err = r.LoadSkill(name)
	return body, resources, err
}

// LoadSkill reads SKILL.md from disk once and returns the up-to-date Skill
// metadata (including AllowedTools from the same frontmatter), the Markdown
// body, and bundled resource paths. It also refreshes the registry entry so
// subsequent Get/List calls stay consistent with the loaded body.
func (r *Registry) LoadSkill(name string) (skill Skill, body string, resources []string, err error) {
	s, ok := r.Get(name)
	if !ok {
		return Skill{}, "", nil, fmt.Errorf("skills: unknown skill %q", name)
	}

	raw, err := readSkillFile(s.Dir, "SKILL.md", MaxFileBytes)
	if err != nil {
		return Skill{}, "", nil, fmt.Errorf("skills: read body for %q: %w", name, err)
	}
	meta, ok := parseFrontmatter(string(raw))
	if !ok || meta.Name != name {
		return Skill{}, "", nil, fmt.Errorf("skills: invalid frontmatter")
	}
	body = stripFrontmatter(string(raw))
	if len(body) > MaxBodyBytes {
		return Skill{}, "", nil, fmt.Errorf("skills: body exceeds %d bytes", MaxBodyBytes)
	}
	if utf8.RuneCountInString(meta.Description) > 1024 {
		meta.Description = string([]rune(meta.Description)[:1024])
	}
	fresh := Skill{
		Name:         meta.Name,
		Description:  meta.Description,
		AllowedTools: slices.Clone(meta.AllowedTools),
		Dir:          s.Dir,
		bodyPath:     s.bodyPath,
	}
	// WalkDir does not follow symlinks. Prune hidden and deep directories.
	err = filepath.WalkDir(s.Dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == s.Dir {
			return nil
		}
		rel, err := filepath.Rel(s.Dir, path)
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") || strings.Count(filepath.ToSlash(rel), "/") > 2 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || path == s.bodyPath {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		resources = append(resources, filepath.ToSlash(rel))
		if len(resources) == 50 {
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return Skill{}, "", nil, fmt.Errorf("skills: enumerate resources failed")
	}
	sort.Strings(resources)

	r.mu.Lock()
	if _, exists := r.items[name]; exists {
		stored := fresh
		stored.AllowedTools = slices.Clone(fresh.AllowedTools)
		r.items[name] = stored
	}
	r.mu.Unlock()

	return fresh, body, resources, nil
}

// PromptSection renders the installed skills as a prompt fragment for the
// planner. Returns an empty string when no skills are installed so callers can
// append unconditionally. Shared by the single-agent planner and the
// multiagent PlannerAgent to keep both prompt paths in sync.
func PromptSection(r *Registry) string {
	if r == nil {
		return ""
	}
	list := r.List()
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nAvailable skills (call use_skill{name} to load full instructions before a specialized task):\n")
	for i, s := range list {
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, s.Name, s.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}

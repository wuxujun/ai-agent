package skills

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFrontmatterBlockDescriptionsAndBOM(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		ok                bool
	}{
		{"folded", "---\nname: demo\ndescription: >\n  first line\n  second line\nallowed-tools: read_file\n---\nBODY", "first line second line", true},
		{"literal", "---\nname: demo\ndescription: |\n  first line\n  second line\n---\nBODY", "first line\nsecond line", true},
		{"bom", "\ufeff---\nname: demo\ndescription: useful\n---\nBODY", "useful", true},
		{"question", "?---\nname: demo\ndescription: useful\n---\nBODY", "", false},
		{"malformed delimiter", "---oops\nname: demo\n---\nBODY", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fm, ok := parseFrontmatter(tc.input)
			if ok != tc.ok || ok && fm.Description != tc.want {
				t.Fatalf("got %+v, %v", fm, ok)
			}
			if ok && stripFrontmatter(tc.input) != "BODY" {
				t.Fatal("body changed")
			}
		})
	}
}

func TestRegistryRealSkills(t *testing.T) {
	r := NewRegistry("../../skills")
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"code-review", "local-rag-file-search"} {
		s, ok := r.Get(name)
		if !ok || strings.TrimSpace(s.Description) == "" || s.Description == ">" {
			t.Fatalf("bad metadata: %+v", s)
		}
		raw, err := os.ReadFile(filepath.Join("../../skills", name, "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		body, _, err := r.Body(name)
		if err != nil || body != stripFrontmatter(string(raw)) {
			t.Fatalf("body incomplete: %v", err)
		}
	}
}

func TestRegistryDescriptionLimit(t *testing.T) {
	var logs bytes.Buffer
	previous := skillLog
	skillLog = slog.New(slog.NewTextHandler(&logs, nil))
	t.Cleanup(func() { skillLog = previous })
	root := t.TempDir()
	writeSkill(t, root, "demo", "---\nname: demo\ndescription: "+strings.Repeat("汉", 1100)+"\n---\nbody")
	r := NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	s, _ := r.Get("demo")
	if !utf8.ValidString(s.Description) || utf8.RuneCountInString(s.Description) != 1024 {
		t.Fatal("description not bounded by characters")
	}
	if !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "description truncated") {
		t.Fatal("missing truncation warning")
	}
}

func TestRegistryRejectsInvalidNamesAndKeepsFirstDuplicate(t *testing.T) {
	var logs bytes.Buffer
	previous := skillLog
	skillLog = slog.New(slog.NewTextHandler(&logs, nil))
	t.Cleanup(func() { skillLog = previous })
	root := t.TempDir()
	for i, name := range []string{"Upper", "../escape", "-bad", "a_b", strings.Repeat("a", 65)} {
		writeSkill(t, root, fmt.Sprint("invalid", i), "---\nname: "+name+"\n---\nbody")
	}
	writeSkill(t, root, "a-first", "---\nname: demo\ndescription: first\n---\nbody")
	writeSkill(t, root, "z-last", "---\nname: demo\ndescription: last\n---\nbody")
	r := NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if len(r.List()) != 1 {
		t.Fatalf("invalid names accepted: %+v", r.List())
	}
	s, _ := r.Get("demo")
	if s.Description != "first" {
		t.Fatal("duplicate replaced first")
	}
	if !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "duplicate skill skipped") {
		t.Fatal("missing duplicate warning")
	}
}

func TestRegistryRejectsUnsafeSkillFiles(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "valid", "---\nname: valid\n---\nbody")
	if err := os.Mkdir(filepath.Join(root, "linked"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "valid", "SKILL.md"), filepath.Join(root, "linked", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, root, "large", "---\nname: large\n---\n"+strings.Repeat("x", 256*1024))
	if err := os.MkdirAll(filepath.Join(root, "directory", "SKILL.md"), 0755); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if len(r.List()) != 1 {
		t.Fatalf("unsafe skills loaded: %+v", r.List())
	}
	if skill, ok := r.Get("valid"); !ok || filepath.Base(skill.Dir) != "valid" {
		t.Fatal("symlink SKILL.md was registered")
	}
	// A lazily read file must be rechecked after loading.
	p := filepath.Join(root, "valid", "SKILL.md")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "large", "SKILL.md"), p); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Body("valid"); err == nil {
		t.Fatal("body followed replacement symlink")
	}
}

func TestRegistryBodyLimit(t *testing.T) {
	for _, n := range []int{32 * 1024, 32*1024 + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			root := t.TempDir()
			writeSkill(t, root, "demo", "---\nname: demo\n---\n"+strings.Repeat("x", n))
			r := NewRegistry(root)
			if err := r.Load(); err != nil {
				t.Fatal(err)
			}
			body, _, err := r.Body("demo")
			if n > 32*1024 {
				if err == nil {
					t.Fatal("oversized body accepted")
				}
			} else if err != nil || len(body) != n {
				t.Fatalf("body lost: %v", err)
			}
		})
	}
}

func TestRegistryResourceEnumerationBounds(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "demo", "---\nname: demo\n---\nbody")
	dir := filepath.Join(root, "demo")
	for _, name := range []string{"visible.txt", ".hidden", ".private/secret", "one/two/ok", "one/two/three/deep"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("visible.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	_, res, err := r.Body("demo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res, ",") != "one/two/ok,visible.txt" {
		t.Fatalf("unsafe enumeration: %v", res)
	}
	for i := 0; i < 60; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("r%02d", i)), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	_, res, err = r.Body("demo")
	if err != nil || len(res) != 50 {
		t.Fatalf("resource count=%d err=%v", len(res), err)
	}
}

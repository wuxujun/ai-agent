package tools

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteFileRootRejectsSwappedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink privilege dependent")
	}
	workspace, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(filepath.Join(workspace, "sub"), filepath.Join(workspace, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := writeFileInRoot(root, "sub/target.txt", "changed"); err == nil {
		t.Fatal("followed swapped parent")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "original" {
		t.Fatalf("outside changed: %q %v", data, err)
	}
}

func TestWriteFileCreatesParentsAndTruncatesRegularFile(t *testing.T) {
	workspace := t.TempDir()
	for _, content := range []string{"long original content", "short"} {
		if err := WriteFile(workspace, "nested/sub/file.txt", content); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(workspace, "nested/sub/file.txt"))
		if err != nil || string(data) != content {
			t.Fatalf("data=%q err=%v", data, err)
		}
	}
}

func TestWriteFileFailurePreservesOriginal(t *testing.T) {
	workspace := t.TempDir()
	target := filepath.Join(workspace, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0750); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	failure := errors.New("simulated write failure")
	reader := io.MultiReader(strings.NewReader("partial"), failingWriteContent{failure})
	if err := writeFileInRootFromReader(t.Context(), root, "target.txt", reader); !errors.Is(err, failure) {
		t.Fatalf("err=%v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "original" {
		t.Fatalf("data=%q err=%v", data, err)
	}
	entries, err := os.ReadDir(workspace)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary file leaked: %v %v", entries, err)
	}
}

type failingWriteContent struct{ err error }

func (r failingWriteContent) Read([]byte) (int, error) { return 0, r.err }

func TestWriteFilePreservesPermissions(t *testing.T) {
	workspace := t.TempDir()
	target := filepath.Join(workspace, "target.txt")
	if err := WriteFile(workspace, "target.txt", "new"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0644 {
		t.Fatalf("new mode=%o", info.Mode().Perm())
	}
	if err := os.Chmod(target, 0750); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(workspace, "target.txt", "replacement"); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0750 {
		t.Fatalf("existing mode=%o", info.Mode().Perm())
	}
}

package store

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/wuxujun/ai-agent/internal/policy"
)

func TestSQLiteDataDirectoryMatchesDriver(t *testing.T) {
	root := t.TempDir()
	canonical, err := policy.CanonicalPath(root)
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(root, "a b.db")
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(filename)}).String()
	for _, dsn := range []string{filename, filename + "?_pragma=busy_timeout(100)", uri, uri + "?cache=shared", "file:" + filepath.ToSlash(filename)} {
		t.Run(dsn, func(t *testing.T) {
			got, err := SQLiteDataDirectory("sqlite", dsn)
			if err != nil || got != canonical {
				t.Fatalf("directory=%q err=%v want=%q", got, err, canonical)
			}
			db, err := sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var seq int
			var name, path string
			if err := db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
				t.Fatal(err)
			}
			real, err := policy.CanonicalPath(path)
			if err != nil || filepath.Dir(real) != got {
				t.Fatalf("driver path=%q directory=%q err=%v", path, got, err)
			}
		})
	}
	for _, dsn := range []string{":memory:", ":memory:?cache=shared", "file::memory:?cache=shared", "file:memdb?mode=memory&cache=shared"} {
		got, err := SQLiteDataDirectory("sqlite", dsn)
		if err != nil || got != "" {
			t.Fatalf("memory dsn=%q directory=%q err=%v", dsn, got, err)
		}
	}
	for _, kind := range []string{"memory", "postgres", "redis"} {
		got, err := SQLiteDataDirectory(kind, "not a local filename")
		if err != nil || got != "" {
			t.Fatalf("kind=%q directory=%q err=%v", kind, got, err)
		}
	}
	for _, kind := range []string{"sqlite", "", "unknown"} {
		for _, dsn := range []string{"", "data/agent.db", "./data/agent.db", "file:data/agent.db?cache=shared"} {
			got, err := SQLiteDataDirectory(kind, dsn)
			cwd, _ := os.Getwd()
			want, _ := policy.CanonicalPath(filepath.Join(cwd, "data"))
			if err != nil || got != want {
				t.Fatalf("kind=%q dsn=%q got=%q err=%v want=%q", kind, dsn, got, err, want)
			}
		}
	}
}

func TestSQLiteDataDirectoryResolvesDatabaseSymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "private", "real.db")
	if err := os.Mkdir(filepath.Dir(real), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias.db")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	want, _ := policy.CanonicalPath(filepath.Dir(real))
	got, err := SQLiteDataDirectory("sqlite", "file:"+alias+"?cache=shared")
	if err != nil || got != want {
		t.Fatalf("got=%q err=%v want=%q", got, err, want)
	}
}

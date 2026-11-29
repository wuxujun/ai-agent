package tools

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
)

func TestSQLQueryReplaceFunction(t *testing.T) {
	w := patchWorkspace(t)
	sqlSecurityFixture(t, filepath.Join(w, "probe.db"), 7)
	result, err := (&SQLQueryTool{}).Execute(context.Background(), w, map[string]any{"path": "probe.db", "query": "SELECT replace('ab','a','x') AS value"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(result.Evidence[0].Lines, "\n"); got != "value\nxb" {
		t.Fatalf("result = %q", got)
	}
}

func TestSQLQueryIndependentTimeout(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Tool.SQLQuery.TimeoutSeconds = 1 }))
	w := patchWorkspace(t)
	sqlSecurityFixture(t, filepath.Join(w, "probe.db"), 7)
	start := time.Now()
	_, err := (&SQLQueryTool{}).Execute(context.Background(), w, map[string]any{"path": "probe.db", "query": "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c) SELECT sum(n) FROM c"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
}

func TestSQLQueryMemoryLimit(t *testing.T) {
	w := patchWorkspace(t)
	sqlSecurityFixture(t, filepath.Join(w, "probe.db"), 7)
	for _, query := range []string{"SELECT length(zeroblob(500000000))", "SELECT length(randomblob(500000000))", "SELECT length(CAST(zeroblob(40000000) AS TEXT) || CAST(zeroblob(40000000) AS TEXT))"} {
		if _, err := (&SQLQueryTool{}).Execute(context.Background(), w, map[string]any{"path": "probe.db", "query": query}); err == nil {
			t.Errorf("oversized allocation accepted: %s", query)
		} else if strings.Contains(query, "||") && !strings.Contains(err.Error(), "out of memory") {
			t.Errorf("heap cap did not stop combined allocations: %v", err)
		}
	}
}

func TestSQLQueryPinnedFileSurvivesPathReplacement(t *testing.T) {
	w := patchWorkspace(t)
	path := filepath.Join(w, "probe.db")
	fixture := sqlSecurityFixture(t, path, 7)
	if err := fixture.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openReadOnlySQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := os.Rename(path, filepath.Join(w, "original.db")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.db")
	sqlSecurityFixture(t, outside, 99)
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT n FROM items").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 7 {
		t.Fatalf("opened replaced path: %d", n)
	}
}

func TestSQLQueryConnectionPragmas(t *testing.T) {
	w := patchWorkspace(t)
	path := filepath.Join(w, "probe.db")
	sqlSecurityFixture(t, path, 7)
	db, err := openReadOnlySQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for name, expected := range map[string]int{"query_only": 1, "trusted_schema": 0, "hard_heap_limit": 64 << 20, "mmap_size": 0} {
			var got int
			err := conn.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&got)
			// The fs.FS VFS has no xFetch/xUnfetch methods and cannot mmap;
			// SQLite returns no row for mmap_size on this VFS.
			if name == "mmap_size" && errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got != expected {
				t.Errorf("%s = %d, want %d", name, got, expected)
			}
		}
	}
}

func TestSQLQueryRejectsWAL(t *testing.T) {
	w := patchWorkspace(t)
	path := filepath.Join(w, "probe.db")
	fixture := sqlSecurityFixture(t, path, 7)
	if _, err := fixture.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if _, err := openReadOnlySQLite(path); err == nil {
		t.Fatal("unsupported WAL database accepted")
	}
}

func TestSQLQueryUsesShorterToolTimeout(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.Tool.SQLQuery.TimeoutSeconds = 10; c.Tool.TimeoutSeconds = 1 }))
	w := patchWorkspace(t)
	sqlSecurityFixture(t, filepath.Join(w, "probe.db"), 7)
	start := time.Now()
	_, err := (&SQLQueryTool{}).Execute(context.Background(), w, map[string]any{"path": "probe.db", "query": "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c) SELECT sum(n) FROM c"})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("tool timeout not honored: %v", err)
	}
}

func TestSQLQueryRejectsExtensionsAndWrites(t *testing.T) {
	w := patchWorkspace(t)
	sqlSecurityFixture(t, filepath.Join(w, "probe.db"), 7)
	for _, query := range []string{"SELECT load_extension('x')", "INSERT INTO items VALUES(8)", "WITH c AS (SELECT 8) INSERT INTO items SELECT * FROM c", "REPLACE INTO items VALUES(8)"} {
		if _, err := (&SQLQueryTool{}).Execute(context.Background(), w, map[string]any{"path": "probe.db", "query": query}); err == nil {
			t.Errorf("unsafe query accepted: %s", query)
		}
	}
}

func TestSQLQueryNoRetries(t *testing.T) {
	if got := (&SQLQueryTool{}).RetryPolicy(); got != (RetryPolicy{}) {
		t.Fatalf("retry policy = %+v", got)
	}
}

func TestSQLQueryOpenRejectsSymlink(t *testing.T) {
	w := patchWorkspace(t)
	outside := filepath.Join(t.TempDir(), "outside.db")
	sqlSecurityFixture(t, outside, 99)
	link := filepath.Join(w, "link.db")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	db, err := openReadOnlySQLite(link)
	if err != nil {
		return
	}
	defer db.Close()
	if err := db.Ping(); err == nil {
		t.Fatal("SQLite followed an outside symlink")
	}
}

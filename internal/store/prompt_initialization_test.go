package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestTenantPromptInitializationLease(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		st := NewMemoryStore()
		t.Cleanup(func() { _ = st.Close() })
		testPromptInitializationLease(t, st, st)
	})
	t.Run("sqlite separate connections", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "agent.db")
		open := func() *SQLiteStore {
			st, err := NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		}
		testPromptInitializationLease(t, open(), open())
	})
}

func testPromptInitializationLease(t *testing.T, first, second PromptInitializationStore) {
	t.Helper()
	ctx := t.Context()
	const scope = "tenant-project"
	const ttl = 30 * time.Second
	record := PromptInitialization{InitializedAt: time.Now().UTC(), Existing: 1}

	if acquired, err := first.AcquirePromptInitLease(ctx, scope, "first", ttl); err != nil || !acquired {
		t.Fatalf("first owner acquire: %v, %v", acquired, err)
	}
	if acquired, err := second.AcquirePromptInitLease(ctx, scope, "second", ttl); err != nil || acquired {
		t.Fatalf("second owner acquire during first lease: %v, %v", acquired, err)
	}
	if err := second.SavePromptInitialization(ctx, scope, "second", record); !errors.Is(err, ErrPromptInitLeaseLost) {
		t.Fatalf("save by non-owner: %v", err)
	}
	if err := first.SavePromptInitialization(ctx, scope, "first", record); err != nil {
		t.Fatal(err)
	}
	if err := first.ReleasePromptInitLease(ctx, scope, "first"); err != nil {
		t.Fatal(err)
	}
	if acquired, err := second.AcquirePromptInitLease(ctx, scope, "second", ttl); err != nil || !acquired {
		t.Fatalf("second owner acquire after release: %v, %v", acquired, err)
	}
	if err := first.ReleasePromptInitLease(ctx, scope, "first"); err != nil {
		t.Fatal(err)
	}
	if err := first.SavePromptInitialization(ctx, scope, "first", PromptInitialization{}); !errors.Is(err, ErrPromptInitLeaseLost) {
		t.Fatalf("stale owner save: %v", err)
	}
	record.Existing = 2
	if err := second.SavePromptInitialization(ctx, scope, "second", record); err != nil {
		t.Fatal(err)
	}
	if err := second.ReleasePromptInitLease(ctx, scope, "second"); err != nil {
		t.Fatal(err)
	}
	if got, err := first.GetPromptInitialization(ctx, scope); err != nil || got.Existing != 2 || !got.InitializedAt.Equal(record.InitializedAt) {
		t.Fatalf("read from peer store: %+v, %v", got, err)
	}
	if got, err := second.GetPromptInitialization(ctx, "other-project"); err != nil || !got.InitializedAt.IsZero() {
		t.Fatalf("absent scope: %+v, %v", got, err)
	}
}

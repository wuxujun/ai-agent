package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/approvalcrypto"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

func newTestCodec(t *testing.T) *approvalcrypto.Codec {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	codec, err := approvalcrypto.NewFromBase64Keyring(base64.StdEncoding.EncodeToString(key), nil)
	if err != nil {
		t.Fatal(err)
	}
	return codec
}

func seedApproval(t *testing.T, st *store.SQLiteStore, id, tenant, taskID string, action, resolution []byte, createdAt time.Time) {
	t.Helper()
	if err := st.SaveFullTask(t.Context(), &types.Task{
		ID: taskID, TenantID: tenant, Status: types.StatusAwaitingApproval, MaxSteps: 5, ToolBudget: 5,
	}); err != nil {
		t.Fatal(err)
	}
	a := &types.DurableApproval{
		ID: id, TaskID: taskID, TenantID: tenant,
		Status: types.ApprovalPending, ActionPayload: action,
		Request: types.ApprovalRequest{ID: id, TaskID: taskID, Action: "write_file", RiskLevel: types.RiskLevelHigh},
	}
	if err := st.CreateApproval(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if len(resolution) > 0 {
		ok, err := st.TransitionApproval(t.Context(), id, tenant, 1, types.ApprovalPending, types.ApprovalApproved, resolution)
		if err != nil || !ok {
			t.Fatalf("TransitionApproval: %v, %v", ok, err)
		}
	}
	_ = createdAt
}

func TestApprovalMigrate_DryRunDoesNotModifyStore(t *testing.T) {
	codec := newTestCodec(t)
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "dryrun.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	legacyAction, err := codec.Encrypt([]byte(`{"action":"write_file"}`))
	if err != nil {
		t.Fatal(err)
	}
	legacyRes, err := codec.Encrypt([]byte(`{"approved":true}`))
	if err != nil {
		t.Fatal(err)
	}
	seedApproval(t, st, "app-1", "tenant-a", "task-1", legacyAction, legacyRes, time.Now())

	var errBuf bytes.Buffer
	stats, err := migrateApprovals(context.Background(), st, codec, migrateOptions{DryRun: true, BatchSize: 500}, &errBuf)
	if err != nil {
		t.Fatalf("migrateApprovals error = %v", err)
	}
	if stats.Processed != 2 || stats.Skipped != 0 || stats.Failed != 0 {
		t.Fatalf("stats = %+v, want processed=2 skipped=0 failed=0", stats)
	}

	got, err := st.GetApproval(t.Context(), "app-1", "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.ActionPayload, legacyAction) || !bytes.Equal(got.ResolutionPayload, legacyRes) {
		t.Fatal("dry-run modified stored payloads")
	}
}

func TestApprovalMigrate_MigratesLegacyAndSkipsV3(t *testing.T) {
	codec := newTestCodec(t)
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "migrate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	legacyAction, _ := codec.Encrypt([]byte(`{"action":"write_file"}`))
	legacyRes, _ := codec.Encrypt([]byte(`{"approved":true}`))
	v3Action, _ := codec.EncryptBound([]byte(`{"action":"read_file"}`), approvalcrypto.Binding{
		Purpose: approvalcrypto.PurposeApprovalAction, TenantID: "tenant-a", TaskID: "task-2", ApprovalID: "app-2",
	})

	seedApproval(t, st, "app-1", "tenant-a", "task-1", legacyAction, legacyRes, time.Now())
	seedApproval(t, st, "app-2", "tenant-a", "task-2", v3Action, nil, time.Now())
	seedApproval(t, st, "app-3", "tenant-b", "task-3", legacyAction, nil, time.Now())

	// Migrate tenant-a only with batch-size=1
	var errBuf bytes.Buffer
	stats, err := migrateApprovals(context.Background(), st, codec, migrateOptions{TenantID: "tenant-a", BatchSize: 1}, &errBuf)
	if err != nil {
		t.Fatalf("migrateApprovals error = %v", err)
	}
	if stats.Processed != 2 || stats.Skipped != 1 || stats.Failed != 0 {
		t.Fatalf("stats = %+v, want processed=2 skipped=1 failed=0", stats)
	}

	// Verify app-1 is now v3 and decryptable with allowLegacy=false
	got1, err := st.GetApproval(t.Context(), "app-1", "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if got1.ActionPayload[0] != 3 || got1.ResolutionPayload[0] != 3 {
		t.Fatalf("expected v3 payloads, got %d, %d", got1.ActionPayload[0], got1.ResolutionPayload[0])
	}
	if _, err := codec.DecryptBound(got1.ActionPayload, approvalcrypto.Binding{
		Purpose: approvalcrypto.PurposeApprovalAction, TenantID: "tenant-a", TaskID: "task-1", ApprovalID: "app-1",
	}, false); err != nil {
		t.Fatalf("migrated ActionPayload failed v3 DecryptBound: %v", err)
	}

	// Verify tenant-b was untouched
	got3, err := st.GetApproval(t.Context(), "app-3", "tenant-b")
	if err != nil {
		t.Fatal(err)
	}
	if got3.ActionPayload[0] != 2 {
		t.Fatalf("tenant-b should remain v2, got %d", got3.ActionPayload[0])
	}
}

func TestApprovalMigrate_ExitCodes(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"--batch-size", "0"}, &out, &errOut); code != 2 {
		t.Fatalf("invalid batch-size exit code = %d, want 2", code)
	}
	if code := run([]string{"--unknown-flag"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown flag exit code = %d, want 2", code)
	}
	if code := run([]string{"extra-arg"}, &out, &errOut); code != 2 {
		t.Fatalf("positional arg exit code = %d, want 2", code)
	}

	// Corrupted legacy payload causes failure exit code 1
	codec := newTestCodec(t)
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "fail.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	badLegacy := []byte{2, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3}
	seedApproval(t, st, "app-bad", "tenant-a", "task-bad", badLegacy, nil, time.Now())

	errOut.Reset()
	stats, err := migrateApprovals(context.Background(), st, codec, migrateOptions{BatchSize: 500}, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Failed != 1 || !strings.Contains(errOut.String(), "app-bad") {
		t.Fatalf("expected 1 failure for app-bad, got stats=%+v errOut=%q", stats, errOut.String())
	}
}

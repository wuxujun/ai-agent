package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/wuxujun/ai-agent/internal/approvalcrypto"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

type migrateOptions struct {
	DryRun    bool
	TenantID  string
	BatchSize int
}

type migrateStats struct {
	Processed int
	Skipped   int
	Failed    int
}

type migrateStore interface {
	store.ApprovalMigrationStore
	store.ApprovalPayloadCASStore
}

func isLegacyPayload(payload []byte) bool {
	return len(payload) > 0 && (payload[0] == 1 || payload[0] == 2)
}

func parseArgs(args []string, errOut io.Writer) (migrateOptions, error) {
	fs := flag.NewFlagSet("approval-migrate", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var opts migrateOptions
	fs.BoolVar(&opts.DryRun, "dry-run", false, "scan and validate legacy payloads without writing back")
	fs.StringVar(&opts.TenantID, "tenant", "", "limit migration to a single tenant ID")
	fs.IntVar(&opts.BatchSize, "batch-size", 500, "number of approval records to scan per batch")
	if err := fs.Parse(args); err != nil {
		return migrateOptions{}, err
	}
	if fs.NArg() > 0 {
		return migrateOptions{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.BatchSize <= 0 {
		return migrateOptions{}, errors.New("--batch-size must be greater than 0")
	}
	opts.TenantID = strings.TrimSpace(opts.TenantID)
	return opts, nil
}

func migrateApprovals(ctx context.Context, st migrateStore, codec *approvalcrypto.Codec, opts migrateOptions, errOut io.Writer) (migrateStats, error) {
	if st == nil {
		return migrateStats{}, errors.New("approval store does not support migration")
	}
	if codec == nil {
		return migrateStats{}, errors.New("approval encryption codec is required")
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}

	var stats migrateStats
	var afterCreatedAt time.Time
	var afterID string

	for {
		records, err := st.ListApprovalsForMigration(ctx, opts.TenantID, afterCreatedAt, afterID, opts.BatchSize)
		if err != nil {
			return stats, err
		}
		if len(records) == 0 {
			break
		}
		for _, record := range records {
			migratePayloadField(ctx, st, codec, record, store.ApprovalPayloadAction, approvalcrypto.PurposeApprovalAction, record.ActionPayload, opts.DryRun, &stats, errOut)
			migratePayloadField(ctx, st, codec, record, store.ApprovalPayloadResolution, approvalcrypto.PurposeApprovalResolution, record.ResolutionPayload, opts.DryRun, &stats, errOut)
		}
		last := records[len(records)-1]
		afterCreatedAt = last.CreatedAt
		afterID = last.ID
		if len(records) < opts.BatchSize {
			break
		}
	}
	return stats, nil
}

func migratePayloadField(
	ctx context.Context,
	st migrateStore,
	codec *approvalcrypto.Codec,
	record *types.DurableApproval,
	field store.ApprovalPayloadField,
	purpose string,
	payload []byte,
	dryRun bool,
	stats *migrateStats,
	errOut io.Writer,
) {
	if len(payload) == 0 {
		return
	}
	if !isLegacyPayload(payload) {
		stats.Skipped++
		return
	}
	binding := approvalcrypto.Binding{
		Purpose:    purpose,
		TenantID:   record.TenantID,
		TaskID:     record.TaskID,
		ApprovalID: record.ID,
	}
	res, err := codec.DecryptBound(payload, binding, true)
	if err != nil {
		stats.Failed++
		fmt.Fprintf(errOut, "decrypt %s payload failed (approval=%s task=%s tenant=%s): %v\n",
			field, record.ID, record.TaskID, record.TenantID, err)
		return
	}
	if dryRun {
		stats.Processed++
		return
	}
	reencrypted, err := codec.EncryptBound(res.Plaintext, binding)
	if err != nil {
		stats.Failed++
		fmt.Fprintf(errOut, "encrypt %s payload failed (approval=%s task=%s tenant=%s): %v\n",
			field, record.ID, record.TaskID, record.TenantID, err)
		return
	}
	updated, err := st.CompareAndSwapApprovalPayload(ctx, record.ID, record.TenantID, field, payload, reencrypted)
	if err != nil {
		stats.Failed++
		fmt.Fprintf(errOut, "cas %s payload failed (approval=%s task=%s tenant=%s): %v\n",
			field, record.ID, record.TaskID, record.TenantID, err)
		return
	}
	if updated {
		stats.Processed++
	} else {
		stats.Skipped++
	}
}

func run(args []string, out, errOut io.Writer) int {
	opts, err := parseArgs(args, errOut)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(errOut, "invalid arguments: %v\n", err)
		}
		return 2
	}

	encodedKey := strings.TrimSpace(os.Getenv("AI_AGENT_APPROVAL_ENCRYPTION_KEY"))
	if encodedKey == "" {
		fmt.Fprintln(errOut, "AI_AGENT_APPROVAL_ENCRYPTION_KEY is required")
		return 1
	}
	var previousKeys []string
	if encodedPrevious := strings.TrimSpace(os.Getenv("AI_AGENT_APPROVAL_ENCRYPTION_PREVIOUS_KEYS")); encodedPrevious != "" {
		previousKeys = strings.Split(encodedPrevious, ",")
	}
	codec, err := approvalcrypto.NewFromBase64Keyring(encodedKey, previousKeys)
	if err != nil {
		fmt.Fprintf(errOut, "configure approval codec: %v\n", err)
		return 1
	}

	cfg := config.Get()
	st, err := store.Open(cfg.Store.Type, cfg.Store.DSN)
	if err != nil {
		fmt.Fprintf(errOut, "open store: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	migStore, ok := st.(migrateStore)
	if !ok {
		fmt.Fprintf(errOut, "store type %q does not support approval payload migration\n", cfg.Store.Type)
		return 1
	}

	stats, err := migrateApprovals(context.Background(), migStore, codec, opts, errOut)
	if err != nil {
		fmt.Fprintf(errOut, "migration scan failed: %v\n", err)
		stats.Failed++
	}
	fmt.Fprintf(out, "processed=%d skipped=%d failed=%d dry_run=%t\n",
		stats.Processed, stats.Skipped, stats.Failed, opts.DryRun)
	if stats.Failed > 0 {
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

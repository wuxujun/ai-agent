// memory-reindex rebuilds the Meilisearch memory indexes from PostgreSQL.
//
// Usage:
//
//	memory-reindex [--index all|default|session] [--reembed] [--page-size N] [--dry-run]
//	memory-reindex check
//
// The rebuild writes staging indexes and swaps them in, so search stays
// available. --reembed recomputes every vector with the current embedding
// configuration (for example after switching to Ollama bge-m3) and writes it
// back to PostgreSQL before indexing. "check" compares document counts.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/meili"
	"github.com/wuxujun/ai-agent/internal/memory"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	index    string
	reembed  bool
	pageSize int
	dryRun   bool
	check    bool
}

func parse(args []string, stderr io.Writer) (options, error) {
	opts := options{index: "all", pageSize: 200}
	if len(args) > 0 && args[0] == "check" {
		opts.check = true
		args = args[1:]
	}
	fs := flag.NewFlagSet("memory-reindex", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.index, "index", opts.index, "indexes to rebuild: all, default, session")
	fs.BoolVar(&opts.reembed, "reembed", false, "recompute vectors with the current embedding config and write them to PostgreSQL")
	fs.IntVar(&opts.pageSize, "page-size", opts.pageSize, "memories per page (1-1000)")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "count only; change nothing")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if opts.index != "all" && opts.index != "default" && opts.index != "session" {
		return opts, fmt.Errorf("--index must be all, default or session")
	}
	return opts, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parse(args, stderr)
	if err != nil {
		return 2
	}
	_ = godotenv.Load()
	cfg := config.Get()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(stderr, "invalid configuration:", err)
		return 2
	}
	ms := cfg.Store.Meilisearch
	if !strings.EqualFold(cfg.Store.Type, "postgres") || strings.TrimSpace(ms.URL) == "" || ms.Dimensions <= 0 {
		fmt.Fprintln(stderr, "memory-reindex requires store.type postgres and store.meilisearch.url / dimensions")
		return 2
	}
	st, err := store.NewPostgresStore(cfg.Store.DSN)
	if err != nil {
		fmt.Fprintln(stderr, "open postgres:", err)
		return 1
	}
	defer st.Close()
	apiKey := ""
	if ms.APIKeyEnv != "" {
		apiKey = os.Getenv(ms.APIKeyEnv)
	}
	timeout := time.Duration(ms.RequestTimeoutSeconds) * time.Second
	if timeout < 30*time.Second {
		timeout = 30 * time.Second // bulk writes are larger than search requests
	}
	index, err := meili.New(meili.Config{
		URL: ms.URL, APIKey: apiKey, DefaultIndex: ms.DefaultIndex, SessionIndex: ms.SessionIndex,
		Embedder: ms.Embedder, Dimensions: ms.Dimensions, SemanticRatio: ms.SemanticRatio,
		Timeout: timeout, MaxTextBytes: ms.MaxTextBytes, AllowPrivateNetwork: ms.AllowPrivateNetwork,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if opts.check {
		return runCheck(ctx, st, index, stdout, stderr)
	}
	return runReindex(ctx, st, index, opts, stdout, stderr)
}

func runCheck(ctx context.Context, st *store.PostgresStore, index *meili.Index, stdout, stderr io.Writer) int {
	counts, err := st.CountMemoriesByTenant(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "count postgres memories:", err)
		return 1
	}
	var primary int64
	for _, n := range counts {
		primary += n
	}
	def, sess := index.IndexNames()
	dn, err1 := index.DocumentCount(ctx, def)
	sn, err2 := index.DocumentCount(ctx, sess)
	if err := errors.Join(err1, err2); err != nil {
		fmt.Fprintln(stderr, "read index stats:", err)
		return 1
	}
	fmt.Fprintf(stdout, "postgres=%d %s=%d %s=%d drift=%d\n", primary, def, dn, sess, sn, primary-dn-sn)
	if primary != dn+sn {
		return 3
	}
	return 0
}

func runReindex(ctx context.Context, st *store.PostgresStore, index *meili.Index, opts options, stdout, stderr io.Writer) int {
	dims := index.Dimensions()
	var total, reembedded, vectored, written int
	var rebuilder *meili.Rebuilder
	if !opts.dryRun {
		var err error
		rebuilder, err = index.NewRebuilder(ctx, opts.index, "")
		if err != nil {
			fmt.Fprintln(stderr, "prepare rebuild:", err)
			return 1
		}
	}
	started := time.Now()
	err := st.ScanMemories(ctx, opts.pageSize, func(page []*types.Memory) error {
		for _, mem := range page {
			total++
			if opts.reembed {
				vec, err := memory.GetEmbedding(ctx, memory.EmbeddingText(mem.Goal, mem.KeyFindings, mem.FinalAnswer))
				if err != nil {
					return fmt.Errorf("embed %s: %w", mem.ID, err)
				}
				if len(vec) != dims {
					// GetEmbedding silently falls back to a local vector when the
					// provider fails. Stop instead of writing mismatched vectors.
					return fmt.Errorf("embedding for %s has %d dimensions, want %d; check the embedding provider (Ollama running, model pulled, no proxy)", mem.ID, len(vec), dims)
				}
				mem.Embedding = vec
				if !opts.dryRun {
					if err := st.UpdateMemoryEmbedding(ctx, mem.ID, vec); err != nil {
						return err
					}
				}
				reembedded++
			}
			if len(mem.Embedding) == dims {
				vectored++
			}
		}
		if opts.dryRun {
			return nil
		}
		n, err := rebuilder.Add(ctx, page)
		written += n
		if err == nil {
			fmt.Fprintf(stdout, "\rprocessed=%d indexed=%d", total, written)
		}
		return err
	})
	fmt.Fprintln(stdout)
	if err != nil {
		if rebuilder != nil {
			abortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			rebuilder.Abort(abortCtx)
			cancel()
		}
		fmt.Fprintln(stderr, "rebuild failed (live indexes unchanged):", err)
		return 1
	}
	if !opts.dryRun {
		if err := rebuilder.Commit(ctx); err != nil {
			fmt.Fprintln(stderr, "commit rebuild:", err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "memories=%d with_%d_dim_vector=%d reembedded=%d indexed=%d dry_run=%t elapsed=%s\n",
		total, dims, vectored, reembedded, written, opts.dryRun, time.Since(started).Round(time.Second))
	return 0
}

package meili

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/wuxujun/ai-agent/internal/types"
)

// TaskInfo is the asynchronous task handle returned by write endpoints.
type TaskInfo struct {
	TaskUID int64 `json:"taskUid"`
}

// WaitTask polls a Meilisearch task until it finishes.
func (x *Index) WaitTask(ctx context.Context, uid int64) error {
	for {
		var task struct {
			Status string `json:"status"`
			Error  *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := x.do(ctx, http.MethodGet, fmt.Sprintf("/tasks/%d", uid), nil, &task); err != nil {
			return err
		}
		switch task.Status {
		case "succeeded":
			return nil
		case "failed", "canceled":
			if task.Error != nil {
				return fmt.Errorf("meilisearch task %d %s: %s %s", uid, task.Status, task.Error.Code, truncateBytes(task.Error.Message, 300))
			}
			return fmt.Errorf("meilisearch task %d %s", uid, task.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (x *Index) submit(ctx context.Context, method, path string, body any) (int64, error) {
	var info TaskInfo
	if err := x.do(ctx, method, path, body, &info); err != nil {
		return 0, err
	}
	return info.TaskUID, nil
}

// Rebuilder writes a fresh copy of both indexes and swaps them in atomically,
// so searches keep working during a rebuild.
type Rebuilder struct {
	x       *Index
	suffix  string
	targets map[string]string // live uid -> staging uid
	pending []int64
}

// NewRebuilder prepares staging indexes named "<live>_<suffix>". which is
// "all", "default" or "session".
func (x *Index) NewRebuilder(ctx context.Context, which, suffix string) (*Rebuilder, error) {
	if suffix == "" {
		suffix = time.Now().UTC().Format("20060102t150405")
	}
	targets := map[string]string{}
	switch which {
	case "", "all":
		targets[x.cfg.DefaultIndex] = x.cfg.DefaultIndex + "_" + suffix
		targets[x.cfg.SessionIndex] = x.cfg.SessionIndex + "_" + suffix
	case "default":
		targets[x.cfg.DefaultIndex] = x.cfg.DefaultIndex + "_" + suffix
	case "session":
		targets[x.cfg.SessionIndex] = x.cfg.SessionIndex + "_" + suffix
	default:
		return nil, fmt.Errorf("unknown index selector %q (all, default, session)", which)
	}
	vectors, err := x.vectorSupport(ctx)
	if err != nil {
		return nil, err
	}
	if !vectors {
		return nil, errors.New("meilisearch vector search is not enabled (enable the vectorStore experimental feature on 1.12, or upgrade to 1.13+)")
	}
	x.mu.Lock()
	x.vectors = true
	x.ready = true
	x.mu.Unlock()
	for live, staging := range targets {
		uid, err := x.submit(ctx, http.MethodPost, "/indexes", map[string]any{"uid": staging, "primaryKey": "id"})
		if err != nil {
			return nil, fmt.Errorf("create staging index %s: %w", staging, err)
		}
		if err := x.WaitTask(ctx, uid); err != nil {
			return nil, err
		}
		// Ensure the live index exists so the swap has two sides.
		if uid, err := x.submit(ctx, http.MethodPost, "/indexes", map[string]any{"uid": live, "primaryKey": "id"}); err == nil {
			if err := x.WaitTask(ctx, uid); err != nil && !strings.Contains(err.Error(), "index_already_exists") {
				return nil, err
			}
		}
		if err := x.applySettings(ctx, staging, true); err != nil {
			return nil, fmt.Errorf("configure staging index %s: %w", staging, err)
		}
	}
	return &Rebuilder{x: x, suffix: suffix, targets: targets}, nil
}

// Add queues one batch. Memories whose target index is not being rebuilt are
// skipped and reported as such.
func (r *Rebuilder) Add(ctx context.Context, mems []*types.Memory) (written int, err error) {
	batches := map[string][]any{}
	for _, mem := range mems {
		staging, ok := r.targets[r.x.IndexFor(mem.SessionID)]
		if !ok {
			continue
		}
		batches[staging] = append(batches[staging], r.x.document(mem))
	}
	for staging, docs := range batches {
		uid, err := r.x.submit(ctx, http.MethodPost, "/indexes/"+staging+"/documents?primaryKey=id", docs)
		if err != nil {
			return written, err
		}
		r.pending = append(r.pending, uid)
		written += len(docs)
	}
	return written, nil
}

// Commit waits for all writes, swaps staging and live indexes, then deletes
// the previous live data (now under the staging name).
func (r *Rebuilder) Commit(ctx context.Context) error {
	for _, uid := range r.pending {
		if err := r.x.WaitTask(ctx, uid); err != nil {
			return err
		}
	}
	swaps := make([]any, 0, len(r.targets))
	for live, staging := range r.targets {
		swaps = append(swaps, map[string]any{"indexes": []string{live, staging}})
	}
	uid, err := r.x.submit(ctx, http.MethodPost, "/swap-indexes", swaps)
	if err != nil {
		return fmt.Errorf("swap indexes: %w", err)
	}
	if err := r.x.WaitTask(ctx, uid); err != nil {
		return err
	}
	var errs []error
	for _, staging := range r.targets {
		if uid, err := r.x.submit(ctx, http.MethodDelete, "/indexes/"+staging, nil); err != nil {
			errs = append(errs, err)
		} else if err := r.x.WaitTask(ctx, uid); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Abort removes staging indexes after a failed rebuild; live indexes are untouched.
func (r *Rebuilder) Abort(ctx context.Context) {
	for _, staging := range r.targets {
		if uid, err := r.x.submit(ctx, http.MethodDelete, "/indexes/"+staging, nil); err == nil {
			_ = r.x.WaitTask(ctx, uid)
		}
	}
}

// Stats returns the document count of a live index.
func (x *Index) DocumentCount(ctx context.Context, uid string) (int64, error) {
	var stats struct {
		NumberOfDocuments int64 `json:"numberOfDocuments"`
	}
	if err := x.do(ctx, http.MethodGet, "/indexes/"+uid+"/stats", nil, &stats); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Code == "index_not_found") {
			return 0, nil // not built yet: report it as empty so check shows the drift
		}
		return 0, err
	}
	return stats.NumberOfDocuments, nil
}

// Dimensions exposes the configured embedder dimension.
func (x *Index) Dimensions() int { return x.cfg.Dimensions }

// IndexNames returns the live default and session index UIDs.
func (x *Index) IndexNames() (string, string) { return x.cfg.DefaultIndex, x.cfg.SessionIndex }

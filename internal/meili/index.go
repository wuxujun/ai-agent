// Package meili maintains Meilisearch as a rebuildable secondary index for
// long-term memories. The primary store remains authoritative: search returns
// memory IDs and scores only, and callers re-read content from the store.
//
// Two indexes are used: memories without a session go to the default index,
// session memories go to the session index. Vectors are user-provided (the
// same embedding used by the primary store); vectors whose dimension does not
// match the configured embedder are not indexed, so local fallback vectors
// never mix with remote ones.
package meili

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wuxujun/ai-agent/internal/policy"
	"github.com/wuxujun/ai-agent/internal/types"

	"github.com/wuxujun/ai-agent/internal/logger"
)

// ErrNotReady means the index could not be initialized yet; callers fall back.
var ErrNotReady = errors.New("meilisearch index is not ready")

type Config struct {
	URL                 string
	APIKey              string
	DefaultIndex        string
	SessionIndex        string
	Embedder            string
	Dimensions          int
	SemanticRatio       float64
	Timeout             time.Duration
	MaxTextBytes        int
	AllowPrivateNetwork bool
	// HTTPClient overrides the policy-controlled client (tests only).
	HTTPClient *http.Client
}

type Index struct {
	cfg    Config
	client *http.Client

	mu        sync.RWMutex
	ready     bool
	vectors   bool
	lastInit  time.Time
	initErr   error
	initRetry time.Duration
}

// Query is a tenant-scoped memory search. TenantID is mandatory.
type Query struct {
	Text      string
	Vector    []float32
	TenantID  string
	SessionID string
	Limit     int
}

type Hit struct {
	MemoryID string
	Score    float64
	Index    string
}

func New(cfg Config) (*Index, error) {
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if cfg.URL == "" {
		return nil, errors.New("meilisearch url is required")
	}
	if cfg.Dimensions <= 0 {
		return nil, errors.New("meilisearch dimensions must be > 0")
	}
	if cfg.DefaultIndex == "" || cfg.SessionIndex == "" || cfg.DefaultIndex == cfg.SessionIndex {
		return nil, errors.New("meilisearch default and session index names must be set and distinct")
	}
	if cfg.Embedder == "" {
		cfg.Embedder = "memory"
	}
	if cfg.SemanticRatio < 0 || cfg.SemanticRatio > 1 {
		cfg.SemanticRatio = 0.5
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.MaxTextBytes <= 0 {
		cfg.MaxTextBytes = 16 << 10
	}
	client := cfg.HTTPClient
	if client == nil {
		if err := policy.ValidateConfiguredURL(cfg.URL, cfg.AllowPrivateNetwork); err != nil {
			return nil, fmt.Errorf("meilisearch url rejected by policy: %w", err)
		}
		client = policy.ConfiguredHTTPClient(cfg.Timeout, cfg.AllowPrivateNetwork)
	}
	return &Index{cfg: cfg, client: client, initRetry: 30 * time.Second}, nil
}

// Init checks the server version and vector support, then applies settings to
// both indexes (creating them if needed). It never changes an existing
// embedder whose dimension differs: that would trigger a full re-embedding.
func (x *Index) Init(ctx context.Context) error {
	vectors, err := x.vectorSupport(ctx)
	if err == nil {
		for _, uid := range []string{x.cfg.DefaultIndex, x.cfg.SessionIndex} {
			ok, checkErr := x.embedderCompatible(ctx, uid)
			if checkErr != nil {
				err = checkErr
				break
			}
			if !ok {
				vectors = false
			}
		}
	}
	if err == nil {
		for _, uid := range []string{x.cfg.DefaultIndex, x.cfg.SessionIndex} {
			if err = x.applySettings(ctx, uid, vectors); err != nil {
				break
			}
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.lastInit = time.Now()
	x.initErr = err
	x.ready = err == nil
	x.vectors = err == nil && vectors
	return err
}

// VectorsEnabled reports whether vector ranking is active (false on a
// pre-1.13 server without the vectorStore feature, or on dimension mismatch).
func (x *Index) VectorsEnabled() bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.vectors
}

func (x *Index) ensureReady(ctx context.Context) error {
	x.mu.RLock()
	ready, last, initErr := x.ready, x.lastInit, x.initErr
	x.mu.RUnlock()
	if ready {
		return nil
	}
	if !last.IsZero() && time.Since(last) < x.initRetry {
		if initErr != nil {
			return fmt.Errorf("%w: %v", ErrNotReady, initErr)
		}
		return ErrNotReady
	}
	if err := x.Init(ctx); err != nil {
		return fmt.Errorf("%w: %v", ErrNotReady, err)
	}
	return nil
}

var versionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)`)

func (x *Index) vectorSupport(ctx context.Context) (bool, error) {
	var version struct {
		PkgVersion string `json:"pkgVersion"`
	}
	if err := x.do(ctx, http.MethodGet, "/version", nil, &version); err != nil {
		return false, fmt.Errorf("read meilisearch version: %w", err)
	}
	m := versionPattern.FindStringSubmatch(version.PkgVersion)
	if m == nil {
		return false, fmt.Errorf("unrecognized meilisearch version %q", version.PkgVersion)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major > 1 || (major == 1 && minor >= 13) {
		return true, nil
	}
	if major == 1 && minor < 6 {
		return false, nil
	}
	var features map[string]any
	if err := x.do(ctx, http.MethodGet, "/experimental-features", nil, &features); err != nil {
		return false, fmt.Errorf("read meilisearch experimental features: %w", err)
	}
	enabled, _ := features["vectorStore"].(bool)
	return enabled, nil
}

func (x *Index) embedderCompatible(ctx context.Context, uid string) (bool, error) {
	var embedders map[string]struct {
		Source     string `json:"source"`
		Dimensions int    `json:"dimensions"`
	}
	err := x.do(ctx, http.MethodGet, "/indexes/"+uid+"/settings/embedders", nil, &embedders)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Code == "index_not_found") {
		return true, nil
	}
	if err != nil {
		// Older servers without vector support reject this route.
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest {
			return false, nil
		}
		return false, err
	}
	existing, ok := embedders[x.cfg.Embedder]
	if !ok {
		return true, nil
	}
	return existing.Source == "userProvided" && existing.Dimensions == x.cfg.Dimensions, nil
}

func (x *Index) applySettings(ctx context.Context, uid string, vectors bool) error {
	settings := map[string]any{
		"searchableAttributes": []string{"goal", "key_findings", "final_answer"},
		"filterableAttributes": []string{"tenant_id", "session_id", "task_id", "timestamp"},
		"sortableAttributes":   []string{"timestamp"},
		"displayedAttributes":  []string{"id", "memory_id", "tenant_id", "session_id", "task_id", "timestamp"},
	}
	if vectors {
		settings["embedders"] = map[string]any{x.cfg.Embedder: map[string]any{"source": "userProvided", "dimensions": x.cfg.Dimensions}}
	}
	return x.do(ctx, http.MethodPatch, "/indexes/"+uid+"/settings", settings, nil)
}

// IndexFor routes a memory: session memories to the session index.
func (x *Index) IndexFor(sessionID string) string {
	if strings.TrimSpace(sessionID) != "" {
		return x.cfg.SessionIndex
	}
	return x.cfg.DefaultIndex
}

var docIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,511}$`)

// DocumentID maps a memory ID to a valid Meilisearch primary key.
func DocumentID(memoryID string) string {
	if docIDPattern.MatchString(memoryID) {
		return memoryID
	}
	sum := sha256.Sum256([]byte(memoryID))
	return "h" + hex.EncodeToString(sum[:16])
}

func (x *Index) Upsert(ctx context.Context, mem *types.Memory) error {
	if mem == nil || strings.TrimSpace(mem.ID) == "" {
		return nil
	}
	if err := x.ensureReady(ctx); err != nil {
		return err
	}
	return x.do(ctx, http.MethodPost, "/indexes/"+x.IndexFor(mem.SessionID)+"/documents?primaryKey=id", []any{x.document(mem)}, nil)
}

// document maps a memory to an index document. Vectors are included only
// when vector search is active and the dimension matches.
func (x *Index) document(mem *types.Memory) map[string]any {
	doc := map[string]any{
		"id":           DocumentID(mem.ID),
		"memory_id":    mem.ID,
		"tenant_id":    mem.TenantID,
		"session_id":   mem.SessionID,
		"task_id":      mem.TaskID,
		"goal":         truncateBytes(mem.Goal, x.cfg.MaxTextBytes),
		"key_findings": truncateBytes(mem.KeyFindings, x.cfg.MaxTextBytes),
		"final_answer": truncateBytes(mem.FinalAnswer, x.cfg.MaxTextBytes),
		"timestamp":    mem.Timestamp.Unix(),
	}
	if x.VectorsEnabled() {
		var entry any
		if len(mem.Embedding) == x.cfg.Dimensions {
			entry = map[string]any{"embeddings": mem.Embedding, "regenerate": false}
		}
		doc["_vectors"] = map[string]any{x.cfg.Embedder: entry}
	}
	return doc
}

// Search returns ranked memory IDs. A session scope searches only the session
// index; a tenant-only scope federates both indexes. TenantID is mandatory.
func (x *Index) Search(ctx context.Context, q Query) ([]Hit, error) {
	if strings.TrimSpace(q.TenantID) == "" {
		return nil, errors.New("meilisearch search requires a tenant scope")
	}
	if err := x.ensureReady(ctx); err != nil {
		return nil, err
	}
	if q.Limit <= 0 {
		q.Limit = 5
	}
	useVector := x.VectorsEnabled() && len(q.Vector) == x.cfg.Dimensions
	if strings.TrimSpace(q.Text) == "" && !useVector {
		return nil, nil
	}
	filter := TenantFilter(q.TenantID)
	if q.SessionID != "" {
		filter += " AND session_id = " + Quote(q.SessionID)
	}
	query := func(uid string) map[string]any {
		body := map[string]any{"q": q.Text, "filter": filter, "showRankingScore": true, "attributesToRetrieve": []string{"memory_id", "tenant_id", "session_id"}}
		if uid != "" {
			body["indexUid"] = uid
		}
		if useVector {
			body["vector"] = q.Vector
			body["hybrid"] = map[string]any{"embedder": x.cfg.Embedder, "semanticRatio": x.cfg.SemanticRatio}
		}
		return body
	}
	type rawHit struct {
		MemoryID   string   `json:"memory_id"`
		TenantID   string   `json:"tenant_id"`
		SessionID  string   `json:"session_id"`
		Score      *float64 `json:"_rankingScore"`
		Federation *struct {
			IndexUID string   `json:"indexUid"`
			Weighted *float64 `json:"weightedRankingScore"`
		} `json:"_federation"`
	}
	var resp struct {
		Hits []rawHit `json:"hits"`
	}
	if q.SessionID != "" {
		body := query("")
		body["limit"] = q.Limit
		if err := x.do(ctx, http.MethodPost, "/indexes/"+x.cfg.SessionIndex+"/search", body, &resp); err != nil {
			return nil, err
		}
	} else {
		body := map[string]any{
			"federation": map[string]any{"limit": q.Limit},
			"queries":    []any{query(x.cfg.SessionIndex), query(x.cfg.DefaultIndex)},
		}
		if err := x.do(ctx, http.MethodPost, "/multi-search", body, &resp); err != nil {
			return nil, err
		}
	}
	hits := make([]Hit, 0, len(resp.Hits))
	for _, h := range resp.Hits {
		// Defense in depth: never trust the filter alone.
		if h.MemoryID == "" || !tenantMatches(q.TenantID, h.TenantID) || (q.SessionID != "" && h.SessionID != q.SessionID) {
			continue
		}
		hit := Hit{MemoryID: h.MemoryID, Index: x.cfg.SessionIndex}
		if h.Score != nil {
			hit.Score = *h.Score
		}
		if h.Federation != nil {
			if h.Federation.IndexUID != "" {
				hit.Index = h.Federation.IndexUID
			}
			if h.Score == nil && h.Federation.Weighted != nil {
				hit.Score = *h.Federation.Weighted
			}
		}
		hits = append(hits, hit)
	}
	return hits, nil
}

func (x *Index) DeleteMemoryIDs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := x.ensureReady(ctx); err != nil {
		return err
	}
	docIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		docIDs = append(docIDs, DocumentID(id))
	}
	var errs []error
	for _, uid := range []string{x.cfg.DefaultIndex, x.cfg.SessionIndex} {
		errs = append(errs, x.do(ctx, http.MethodPost, "/indexes/"+uid+"/documents/delete-batch", docIDs, nil))
	}
	return errors.Join(errs...)
}

// DeleteByFilter removes matching documents from both indexes.
func (x *Index) DeleteByFilter(ctx context.Context, filter string) error {
	if err := x.ensureReady(ctx); err != nil {
		return err
	}
	var errs []error
	for _, uid := range []string{x.cfg.DefaultIndex, x.cfg.SessionIndex} {
		errs = append(errs, x.do(ctx, http.MethodPost, "/indexes/"+uid+"/documents/delete", map[string]any{"filter": filter}, nil))
	}
	return errors.Join(errs...)
}

func (x *Index) DeleteTask(ctx context.Context, taskID string) error {
	return x.DeleteByFilter(ctx, "task_id = "+Quote(taskID))
}

// DeleteTenant removes one tenant's memories; an empty tenant removes all.
func (x *Index) DeleteTenant(ctx context.Context, tenantID string) error {
	if strings.TrimSpace(tenantID) == "" {
		if err := x.ensureReady(ctx); err != nil {
			return err
		}
		var errs []error
		for _, uid := range []string{x.cfg.DefaultIndex, x.cfg.SessionIndex} {
			errs = append(errs, x.do(ctx, http.MethodDelete, "/indexes/"+uid+"/documents", nil, nil))
		}
		return errors.Join(errs...)
	}
	return x.DeleteByFilter(ctx, TenantFilter(tenantID))
}

// DeleteAllTaskMemories mirrors DeleteAllTasks (memories that belong to a task).
func (x *Index) DeleteAllTaskMemories(ctx context.Context) error {
	return x.DeleteByFilter(ctx, `task_id != ""`)
}

// Quote renders a Meilisearch filter string literal.
func Quote(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`
}

// TenantFilter keeps the store's compatibility rule: the "default" tenant also
// owns rows written before tenant IDs existed (empty tenant_id).
func TenantFilter(tenantID string) string {
	if tenantID == "default" {
		return `(tenant_id = "default" OR tenant_id = "")`
	}
	return "(tenant_id = " + Quote(tenantID) + ")"
}

func tenantMatches(scope, tenantID string) bool {
	return tenantID == scope || (scope == "default" && tenantID == "")
}

// APIError is a non-2xx Meilisearch response.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("meilisearch HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

func (x *Index) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	callCtx, cancel := context.WithTimeout(ctx, x.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, method, x.cfg.URL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if x.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+x.cfg.APIKey)
	}
	started := time.Now()
	resp, err := x.client.Do(req)
	if err != nil {
		logMeiliRequest(ctx, method, path, started, 0, 0, err)
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	logMeiliRequest(ctx, method, path, started, resp.StatusCode, len(payload), err)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		var decoded struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(payload, &decoded) == nil {
			apiErr.Code = decoded.Code
			apiErr.Message = truncateBytes(decoded.Message, 300)
		}
		return apiErr
	}
	if out != nil && len(bytes.TrimSpace(payload)) > 0 {
		if err := json.Unmarshal(payload, out); err != nil {
			return fmt.Errorf("decode meilisearch response: %w", err)
		}
	}
	return nil
}

func truncateBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// logMeiliRequest records one Meilisearch API call. The path names the index
// and operation only; document bodies and filters are never logged.
func logMeiliRequest(ctx context.Context, method, path string, started time.Time, status, bodyBytes int, err error) {
	log := logger.Component("meili")
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	attrs := []any{
		"task_id", logger.TaskID(ctx),
		"method", method,
		"path", path,
		"duration_ms", time.Since(started).Milliseconds(),
	}
	if err != nil {
		log.WarnContext(ctx, "meilisearch request failed", append(attrs, "error", err)...)
		return
	}
	if status >= 300 {
		log.WarnContext(ctx, "meilisearch request completed", append(attrs, "status", status, "body_bytes", bodyBytes)...)
		return
	}
	log.DebugContext(ctx, "meilisearch request completed", append(attrs, "status", status, "body_bytes", bodyBytes)...)
}

package meili

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/types"
)

type recorded struct {
	Method string
	Path   string
	Body   any
}

type fakeMeili struct {
	mu        sync.Mutex
	version   string
	vectorOn  bool
	embedDims int
	calls     []recorded
	hits      []map[string]any
	fail      bool
}

func (f *fakeMeili) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.calls = append(f.calls, recorded{r.Method, r.URL.Path, body})
		f.mu.Unlock()
		if f.fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"unavailable","message":"down"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"pkgVersion": f.version})
		case r.URL.Path == "/experimental-features":
			_ = json.NewEncoder(w).Encode(map[string]any{"vectorStore": f.vectorOn})
		case strings.HasSuffix(r.URL.Path, "/settings/embedders") && r.Method == http.MethodGet:
			if f.embedDims == 0 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":"index_not_found","message":"x"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"memory": map[string]any{"source": "userProvided", "dimensions": f.embedDims}})
		case strings.HasSuffix(r.URL.Path, "/search") || r.URL.Path == "/multi-search":
			_ = json.NewEncoder(w).Encode(map[string]any{"hits": f.hits})
		case strings.HasPrefix(r.URL.Path, "/tasks/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "succeeded"})
		default:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"taskUid":1}`))
		}
	})
}

func (f *fakeMeili) find(method, pathSuffix string) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, c := range f.calls {
		if c.Method == method && strings.HasSuffix(c.Path, pathSuffix) {
			out = append(out, c)
		}
	}
	return out
}

func newTestIndex(t *testing.T, f *fakeMeili) *Index {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	x, err := New(Config{URL: srv.URL, DefaultIndex: "mem", SessionIndex: "sess", Dimensions: 4, HTTPClient: srv.Client(), Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestInitOn112RequiresVectorStoreFeature(t *testing.T) {
	f := &fakeMeili{version: "1.12.8", vectorOn: false}
	x := newTestIndex(t, f)
	if err := x.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if x.VectorsEnabled() {
		t.Fatal("1.12 without vectorStore must disable vectors")
	}
	for _, c := range f.find(http.MethodPatch, "/settings") {
		if _, ok := c.Body.(map[string]any)["embedders"]; ok {
			t.Fatal("embedders must not be configured when vectors are unavailable")
		}
	}
	f2 := &fakeMeili{version: "1.12.8", vectorOn: true}
	x2 := newTestIndex(t, f2)
	if err := x2.Init(context.Background()); err != nil || !x2.VectorsEnabled() {
		t.Fatalf("1.12 with vectorStore: err=%v vectors=%v", err, x2.VectorsEnabled())
	}
	f3 := &fakeMeili{version: "1.13.0"}
	x3 := newTestIndex(t, f3)
	if err := x3.Init(context.Background()); err != nil || !x3.VectorsEnabled() || len(f3.find(http.MethodGet, "/experimental-features")) != 0 {
		t.Fatal("1.13+ must skip the experimental check and enable vectors")
	}
}

func TestInitDimensionMismatchDisablesVectors(t *testing.T) {
	f := &fakeMeili{version: "1.13.0", embedDims: 1536}
	x := newTestIndex(t, f)
	if err := x.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if x.VectorsEnabled() {
		t.Fatal("dimension mismatch must disable vectors instead of reconfiguring the embedder")
	}
}

func TestUpsertRoutesAndFiltersVectors(t *testing.T) {
	f := &fakeMeili{version: "1.13.0"}
	x := newTestIndex(t, f)
	_ = x.Init(context.Background())
	ctx := context.Background()
	_ = x.Upsert(ctx, &types.Memory{ID: "m1", TenantID: "t", Embedding: []float32{1, 2, 3, 4}, Timestamp: time.Now()})
	_ = x.Upsert(ctx, &types.Memory{ID: "m2", TenantID: "t", SessionID: "s", Embedding: []float32{1, 2}, Timestamp: time.Now()})
	def := f.find(http.MethodPost, "/indexes/mem/documents")
	sess := f.find(http.MethodPost, "/indexes/sess/documents")
	if len(def) != 1 || len(sess) != 1 {
		t.Fatalf("routing: default=%d session=%d", len(def), len(sess))
	}
	vec := def[0].Body.([]any)[0].(map[string]any)["_vectors"].(map[string]any)["memory"]
	if vec == nil {
		t.Fatal("matching-dimension vector must be indexed")
	}
	if v := sess[0].Body.([]any)[0].(map[string]any)["_vectors"].(map[string]any)["memory"]; v != nil {
		t.Fatalf("wrong-dimension vector must be null, got %v", v)
	}
}

func TestSearchRoutingAndTenantFilter(t *testing.T) {
	f := &fakeMeili{version: "1.13.0", hits: []map[string]any{
		{"memory_id": "a", "tenant_id": "t1", "session_id": "s", "_rankingScore": 0.9},
		{"memory_id": "evil", "tenant_id": "t2", "session_id": "s", "_rankingScore": 0.99},
	}}
	x := newTestIndex(t, f)
	_ = x.Init(context.Background())
	hits, err := x.Search(context.Background(), Query{Text: "q", Vector: []float32{1, 2, 3, 4}, TenantID: "t1", SessionID: "s", Limit: 5})
	if err != nil || len(hits) != 1 || hits[0].MemoryID != "a" {
		t.Fatalf("hits=%+v err=%v (other-tenant hit must be dropped)", hits, err)
	}
	calls := f.find(http.MethodPost, "/indexes/sess/search")
	if len(calls) != 1 {
		t.Fatal("session scope must query only the session index")
	}
	body := calls[0].Body.(map[string]any)
	if body["filter"] != `(tenant_id = "t1") AND session_id = "s"` || body["hybrid"] == nil {
		t.Fatalf("search body = %v", body)
	}
	if _, err := x.Search(context.Background(), Query{Text: "q", TenantID: "t1"}); err != nil {
		t.Fatal(err)
	}
	fed := f.find(http.MethodPost, "/multi-search")
	if len(fed) != 1 || len(fed[0].Body.(map[string]any)["queries"].([]any)) != 2 {
		t.Fatal("tenant-only scope must federate both indexes")
	}
	if _, err := x.Search(context.Background(), Query{Text: "q"}); err == nil {
		t.Fatal("search without tenant must be rejected")
	}
}

func TestQuoteAndTenantFilter(t *testing.T) {
	if got := Quote(`a"b\c`); got != `"a\"b\\c"` {
		t.Fatalf("Quote = %s", got)
	}
	if got := TenantFilter("default"); got != `(tenant_id = "default" OR tenant_id = "")` {
		t.Fatalf("default filter = %s", got)
	}
}

func TestDeleteTouchesBothIndexes(t *testing.T) {
	f := &fakeMeili{version: "1.13.0"}
	x := newTestIndex(t, f)
	_ = x.Init(context.Background())
	_ = x.DeleteTask(context.Background(), "task-1")
	if len(f.find(http.MethodPost, "/indexes/mem/documents/delete")) != 1 || len(f.find(http.MethodPost, "/indexes/sess/documents/delete")) != 1 {
		t.Fatal("task deletion must hit both indexes")
	}
}

func TestDocumentIDHashesInvalidKeys(t *testing.T) {
	if DocumentID("abc-1_2") != "abc-1_2" {
		t.Fatal("valid id changed")
	}
	if id := DocumentID("a:b/c"); !strings.HasPrefix(id, "h") || len(id) != 33 {
		t.Fatalf("hashed id = %s", id)
	}
}

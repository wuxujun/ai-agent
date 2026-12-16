package meili

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/types"
)

func TestRebuilderWritesStagingAndSwaps(t *testing.T) {
	f := &fakeMeili{version: "1.13.0"}
	x := newTestIndex(t, f)
	ctx := context.Background()
	r, err := x.NewRebuilder(ctx, "all", "s1")
	if err != nil {
		t.Fatal(err)
	}
	n, err := r.Add(ctx, []*types.Memory{
		{ID: "a", TenantID: "t", Embedding: []float32{1, 2, 3, 4}, Timestamp: time.Now()},
		{ID: "b", TenantID: "t", SessionID: "s", Embedding: []float32{1, 2, 3, 4}, Timestamp: time.Now()},
	})
	if err != nil || n != 2 {
		t.Fatalf("add: n=%d err=%v", n, err)
	}
	if len(f.find(http.MethodPost, "/indexes/mem_s1/documents")) != 1 || len(f.find(http.MethodPost, "/indexes/sess_s1/documents")) != 1 {
		t.Fatal("documents must go to staging indexes")
	}
	if len(f.find(http.MethodPost, "/indexes/mem/documents")) != 0 {
		t.Fatal("live index must not be written during rebuild")
	}
	if err := r.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	swaps := f.find(http.MethodPost, "/swap-indexes")
	if len(swaps) != 1 || len(swaps[0].Body.([]any)) != 2 {
		t.Fatalf("swap = %+v", swaps)
	}
	if len(f.find(http.MethodDelete, "/indexes/mem_s1")) != 1 {
		t.Fatal("old data (now under the staging name) must be deleted after swap")
	}
}

func TestRebuilderSessionOnlySkipsDefault(t *testing.T) {
	f := &fakeMeili{version: "1.13.0"}
	x := newTestIndex(t, f)
	r, err := x.NewRebuilder(context.Background(), "session", "s2")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := r.Add(context.Background(), []*types.Memory{{ID: "a", TenantID: "t"}, {ID: "b", TenantID: "t", SessionID: "s"}})
	if n != 1 {
		t.Fatalf("session-only rebuild indexed %d", n)
	}
	for _, c := range f.calls {
		if strings.Contains(c.Path, "mem_s2") {
			t.Fatal("default staging index must not be created for a session-only rebuild")
		}
	}
}

func TestRebuilderRequiresVectorSupport(t *testing.T) {
	f := &fakeMeili{version: "1.12.0", vectorOn: false}
	x := newTestIndex(t, f)
	if _, err := x.NewRebuilder(context.Background(), "all", "s3"); err == nil {
		t.Fatal("rebuild on 1.12 without vectorStore must fail early")
	}
}

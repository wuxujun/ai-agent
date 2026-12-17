package askpipeline

import (
	"context"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
)

func TestHistorySourceLabelsIndexes(t *testing.T) {
	st := store.NewMemoryStore()
	ctx := context.Background()
	now := time.Now()
	for _, m := range []*types.Memory{
		{ID: "cur", TenantID: "t", SessionID: "s1", Goal: "PBL", FinalAnswer: "a", Timestamp: now},
		{ID: "other", TenantID: "t", SessionID: "s2", Goal: "PBL", FinalAnswer: "b", Timestamp: now},
		{ID: "global", TenantID: "t", Goal: "PBL", FinalAnswer: "c", Timestamp: now},
		{ID: "foreign", TenantID: "x", SessionID: "s1", Goal: "PBL", FinalAnswer: "d", Timestamp: now},
	} {
		if err := st.SaveMemory(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	h := &HistorySource{Store: st, TenantID: "t", SessionID: "s1", IncludeTenant: true, TenantTopK: 5,
		DefaultIndex: "mem", SessionIndex: "sess"}
	items, err := h.Search(ctx, Query{Text: "PBL", TopK: 5, Round: 2})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Evidence{}
	for _, it := range items {
		got[it.ID] = it
	}
	for id, want := range map[string][2]string{
		"cur":    {"history:session", "sess"},
		"other":  {"history:tenant", "sess"},
		"global": {"history:tenant", "mem"},
	} {
		ev, ok := got[id]
		if !ok || ev.Source != want[0] || ev.Index != want[1] {
			t.Errorf("%s: got %+v, want source=%s index=%s", id, ev, want[0], want[1])
		}
	}
	if _, leaked := got["foreign"]; leaked {
		t.Fatal("other tenant memory returned")
	}
	if c := indexCounts(items); c["sess"] != 2 || c["mem"] != 1 {
		t.Fatalf("index counts = %v", c)
	}
}

func TestHistorySourceNoIndexLabelsWithoutMeilisearch(t *testing.T) {
	st := store.NewMemoryStore()
	_ = st.SaveMemory(context.Background(), &types.Memory{ID: "g", TenantID: "t", Goal: "PBL", FinalAnswer: "c", Timestamp: time.Now()})
	h := &HistorySource{Store: st, TenantID: "t", IncludeTenant: true, TenantTopK: 5}
	items, _ := h.Search(context.Background(), Query{Text: "PBL", TopK: 5, Round: 2})
	if len(items) != 1 || items[0].Index != "" {
		t.Fatalf("items = %+v", items)
	}
}

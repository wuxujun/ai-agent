package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/wiki"
)

// Resolve the same explicit allowlist used by the server adapter, without a
// live provider. Provider release verification remains outside this fixture.
type strictBrainReader struct {
	trackingCorpusReader
	graphCalls int
}

func (*strictBrainReader) BrainSpace(scope WikiScope) string {
	return config.Get().API.Tenants[scope.TenantID].BrainProjects[scope.BrainProjectID].WikiSpace
}
func (r *strictBrainReader) GraphCorpus(_ context.Context, document wiki.Document, _ string, _ int, _ string, _ WikiScope) (wiki.GraphResult, error) {
	r.graphCalls++
	return wiki.GraphResult{RootURI: document.URI}, nil
}

func strictWikiConfig(t *testing.T, mapped bool, overrides ...func(*config.Config)) {
	t.Helper()
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.API.Auth.RequireTenantWikiSpace = true
		c.Wiki.DefaultSpace = "shared"
		c.Wiki.FetchMaxItems = 3
		c.Wiki.FetchMaxBytes = 4096
		tenant := config.APITenantConfig{BrainProjects: map[string]config.BrainProjectConfig{"atlas": {WikiSpace: "brain-atlas"}}}
		if mapped {
			tenant.WikiSpace = "tenant-a"
		}
		c.API.Tenants = map[string]config.APITenantConfig{"tenant-a": tenant}
		for _, override := range overrides {
			override(c)
		}
	}))
}

func TestWikiTenantSpaceStrictAndCompatible(t *testing.T) {
	for _, strict := range []bool{false, true} {
		for _, id := range []string{"tenant-a", "unknown", "default", "", " default "} {
			t.Run(strings.Join([]string{map[bool]string{true: "strict", false: "compatible"}[strict], id}, "/"), func(t *testing.T) {
				strictWikiConfig(t, false, func(c *config.Config) { c.API.Auth.RequireTenantWikiSpace = strict })
				space, err := wikiSpaceForTenant(id)
				denied := strict && id != "" && strings.TrimSpace(id) != "default"
				if denied {
					if err == nil || !strings.Contains(err.Error(), "require_tenant_wiki_space") {
						t.Fatalf("space=%q error=%v", space, err)
					}
				} else if err != nil || space != "shared" {
					t.Fatalf("space=%q error=%v", space, err)
				}
			})
		}
	}
	t.Run("explicit mapping", func(t *testing.T) {
		strictWikiConfig(t, true)
		if space, err := wikiSpaceForTenant(" tenant-a "); err != nil || space != "tenant-a" {
			t.Fatalf("space=%q err=%v", space, err)
		}
	})
	t.Run("default without fallback", func(t *testing.T) {
		strictWikiConfig(t, false, func(c *config.Config) { c.Wiki.DefaultSpace = "" })
		for _, id := range []string{"", "default"} {
			if space, err := wikiSpaceForTenant(id); err != nil || space != "" {
				t.Fatalf("space=%q err=%v", space, err)
			}
		}
	})
}

func TestWikiStrictCorpusAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name, source, tenant, project, snapshot string
		mapped, ok                              bool
	}{
		{"wiki cannot borrow Brain", "wiki", "tenant-a", "atlas", "snap", false, false},
		{"Brain only", "brain", "tenant-a", "atlas", "snap", false, true},
		{"all requires ordinary", "all", "tenant-a", "atlas", "snap", false, false},
		{"wiki mapped", "wiki", "tenant-a", "atlas", "snap", true, true},
		{"all authorized", "all", "tenant-a", "atlas", "snap", true, true},
		{"Brain unknown tenant", "brain", "unknown", "atlas", "snap", true, false},
		{"Brain unknown project", "brain", "tenant-a", "other", "snap", true, false},
		{"Brain unpinned", "brain", "tenant-a", "atlas", "", true, false},
		{"all unknown project", "all", "tenant-a", "other", "snap", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strictWikiConfig(t, tc.mapped)
			reader := &strictBrainReader{}
			router := &CorpusRouter{Ordinary: &trackingWikiReader{}, Brain: reader}
			search := &wikiSearchTool{client: router, corpus: router, cache: newWikiCache(), guard: &wikiBackendGuard{}}
			ctx := WithRetrievalExecutionContext(t.Context(), "search", tc.tenant, WithBrainScope(tc.project, tc.snapshot))
			result, err := search.Execute(ctx, "", map[string]any{"query": "q", "corpus": tc.source, "top_k": 4})
			if (err == nil) != tc.ok {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if !tc.ok {
				return
			}
			var payload struct {
				Results []wikiCandidate `json:"results"`
			}
			if err := json.Unmarshal([]byte(result.Observation), &payload); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, candidate := range payload.Results {
				ids = append(ids, candidate.ID)
			}
			fetch := &wikiFetchTool{client: router, corpus: router, cache: search.cache, guard: &wikiBackendGuard{}}
			if _, err := fetch.Execute(ctx, "", map[string]any{"ids": ids}); err != nil {
				t.Fatal(err)
			}
			if tc.source == "brain" && reader.readCalls != 1 {
				t.Fatalf("Brain reads=%d", reader.readCalls)
			}
		})
	}
}

func TestWikiStrictFetchChecksEverySourceBeforeReading(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary denied", true: "both authorized"}[mapped], func(t *testing.T) {
			strictWikiConfig(t, mapped)
			ordinary, brain := &trackingWikiReader{}, &strictBrainReader{}
			router := &CorpusRouter{Ordinary: ordinary, Brain: brain}
			ctx := WithRetrievalExecutionContext(t.Context(), "mixed", "tenant-a", WithBrainScope("atlas", "snap"))
			exec, _ := retrievalExecutionFromContext(ctx)
			exec.BrainWatermark = "wm-1"
			cache := newWikiCache()
			cache.replace(wikiTaskKey(exec), "all", []wikiCandidate{
				{ID: "brain-1", Corpus: "brain", Document: wiki.Document{URI: "wiki://brain-atlas/brain"}},
				{ID: "wiki-1", Corpus: "all", Document: wiki.Document{URI: "wiki://tenant-a/ordinary"}},
			})
			fetch := &wikiFetchTool{client: ordinary, corpus: router, cache: cache, guard: &wikiBackendGuard{}}
			_, err := fetch.Execute(ctx, "", map[string]any{"ids": []string{"brain-1", "wiki-1"}})
			if (err == nil) != mapped {
				t.Fatalf("fetch err=%v", err)
			}
			want := 0
			if mapped {
				want = 1
			}
			if ordinary.readCalls != want || brain.readCalls != want {
				t.Fatalf("ordinary=%d Brain=%d", ordinary.readCalls, brain.readCalls)
			}
			graphFetch := &wikiGraphFetchTool{client: ordinary, corpus: router, guard: &wikiBackendGuard{}}
			_, err = graphFetch.Execute(ctx, "", map[string]any{"uris": []string{"wiki://brain-atlas/brain", "wiki://tenant-a/ordinary"}})
			if (err == nil) != mapped {
				t.Fatalf("graph fetch err=%v", err)
			}
			if ordinary.readCalls != 2*want || brain.readCalls != 2*want {
				t.Fatalf("ordinary=%d Brain=%d", ordinary.readCalls, brain.readCalls)
			}
		})
	}
}

func TestWikiStrictGraphAndSuggestAuthorization(t *testing.T) {
	strictWikiConfig(t, false)
	brain := &strictBrainReader{}
	graph := &wikiGraphTool{client: &graphWikiReader{}, corpus: brain, cache: newWikiCache(), guard: &wikiBackendGuard{}}
	ctx := WithRetrievalExecutionContext(t.Context(), "graph", "tenant-a", WithBrainScope("atlas", "snap"))
	if _, err := graph.Execute(ctx, "", map[string]any{"uri": "wiki://brain-atlas/brain", "corpus": "wiki"}); err == nil {
		t.Fatal("ordinary graph borrowed Brain authorization")
	}
	if _, err := graph.Execute(ctx, "", map[string]any{"uri": "wiki://brain-atlas/brain", "corpus": "brain"}); err != nil {
		t.Fatal(err)
	}
	if brain.graphCalls != 1 {
		t.Fatalf("Brain graphs=%d", brain.graphCalls)
	}
	fetch := &wikiGraphFetchTool{client: &fakeWikiReader{}, corpus: brain, guard: &wikiBackendGuard{}}
	if _, err := fetch.Execute(ctx, "", map[string]any{"uris": []string{"wiki://brain-atlas/brain"}}); err != nil {
		t.Fatal(err)
	}
	suggest := &wikiSuggestTool{client: &suggestWikiReader{}, cache: newWikiCache(), guard: &wikiBackendGuard{}}
	if _, err := suggest.Execute(ctx, "", map[string]any{"uri": "wiki://shared/page"}); err == nil {
		t.Fatal("suggest used shared fallback")
	}
}

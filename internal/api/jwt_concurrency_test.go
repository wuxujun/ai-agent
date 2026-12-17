package api

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
)

// A slow JWKS refresh must not block callers whose cached keys are still
// valid, and concurrent callers needing fresh keys share one fetch.
func TestJWKSRefreshDoesNotBlockCachedCallers(t *testing.T) {
	release := make(chan struct{})
	var fetches atomic.Int32
	v := &jwtVerifier{config: config.APIJWTConfig{JWKSCacheTTLSeconds: 60}}
	v.keys = map[string]cachedJWTKey{"old": {}}
	v.refreshedAt = time.Now().Add(-time.Minute) // past the forced-refresh bound
	v.expiresAt = time.Now().Add(time.Minute)    // cache still valid
	v.fetchKeysFunc = func(context.Context) (map[string]cachedJWTKey, error) {
		fetches.Add(1)
		<-release
		return map[string]cachedJWTKey{"new": {}}, nil
	}

	// Two forced refreshes (unknown kid) start; only one may fetch.
	var wg sync.WaitGroup
	results := make([]map[string]cachedJWTKey, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			keys, err := v.cachedKeys(context.Background(), true)
			if err != nil {
				t.Errorf("forced refresh %d: %v", i, err)
			}
			results[i] = keys
		}(i)
	}
	waitFor(t, func() bool { return fetches.Load() == 1 })

	// A caller with a known kid must be served from cache while the fetch hangs.
	done := make(chan struct{})
	go func() {
		defer close(done)
		keys, err := v.cachedKeys(context.Background(), false)
		if _, ok := keys["old"]; err != nil || !ok {
			t.Errorf("cached read: keys=%v err=%v", keys, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cached caller was blocked by an in-flight JWKS fetch")
	}

	close(release)
	wg.Wait()
	if n := fetches.Load(); n != 1 {
		t.Fatalf("JWKS fetched %d times, want 1 shared fetch", n)
	}
	for i, keys := range results {
		if _, ok := keys["new"]; !ok {
			t.Fatalf("waiter %d did not receive refreshed keys: %v", i, keys)
		}
	}
}

// A waiter whose own request is cancelled returns promptly without
// cancelling the shared fetch for everyone else.
func TestJWKSWaiterCancellation(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	v := &jwtVerifier{config: config.APIJWTConfig{JWKSCacheTTLSeconds: 60}}
	v.fetchKeysFunc = func(ctx context.Context) (map[string]cachedJWTKey, error) {
		close(started)
		select {
		case <-release:
			return map[string]cachedJWTKey{"k": {}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	leaderDone := make(chan error, 1)
	go func() { _, err := v.cachedKeys(context.Background(), false); leaderDone <- err }()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.cachedKeys(ctx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v", err)
	}
	close(release)
	if err := <-leaderDone; err != nil {
		t.Fatalf("shared fetch failed after a waiter cancelled: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

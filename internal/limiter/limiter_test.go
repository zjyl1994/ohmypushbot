package limiter

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestLRULimiterAllowsOneRequestPerKeyPerSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := NewLRULimiter[string](4)
		var admitted atomic.Int32
		var callers sync.WaitGroup
		for range 16 {
			callers.Go(func() {
				if limit.Allow("shared") {
					admitted.Add(1)
				}
			})
		}
		callers.Wait()

		if got := admitted.Load(); got != 1 {
			t.Fatalf("parallel requests admitted = %d, want 1", got)
		}
		if !limit.Allow("independent") {
			t.Fatal("another key was rate limited")
		}
		time.Sleep(time.Second)
		if !limit.Allow("shared") || limit.Allow("shared") {
			t.Fatal("the next second should admit one new request")
		}
	})
}

func TestLRULimiterEvictsLeastRecentlyUsedKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := NewLRULimiter[string](2)
		if !limit.Allow("active") || !limit.Allow("older") || limit.Allow("active") || !limit.Allow("new") {
			t.Fatal("unexpected result while filling the limiter")
		}
		if limit.Allow("active") || !limit.Allow("older") {
			t.Fatal("the older key should be evicted, while the active key stays limited")
		}
	})
}

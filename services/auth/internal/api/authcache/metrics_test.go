package authcache

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
)

// counted reads every token-cache lookup counter, keyed cache/result.
func counted() map[string]float64 {
	got := map[string]float64{}
	for _, series := range [][2]string{
		{"redis", "hit"}, {"redis", "miss"}, {"redis", "error"},
		{"negative", "hit"}, {"negative", "miss"},
	} {
		got[series[0]+"/"+series[1]] = testutil.ToFloat64(metrics.TokenCacheLookups.WithLabelValues(series[0], series[1]))
	}
	return got
}

// expectCounted fails unless, since before, exactly the series named in want
// moved, each by its count.
func expectCounted(t *testing.T, before map[string]float64, want map[string]float64) {
	t.Helper()
	after := counted()
	for series := range after {
		if got := after[series] - before[series]; got != want[series] {
			t.Errorf("%s counted %v times, want %v", series, got, want[series])
		}
	}
}

func TestGetCountsEachResult(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	c := New(client, time.Minute)
	ctx := context.Background()

	before := counted()
	if _, ok := c.Get(ctx, "nothing-here"); ok {
		t.Fatal("a hash never cached was a hit")
	}
	expectCounted(t, before, map[string]float64{"redis/miss": 1})

	c.Set(ctx, "cached", Entry{UserID: uuid.New(), TokenID: uuid.New(), Valid: true, Usable: true})
	before = counted()
	if _, ok := c.Get(ctx, "cached"); !ok {
		t.Fatal("a cached entry was not a hit")
	}
	expectCounted(t, before, map[string]float64{"redis/hit": 1})

	// Half written, as a fill that failed partway leaves it: no validity
	// flag, so not to be trusted either way.
	if err := client.ZAdd(ctx, keyPrefix+"torn", redis.Z{Member: "posts:write"}).Err(); err != nil {
		t.Fatalf("writing a torn entry: %v", err)
	}
	before = counted()
	if _, ok := c.Get(ctx, "torn"); ok {
		t.Fatal("a torn entry was trusted")
	}
	expectCounted(t, before, map[string]float64{"redis/error": 1})

	mr.Close()
	before = counted()
	if _, ok := c.Get(ctx, "cached"); ok {
		t.Fatal("a hit with Redis down")
	}
	expectCounted(t, before, map[string]float64{"redis/error": 1})
}

// Without Redis there is no cache, and so nothing to count.
func TestADisabledCacheCountsNothing(t *testing.T) {
	before := counted()
	New(nil, time.Minute).Get(context.Background(), "x")
	var nilCache *Cache
	nilCache.Get(context.Background(), "x")
	var nilMisses *MissCache
	nilMisses.Has("x")
	if after := counted(); !maps.Equal(after, before) {
		t.Errorf("a disabled cache was counted: %v, then %v", before, after)
	}
}

func TestMissCacheCountsEachAnswer(t *testing.T) {
	m := NewMissCache(0)

	before := counted()
	m.Has(hashOf(1))
	expectCounted(t, before, map[string]float64{"negative/miss": 1})

	m.Add(hashOf(1))
	before = counted()
	m.Has(hashOf(1))
	expectCounted(t, before, map[string]float64{"negative/hit": 1})
}

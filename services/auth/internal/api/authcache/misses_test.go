package authcache

import (
	"fmt"
	"sync"
	"testing"
)

func hashOf(i int) string { return fmt.Sprintf("%064x", i) }

// TestMissCacheAnswersWhatItWasTold is the whole contract: a hash it has been
// given comes back as known-absent, one it has not is "ask the database".
func TestMissCacheAnswersWhatItWasTold(t *testing.T) {
	c := NewMissCache(0)

	if c.Has(hashOf(1)) {
		t.Error("an unseen hash was reported as known to name nothing")
	}
	c.Add(hashOf(1))
	if !c.Has(hashOf(1)) {
		t.Error("a recorded hash was not remembered")
	}
	if c.Has(hashOf(2)) {
		t.Error("recording one hash answered for another")
	}
}

// TestMissCacheIsBounded is the property that lets this exist at all.
//
// /auth/verify is unauthenticated, so every key here is chosen by whoever is
// calling: an anonymous caller can post an unlimited number of distinct
// well-formed digests, and each one is a potential entry. Without a hard
// ceiling that is a memory-growth vector aimed straight at the process. The
// bound has to hold by construction rather than by hoping traffic is polite,
// so this floods it with far more than it can hold and checks the ceiling.
func TestMissCacheIsBounded(t *testing.T) {
	const capacity = 64
	c := NewMissCache(capacity)

	for i := range capacity * 100 {
		c.Add(hashOf(i))
	}

	// Two generations, so the ceiling is 2*capacity — never more, however
	// many distinct digests were thrown at it.
	if got := c.Len(); got > 2*capacity {
		t.Errorf("cache holds %d hashes, above the %d ceiling", got, 2*capacity)
	}
	// And it is genuinely holding recent entries rather than having emptied
	// itself, which would make it a bound that works by not being a cache.
	if !c.Has(hashOf(capacity*100 - 1)) {
		t.Error("the most recently recorded hash was not retained")
	}
}

// TestMissCacheKeepsWhatIsAskedFor: rotation must not throw away the hashes
// actually being queried. A repeatedly-sprayed hash is the case this cache
// exists for, and it has to survive generations for the miss path to stay
// cheap under exactly the traffic that motivated it.
func TestMissCacheKeepsWhatIsAskedFor(t *testing.T) {
	const capacity = 64
	c := NewMissCache(capacity)

	const hot = "hot"
	c.Add(hot)

	// Enough distinct hashes to rotate several times over, asking about the
	// hot one throughout, as a sprayer would.
	for i := range capacity * 10 {
		c.Add(hashOf(i))
		if !c.Has(hot) {
			t.Fatalf("the hot hash was dropped after %d insertions despite being asked about throughout", i+1)
		}
	}
}

// TestMissCacheBoundHoldsWhileOldHashesArePromoted is the bound against a
// caller who reads as well as writes: each generation it fills current, then
// asks about every hash it has ever sent, so that whatever is in previous is
// promoted while current is full. Promotion once copied into current without
// making room, and rotation then carried the excess forward, so this grew the
// cache by a generation each time round; the concurrent test below only
// tripped over it now and then.
func TestMissCacheBoundHoldsWhileOldHashesArePromoted(t *testing.T) {
	const capacity = 8
	c := NewMissCache(capacity)

	sent := 0
	for generation := range 20 {
		for range capacity {
			c.Add(hashOf(sent))
			sent++
		}
		for i := range sent {
			c.Has(hashOf(i))
		}
		if got := c.Len(); got > 2*capacity {
			t.Fatalf("generation %d: cache holds %d hashes, above the %d ceiling", generation, got, 2*capacity)
		}
	}
	// Still a cache: the newest hash, just asked about, is known.
	if !c.Has(hashOf(sent - 1)) {
		t.Error("the most recently recorded hash was not retained")
	}
}

// TestMissCacheForgets covers the one write that undoes an entry. Nothing
// needs it for correctness — a hash that names no token cannot come to name
// one — but issueToken calls it as each new hash goes by, so it has to work.
func TestMissCacheForgets(t *testing.T) {
	c := NewMissCache(0)

	c.Add(hashOf(1))
	c.Forget(hashOf(1))
	if c.Has(hashOf(1)) {
		t.Error("a forgotten hash is still remembered")
	}

	// Also from the older generation, which is the case a plain delete of the
	// live map would miss.
	c = NewMissCache(2)
	c.Add(hashOf(1))
	c.Add(hashOf(2))
	c.Add(hashOf(3)) // rotates; 1 and 2 are now in previous
	c.Forget(hashOf(1))
	if c.Has(hashOf(1)) {
		t.Error("forgetting did not reach the older generation")
	}
}

// TestNilMissCacheIsUsable matches the rest of this package: a nil cache is a
// cache that remembers nothing, so no caller has to branch on whether one was
// wired up.
func TestNilMissCacheIsUsable(t *testing.T) {
	var c *MissCache

	c.Add(hashOf(1))
	c.Forget(hashOf(1))
	if c.Has(hashOf(1)) {
		t.Error("a nil cache claimed to know something")
	}
	if c.Len() != 0 {
		t.Error("a nil cache reported holding entries")
	}
}

// TestMissCacheIsConcurrentlySafe: this sits on the request path of an
// endpoint built for per-request traffic from every service in the platform,
// so it is read and written from every request goroutine at once.
func TestMissCacheIsConcurrentlySafe(t *testing.T) {
	c := NewMissCache(128)

	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 500 {
				h := hashOf(worker*500 + i)
				c.Add(h)
				c.Has(h)
				c.Has(hashOf(i))
				if i%50 == 0 {
					c.Forget(h)
				}
			}
		}()
	}
	wg.Wait()

	if got := c.Len(); got > 2*128 {
		t.Errorf("the bound did not hold under concurrency: %d entries", got)
	}
}

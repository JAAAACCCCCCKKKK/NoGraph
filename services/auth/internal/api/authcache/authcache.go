// Package authcache caches the result of authz's per-request token lookup
// (which user a token belongs to, what it may do, and whether it is still
// live) in Redis, so a burst of requests carrying the same credential does
// not re-run the token-by-hash lookup and the permission join on every one.
//
// Each cached entry is a single Redis sorted set keyed by the token's hash,
// holding five logical fields as members: the owning user, the token's
// granted permissions, a validity flag (may it authenticate), a usability
// flag (is it suspended - see authz.RequireUsable), and an existence flag
// (does the row still exist at all).
//
// Existence is separate from validity because two callers ask different
// questions of the same entry. RequireAuth only wants "may this authenticate",
// for which revoked and deleted are the same answer. auth.handleVerify has to
// tell them apart - a revoked token exists and is refused, a deleted one is
// not there to refuse - so Invalidate and Delete write distinguishable
// tombstones. The set is a plain "bag of
// members" - the score on every member is the same fixed value - so a cache
// hit is one ZRANGE away from every field at once, and revocation (see
// Invalidate) can flip the validity flag with ZREM+ZADD. A hash would be no
// less atomic for this - every single Redis command, HSET included, already
// is - the set is just a natural fit for an unordered bag of string members.
//
// The validity flag is written as the literal member "TRUE" or "FALSE",
// alongside the permission-name members, in the same set. That means a
// permission cannot be named "TRUE" or "FALSE" - it would be indistinguishable
// from the flag once written - so ValidPermissionName rejects both, and Set
// refuses to cache a permission set that contains one rather than silently
// mis-storing it.
//
// The usability and existence flags are written with "usable:" and "exists:"
// prefixes rather than as bare sentinels, so they need no reservation of their
// own: no permission name can collide with them unless it contains a colon,
// which is already true of the "user:" and "token:" members.
//
// The package is nil-safe throughout: a Cache built with a nil client (i.e.
// REDIS_URL unset, see internal/config) makes every Get a miss and every
// Set/Invalidate a no-op, so callers never need to branch on whether Redis is
// configured. A nil *Cache behaves the same way.
package authcache

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

// keyPrefix namespaces cache keys in the shared Redis keyspace.
const keyPrefix = "authcache:token:"

// memberScore is written on every member of the set. Its value carries no
// meaning - membership is what matters here, not order - it exists only
// because ZADD requires one.
const memberScore = 0

// The two member values that mean something other than "this token holds a
// permission by this name". See the package doc for why this makes them
// reserved.
const (
	validTrue  = "TRUE"
	validFalse = "FALSE"
)

const (
	userPrefix  = "user:"
	tokenPrefix = "token:"
	// usablePrefix carries the suspension flag. Note it does not collide with
	// userPrefix - "usable:" and "user:" diverge at the third character.
	usablePrefix = "usable:"
)

// The three values usablePrefix takes. "true" and "false" are the ordinary
// flag, written by Set to mirror whatever the database said at fill time.
// "held" also means unusable, but stickily: only Suspend writes it, and
// setScript refuses to overwrite it, so a fill that raced a suspension cannot
// undo it. Keeping that distinct from a plain "false" is what lets an ordinary
// Set of an already-suspended token still be replaced by a later one.
const (
	usableTrue  = usablePrefix + "true"
	usableFalse = usablePrefix + "false"
	usableHeld  = usablePrefix + "held"
)

// existsFalse marks a hash whose token row is gone. There is deliberately no
// "exists:true" counterpart: an entry without this member describes a token
// that still exists, which keeps every pre-existing entry reading correctly
// and keeps the dangerous claim - "this token is still there" - the one that
// has to be written rather than assumed.
const existsFalse = "exists:false"

// redisTimeout bounds every call to Redis, so an unreachable or slow cache
// degrades to "treat as a miss" / "skip the write" rather than stalling the
// request that triggered it.
const redisTimeout = 200 * time.Millisecond

// ValidPermissionName reports whether name is safe to store as a permission
// member of a cache entry: non-empty, and not one of the reserved
// valid-flag sentinels "TRUE" / "FALSE". Lowercase "true"/"false" (or any
// mixed case) are unaffected - only the exact all-caps sentinels collide.
func ValidPermissionName(name string) bool {
	return name != "" && name != validTrue && name != validFalse
}

// Entry is a cached authentication result for one token.
type Entry struct {
	TokenID uuid.UUID
	UserID  uuid.UUID
	// Permissions is always non-nil, matching authz.TokenPermissions.
	Permissions map[string]bool
	// Valid mirrors APIToken.IsUsable() at the time the entry was written -
	// false once the token has been revoked or deleted. A cache hit with
	// Valid == false must be trusted and rejected without consulting the
	// database, since Invalidate is what keeps it in sync with revocation.
	Valid bool
	// Usable mirrors APIToken.IsUsable() - false once the token is suspended
	// or revoked. RequireAuth reaches it only when Valid is true, since a
	// token that cannot authenticate never reaches a usability check, but
	// handleVerify reads it on a revoked entry too and Invalidate keeps it
	// truthful there.
	Usable bool
	// Deleted marks a hash whose row was hard deleted - the one case a caller
	// must not report as a refusal, because there is nothing there to refuse.
	// False for everything else, including revoked tokens, whose rows survive
	// as tombstones.
	//
	// Phrased as the negative on purpose. A zero Entry must not claim a token
	// still exists any more than it must claim one is valid, and every field
	// here reads as "nothing special is true of this token" when unset.
	Deleted bool
}

// Cache reads and writes cached token lookups. The zero value, and a Cache
// built with a nil Client, are both valid and behave as an always-miss,
// no-op cache - see the package doc.
type Cache struct {
	Client redis.Cmdable
	// TTL bounds how long a positive lookup is trusted before the next
	// request re-verifies it against the database. It is not how revocation
	// is enforced - Invalidate updates the cached entry immediately instead
	// of waiting for it - so this only trades staleness of a *live* token's
	// permissions (which never actually change post-mint - see
	// TokenPermission) against database load, not correctness of revocation.
	TTL time.Duration
}

// New builds a Cache. client may be nil, in which case the cache is
// permanently disabled. ttl <= 0 uses a 60-second default.
func New(client redis.Cmdable, ttl time.Duration) *Cache {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &Cache{Client: client, TTL: ttl}
}

func (c *Cache) enabled() bool {
	return c != nil && c.Client != nil
}

// Get looks up tokenHash's cached entry. ok is false on a cache miss,
// whether because nothing is cached, the entry expired, Redis is
// unreachable, or the cached data was unparsable - every one of those must
// fall back to the database rather than be trusted, so none is distinguished
// from the others for the caller. The metrics tell them apart (see
// metrics.TokenCacheLookups); a disabled cache is not counted, having no
// lookups to count.
func (c *Cache) Get(ctx context.Context, tokenHash string) (entry Entry, ok bool) {
	if !c.enabled() {
		return Entry{}, false
	}
	entry, result := c.get(ctx, tokenHash)
	lookups[result].Inc()
	return entry, result == resultHit
}

// The results of a lookup in the Redis cache, as metrics label them: an entry
// that could be trusted, none at all, or one that could not be read.
const (
	resultHit   = "hit"
	resultMiss  = "miss"
	resultError = "error"
)

var lookups = map[string]prometheus.Counter{
	resultHit:   metrics.TokenCacheLookups.WithLabelValues("redis", resultHit),
	resultMiss:  metrics.TokenCacheLookups.WithLabelValues("redis", resultMiss),
	resultError: metrics.TokenCacheLookups.WithLabelValues("redis", resultError),
}

// get is Get's lookup, saying which result it came to.
func (c *Cache) get(ctx context.Context, tokenHash string) (entry Entry, result string) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	members, err := c.Client.ZRange(ctx, keyPrefix+tokenHash, 0, -1).Result()
	if err != nil {
		log.Printf("authcache: redis unavailable, treating as cache miss: %v", err)
		return Entry{}, resultError
	}
	if len(members) == 0 {
		return Entry{}, resultMiss
	}

	entry = Entry{Permissions: make(map[string]bool)}
	sawValid, sawUsable := false, false
	for _, m := range members {
		switch {
		case m == validTrue:
			entry.Valid, sawValid = true, true
		case m == validFalse:
			entry.Valid, sawValid = false, true
		case m == usableTrue:
			entry.Usable, sawUsable = true, true
		case m == usableFalse, m == usableHeld:
			entry.Usable, sawUsable = false, true
		case m == existsFalse:
			entry.Deleted = true
		case strings.HasPrefix(m, userPrefix):
			id, err := uuid.Parse(strings.TrimPrefix(m, userPrefix))
			if err != nil {
				log.Printf("authcache: malformed user member %q, treating as cache miss", m)
				return Entry{}, resultError
			}
			entry.UserID = id
		case strings.HasPrefix(m, tokenPrefix):
			id, err := uuid.Parse(strings.TrimPrefix(m, tokenPrefix))
			if err != nil {
				log.Printf("authcache: malformed token member %q, treating as cache miss", m)
				return Entry{}, resultError
			}
			entry.TokenID = id
		default:
			entry.Permissions[m] = true
		}
	}
	// A half-written entry (the Del+ZAdd+Expire pipeline in Set/Invalidate
	// partially failed) must not be trusted as either valid or invalid.
	if !sawValid {
		log.Printf("authcache: cache entry for a token is missing its valid flag, treating as cache miss")
		return Entry{}, resultError
	}
	// The usability flag is required only on a live entry. Invalidate's
	// tombstones hold nothing but the FALSE sentinel by design, and demanding
	// a usable member from them would turn every tombstone into a cache miss -
	// throwing away the one thing a tombstone exists to do, which is reject a
	// revoked token without touching the database.
	if entry.Valid && !sawUsable {
		log.Printf("authcache: live cache entry is missing its usable flag, treating as cache miss")
		return Entry{}, resultError
	}
	return entry, resultHit
}

// setScript performs Set's fill atomically, refusing to write if the key
// already carries the FALSE sentinel: a revocation (see Invalidate) that
// landed while the database read behind this fill was still in flight must
// win over the stale "valid" result that read produced, or the cache would
// serve a revoked credential as valid until its TTL lapses. Without this
// check, a plain DEL+ZADD - the two racing to the same key in either order -
// cannot tell a fill that started before the revocation from one that
// started after it.
//
// The usable:held member is refused for the same reason, and needs it just as
// much: a suspension (see Suspend) racing a fill would otherwise be undone by
// that fill's stale usable:true, leaving a suspended token exercising its full
// powers until the TTL lapsed. Only Suspend writes that member - an ordinary
// fill of an already-suspended token writes the non-sticky usable:false - so
// this refuses stale writes without making every such entry permanent.
//
// Deletion needs no condition of its own: Delete writes FALSE alongside its
// exists:false member precisely so the check above covers it, which is the
// strongest version of the same reason - the row is gone, so a fill can only
// ever be describing a stale read.
//
// KEYS[1] = cache key
// ARGV[1] = TTL in seconds
// ARGV[2:] = every member to write (see Set)
var setScript = redis.NewScript(`
local key = KEYS[1]
local ttl = tonumber(ARGV[1])
if redis.call('ZSCORE', key, 'FALSE') or redis.call('ZSCORE', key, 'usable:held') then
	return 0
end
redis.call('DEL', key)
for i = 2, #ARGV do
	redis.call('ZADD', key, 0, ARGV[i])
end
redis.call('EXPIRE', key, ttl)
return 1
`)

// Set writes entry as tokenHash's cached result, replacing whatever was
// there, with the cache's configured TTL - unless the entry was already
// invalidated, in which case the write is refused (see setScript). It is
// best-effort: a write failure is logged, not returned, since the caller
// already has what it needs from the database and must not fail the request
// over a cache-population miss.
//
// It refuses to overwrite an entry already carrying the FALSE sentinel - see
// setScript - so a fill racing a concurrent Invalidate cannot resurrect a
// revoked credential.
//
// Any permission name that fails ValidPermissionName is dropped from what is
// written and logged loudly - it should never happen, since it means the
// permission catalog itself now contains a reserved name - rather than
// silently corrupting the cached entry's valid flag.
func (c *Cache) Set(ctx context.Context, tokenHash string, entry Entry) {
	if !c.enabled() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	members := make([]string, 0, len(entry.Permissions)+4)
	members = append(members,
		tokenPrefix+entry.TokenID.String(),
		userPrefix+entry.UserID.String(),
		validMember(entry.Valid),
		usableMember(entry.Usable),
	)
	// Only the negative is ever written; its absence means the row is there.
	// Set is always called with a row in hand, so this is here for
	// completeness rather than because any caller passes it - Delete is what
	// records a deletion.
	if entry.Deleted {
		members = append(members, existsFalse)
	}
	for name := range entry.Permissions {
		if !ValidPermissionName(name) {
			log.Printf("authcache: refusing to cache reserved/invalid permission name %q", name)
			continue
		}
		members = append(members, name)
	}

	key := keyPrefix + tokenHash
	args := make([]interface{}, 0, len(members)+1)
	args = append(args, int64(c.TTL.Seconds()))
	for _, m := range members {
		args = append(args, m)
	}
	if err := setScript.Run(ctx, c.Client, []string{key}, args...).Err(); err != nil {
		log.Printf("authcache: writing cache entry: %v", err)
	}
}

// Invalidate flips a cached entry's valid flag to FALSE immediately, without
// waiting for Set's TTL to lapse - this is what makes revocation
// (internal/api/auth's handleRevokeToken) take effect on the very next
// request even though the token was already cached as valid.
//
// This is revocation's tombstone specifically: the row survives, so the entry
// keeps saying the token exists, and everything else it holds - the token ID
// and permissions - is left in place for auth.handleVerify to answer from.
// Deletion is Delete, which says the opposite.
//
// The usable flag is pulled down with the valid flag. A revoked token is not
// usable either, and leaving a stale usable:true behind would have handleVerify
// reporting a revoked credential as usable off an otherwise correct entry.
//
// It works whether or not the token was cached yet: if this is the first
// write for the key, it creates a tombstone holding only the flags, which is
// enough for Get to report the token invalid without the caller ever having
// to reconstruct the rest of the entry. Best-effort, like Set - if Redis is
// unreachable, Get will fail open to a cache miss too, and the database
// (already updated by the caller before Invalidate runs) remains the source
// of truth.
func (c *Cache) Invalidate(ctx context.Context, tokenHash string) {
	if !c.enabled() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	key := keyPrefix + tokenHash
	pipe := c.Client.TxPipeline()
	pipe.ZRem(ctx, key, validTrue, usableTrue, usableHeld)
	pipe.ZAdd(ctx, key,
		redis.Z{Score: memberScore, Member: validFalse},
		redis.Z{Score: memberScore, Member: usableFalse},
	)
	pipe.Expire(ctx, key, c.TTL)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("authcache: invalidating cache entry: %v", err)
	}
}

// Delete records that a hash has no token at all, because the row was hard
// deleted (internal/api/auth's handleDeleteToken and handleRecoveryDeleteToken).
//
// The difference from Invalidate is the whole reason both exist. Both stop the
// token authenticating, and RequireAuth cannot tell them apart or care. But a
// revoked token still exists and is refused, while a deleted one is simply not
// there, and auth.handleVerify answers those with different status codes - so
// the cache has to remember which happened.
//
// Everything else in the entry is dropped rather than kept: there is no row
// left for any of it to describe, and an identity left lying around is worth
// less than the certainty that nothing stale survives. setScript refuses to
// overwrite this member, so a fill already in flight cannot resurrect the
// entry. Best-effort, like Set and Invalidate.
func (c *Cache) Delete(ctx context.Context, tokenHash string) {
	if !c.enabled() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	key := keyPrefix + tokenHash
	pipe := c.Client.TxPipeline()
	pipe.Del(ctx, key)
	pipe.ZAdd(ctx, key,
		redis.Z{Score: memberScore, Member: validFalse},
		redis.Z{Score: memberScore, Member: usableFalse},
		redis.Z{Score: memberScore, Member: existsFalse},
	)
	pipe.Expire(ctx, key, c.TTL)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("authcache: recording a deleted token: %v", err)
	}
}

// suspendScript stickily flips a cached entry's usability flag, but only if
// the entry exists.
//
// The existence check is what keeps this from leaving a stub behind. A
// tombstone built from nothing is useful for Invalidate - it rejects a revoked
// token with no database read - but a lone usable:held member is not: Get
// would reject it as missing its valid flag and fall back to the database
// anyway, while setScript would refuse every fill for a whole TTL. Nothing
// cached means nothing stale to correct, and the next fill reads the
// suspension straight from the database.
//
// KEYS[1] = cache key
// ARGV[1] = TTL in seconds
var suspendScript = redis.NewScript(`
local key = KEYS[1]
if redis.call('EXISTS', key) == 0 then
	return 0
end
redis.call('ZREM', key, 'usable:true')
redis.call('ZREM', key, 'usable:false')
redis.call('ZADD', key, 0, 'usable:held')
redis.call('EXPIRE', key, tonumber(ARGV[1]))
return 1
`)

// Suspend marks a cached entry unusable without touching its validity, so a
// suspended token keeps authenticating - which is the whole point of
// suspension, see authz.RequireUsable - while losing the powers behind that
// middleware on its very next request rather than after the TTL.
//
// This is the suspension counterpart to Invalidate, and Forget is what undoes
// it. Best-effort, like every write here.
func (c *Cache) Suspend(ctx context.Context, tokenHash string) {
	if !c.enabled() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	if err := suspendScript.Run(ctx, c.Client,
		[]string{keyPrefix + tokenHash}, int64(c.TTL.Seconds())).Err(); err != nil {
		log.Printf("authcache: suspending cache entry: %v", err)
	}
}

// Forget removes tokenHash's cached entry outright, so the next request
// rebuilds it from the database.
//
// This is what undoes Suspend, and the difference from Invalidate matters:
// both leave a sticky member that Set deliberately refuses to overwrite (see
// setScript), which is exactly right while the hold lasts and exactly wrong
// once it is lifted - a token whose suspension has just been cleared must get
// its powers back now rather than after the TTL lapses. Deleting the key
// leaves nothing for Set to refuse.
//
// Only ever call this where the database already says the token is live
// again; deleting the entry for a token that is still suspended or revoked
// would let the next request re-cache it as usable. Best-effort, like Set and
// Invalidate: a failure is logged and the database remains the source of
// truth.
func (c *Cache) Forget(ctx context.Context, tokenHash string) {
	if !c.enabled() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	if err := c.Client.Del(ctx, keyPrefix+tokenHash).Err(); err != nil {
		log.Printf("authcache: forgetting cache entry: %v", err)
	}
}

func validMember(valid bool) string {
	if valid {
		return validTrue
	}
	return validFalse
}

func usableMember(usable bool) string {
	if usable {
		return usableTrue
	}
	return usableFalse
}

package ratelimit

import (
	"context"
	"log"
	"strconv"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/redis/go-redis/v9"
)

// keyPrefix namespaces rate-limit keys in the shared Redis keyspace so they
// can't collide with unrelated data another part of the app might store
// there.
const keyPrefix = "forum:ratelimit:"

// tokenBucketScript implements a continuous token-bucket algorithm
// atomically inside Redis so concurrent requests for the same key across
// every replica see one consistent bucket. It reads the bucket's state,
// refills it for elapsed time, and (if a token is available) debits one, all
// in a single round trip - no separate GET/SET race window.
//
// KEYS[1] = bucket key
// ARGV[1] = requests per second (rate)
// ARGV[2] = burst (bucket capacity)
// ARGV[3] = idle TTL in seconds, for expiring buckets nobody has touched
//
// Returns {allowed (0/1), retry_after_seconds (string, for float precision)}.
var tokenBucketScript = redis.NewScript(`
local key = KEYS[1]
local rate = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])

local time_parts = redis.call('TIME')
local now = tonumber(time_parts[1]) + tonumber(time_parts[2]) / 1000000

local data = redis.call('HMGET', key, 'tokens', 'timestamp')
local tokens = tonumber(data[1])
local last = tonumber(data[2])
if tokens == nil then
	tokens = burst
	last = now
end

local elapsed = now - last
if elapsed < 0 then
	elapsed = 0
end
tokens = math.min(burst, tokens + elapsed * rate)

local allowed = 0
local retry_after = 0
if tokens >= 1 then
	tokens = tokens - 1
	allowed = 1
else
	retry_after = (1 - tokens) / rate
end

redis.call('HSET', key, 'tokens', tostring(tokens), 'timestamp', tostring(now))
redis.call('EXPIRE', key, ttl)

return {allowed, tostring(retry_after)}
`)

// redisStore keeps bucket state in Redis (via tokenBucketScript), so a key's
// budget is enforced consistently across every replica of this service.
// Eviction of idle keys is handled by Redis's own key TTL rather than a
// sweep goroutine.
type redisStore struct {
	client redis.Cmdable
	cfg    Config
}

func newRedisStore(client redis.Cmdable, cfg Config) *redisStore {
	return &redisStore{client: client, cfg: cfg}
}

// allow reports whether the request for key may proceed, evaluating the
// token bucket in Redis. If Redis is unreachable or errors, it fails open
// (allows the request) rather than making Redis a hard dependency for
// serving traffic - a rate limiter that is down should not become an outage.
func (s *redisStore) allow(key string) (bool, time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	ttlSeconds := int(s.cfg.IdleTTL.Seconds())
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}

	res, err := tokenBucketScript.Run(ctx, s.client, []string{keyPrefix + key},
		s.cfg.RequestsPerSecond, s.cfg.Burst, ttlSeconds).Slice()
	if err != nil {
		log.Printf("ratelimit: redis unavailable, failing open: %v", err)
		metrics.RateLimitErrors.WithLabelValues(s.cfg.scopeLabel()).Inc()
		return true, 0
	}

	allowed := res[0].(int64) == 1
	retrySeconds, err := strconv.ParseFloat(res[1].(string), 64)
	if err != nil {
		log.Printf("ratelimit: unexpected redis script result, failing open: %v", err)
		metrics.RateLimitErrors.WithLabelValues(s.cfg.scopeLabel()).Inc()
		return true, 0
	}
	return allowed, time.Duration(retrySeconds * float64(time.Second))
}

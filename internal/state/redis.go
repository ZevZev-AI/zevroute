package state

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
)

// Redis is the shared StateStore. Window quotas are shared across replicas
// and fail closed (a store error makes the quota unavailable, never
// overspent). Concurrency stays per instance. It also implements
// breaker.Store for state: shared breakers.
type Redis struct {
	c       redis.UniversalClient
	prefix  string
	timeout time.Duration
	local   *Local
	// OnError is called for every store error (metrics).
	OnError func(op string, err error)
}

// RedisOptions configure the store.
type RedisOptions struct {
	// Prefix namespaces every key (default "zevroute:").
	Prefix string
	// Timeout bounds each call (default 200ms).
	Timeout time.Duration
}

// NewRedis wraps a client.
func NewRedis(c redis.UniversalClient, o RedisOptions) *Redis {
	if o.Prefix == "" {
		o.Prefix = "zevroute:"
	}
	if o.Timeout <= 0 {
		o.Timeout = 200 * time.Millisecond
	}
	return &Redis{c: c, prefix: o.Prefix, timeout: o.Timeout, local: NewLocal()}
}

// OpenRedis connects using a redis:// or rediss:// URL.
func OpenRedis(url string, o RedisOptions) (*Redis, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, err
	}
	return NewRedis(redis.NewClient(opt), o), nil
}

// Ping checks connectivity.
func (r *Redis) Ping(ctx context.Context) error { return r.c.Ping(ctx).Err() }

// Close closes the client.
func (r *Redis) Close() error { return r.c.Close() }

func (r *Redis) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), r.timeout)
}

func (r *Redis) fail(op string, err error) error {
	if err != nil && r.OnError != nil {
		r.OnError(op, err)
	}
	return err
}

var reserveScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[2]) end
if n > tonumber(ARGV[1]) then
  redis.call('DECR', KEYS[1])
  return 0
end
return 1`)

var releaseScript = redis.NewScript(`
local n = tonumber(redis.call('GET', KEYS[1]) or '0')
if n > 0 then redis.call('DECR', KEYS[1]) end
return 1`)

// ReserveWindow implements Store with a fixed UTC-aligned window shared by
// all replicas.
func (r *Redis) ReserveWindow(key string, limit int, window time.Duration, now time.Time) (func(), bool, error) {
	start := now.UTC().Truncate(window)
	k := r.prefix + "q:" + key + ":" + strconv.FormatInt(start.UnixMilli(), 10)
	// Keep the counter a little past the window so late releases are safe.
	ttl := window + time.Minute
	ctx, cancel := r.ctx()
	defer cancel()
	n, err := reserveScript.Run(ctx, r.c, []string{k}, limit, ttl.Milliseconds()).Int()
	if err != nil {
		return func() {}, false, r.fail("quota_reserve", err)
	}
	if n != 1 {
		return func() {}, false, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			ctx, cancel := r.ctx()
			defer cancel()
			_ = r.fail("quota_release", releaseScript.Run(ctx, r.c, []string{k}).Err())
		})
	}, true, nil
}

// AcquireConcurrency implements Store; concurrency is bounded per instance.
func (r *Redis) AcquireConcurrency(key string, limit int) (func(), bool) {
	return r.local.AcquireConcurrency(key, limit)
}

func (r *Redis) brKey(name string) string { return r.prefix + "br:{" + name + "}" }

// LoadBreaker implements breaker.Store.
func (r *Redis) LoadBreaker(ctx context.Context, name string) (breaker.Data, bool, error) {
	var d breaker.Data
	raw, err := r.c.HGet(ctx, r.brKey(name), "data").Bytes()
	if errors.Is(err, redis.Nil) {
		return d, false, nil
	}
	if err != nil {
		return d, false, r.fail("breaker_load", err)
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, false, r.fail("breaker_load", err)
	}
	return d, true, nil
}

var casScript = redis.NewScript(`
local g = redis.call('HGET', KEYS[1], 'gen') or '0'
if g ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'gen', ARGV[2], 'data', ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[4])
return 1`)

// breakerTTL lets idle breaker state expire (a week without transitions).
const breakerTTL = 7 * 24 * time.Hour

// CASBreaker implements breaker.Store.
func (r *Redis) CASBreaker(ctx context.Context, name string, expectGen uint64, d breaker.Data) (bool, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return false, err
	}
	n, err := casScript.Run(ctx, r.c, []string{r.brKey(name)},
		strconv.FormatUint(expectGen, 10), strconv.FormatUint(d.Gen, 10), raw, breakerTTL.Milliseconds()).Int()
	if err != nil {
		return false, r.fail("breaker_cas", err)
	}
	return n == 1, nil
}

func (r *Redis) genKey(name string, gen uint64) string {
	return r.brKey(name) + ":g" + strconv.FormatUint(gen, 10)
}

// AddBreakerSample implements breaker.Store.
func (r *Redis) AddBreakerSample(ctx context.Context, name string, gen uint64, bucketMS int64, ok bool, ttl time.Duration) error {
	field := "f"
	if ok {
		field = "s"
	}
	g := r.genKey(name, gen)
	w := g + ":w" + strconv.FormatInt(bucketMS, 10)
	pipe := r.c.TxPipeline()
	pipe.HIncrBy(ctx, w, field, 1)
	pipe.PExpire(ctx, w, ttl)
	pipe.HIncrBy(ctx, g+":t", field, 1)
	pipe.PExpire(ctx, g+":t", ttl)
	_, err := pipe.Exec(ctx)
	return r.fail("breaker_sample", err)
}

// BreakerCounts implements breaker.Store.
func (r *Redis) BreakerCounts(ctx context.Context, name string, gen uint64, bucketsMS []int64) (winOK, winFail, genOK, genFail int, err error) {
	g := r.genKey(name, gen)
	pipe := r.c.Pipeline()
	cmds := make([]*redis.SliceCmd, 0, len(bucketsMS)+1)
	for _, b := range bucketsMS {
		cmds = append(cmds, pipe.HMGet(ctx, g+":w"+strconv.FormatInt(b, 10), "s", "f"))
	}
	cmds = append(cmds, pipe.HMGet(ctx, g+":t", "s", "f"))
	if _, err = pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return 0, 0, 0, 0, r.fail("breaker_counts", err)
	}
	num := func(v any) int {
		s, _ := v.(string)
		n, _ := strconv.Atoi(s)
		return n
	}
	for i, c := range cmds {
		vals := c.Val()
		if len(vals) != 2 {
			continue
		}
		if i == len(cmds)-1 {
			genOK, genFail = num(vals[0]), num(vals[1])
		} else {
			winOK += num(vals[0])
			winFail += num(vals[1])
		}
	}
	return winOK, winFail, genOK, genFail, nil
}

// TryBreakerProbe implements breaker.Store.
func (r *Redis) TryBreakerProbe(ctx context.Context, name string, gen uint64, ttl time.Duration) (bool, error) {
	ok, err := r.c.SetNX(ctx, r.genKey(name, gen)+":probe", 1, ttl).Result()
	if err != nil {
		return false, r.fail("breaker_probe", err)
	}
	return ok, nil
}

// ReleaseBreakerProbe implements breaker.Store.
func (r *Redis) ReleaseBreakerProbe(ctx context.Context, name string, gen uint64) error {
	return r.fail("breaker_probe_release", r.c.Del(ctx, r.genKey(name, gen)+":probe").Err())
}

var _ breaker.Store = (*Redis)(nil)
var _ Store = (*Redis)(nil)

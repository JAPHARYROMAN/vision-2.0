package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisCache stores manifests in Redis or Valkey as JSON with a TTL.
type RedisCache struct{ c *redis.Client }

// NewRedisCache connects using a redis:// URL and checks the connection.
func NewRedisCache(ctx context.Context, rawURL string) (*RedisCache, error) {
	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("resolver: redis url: %w", err)
	}
	c := redis.NewClient(opts)
	if err := c.Ping(ctx).Err(); err != nil {
		c.Close()
		return nil, fmt.Errorf("resolver: redis ping: %w", err)
	}
	return &RedisCache{c: c}, nil
}

// Close closes the connection pool.
func (rc *RedisCache) Close() error { return rc.c.Close() }

// Get returns the manifest and its remaining TTL.
func (rc *RedisCache) Get(ctx context.Context, key string) (Manifest, time.Duration, bool, error) {
	pipe := rc.c.Pipeline()
	get := pipe.Get(ctx, key)
	ttl := pipe.PTTL(ctx, key)
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return Manifest{}, 0, false, err
	}
	raw, err := get.Bytes()
	if errors.Is(err, redis.Nil) {
		return Manifest{}, 0, false, nil
	}
	if err != nil {
		return Manifest{}, 0, false, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, 0, false, fmt.Errorf("resolver: decode cached manifest: %w", err)
	}
	return m, ttl.Val(), true, nil
}

// Set stores a manifest for ttl.
func (rc *RedisCache) Set(ctx context.Context, key string, m Manifest, ttl time.Duration) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return rc.c.Set(ctx, key, raw, ttl).Err()
}

// MemoryCache is an in-process Cache for tests and single-node development
// without Redis.
type MemoryCache struct {
	mu  sync.Mutex
	m   map[string]memEntry
	now func() time.Time
}

type memEntry struct {
	m       Manifest
	expires time.Time
}

// NewMemoryCache returns an empty MemoryCache.
func NewMemoryCache() *MemoryCache {
	return &MemoryCache{m: make(map[string]memEntry), now: time.Now}
}

func (mc *MemoryCache) Get(_ context.Context, key string) (Manifest, time.Duration, bool, error) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	e, ok := mc.m[key]
	if !ok {
		return Manifest{}, 0, false, nil
	}
	left := e.expires.Sub(mc.now())
	if left <= 0 {
		delete(mc.m, key)
		return Manifest{}, 0, false, nil
	}
	return e.m, left, true, nil
}

func (mc *MemoryCache) Set(_ context.Context, key string, m Manifest, ttl time.Duration) error {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.m[key] = memEntry{m: m, expires: mc.now().Add(ttl)}
	return nil
}

// Invalidator is implemented by caches that can drop every region's manifest
// for a work, used when routes are purged or removed.
type Invalidator interface {
	InvalidateWork(ctx context.Context, workID string) error
}

// InvalidateWork deletes all cached manifests for workID.
func (rc *RedisCache) InvalidateWork(ctx context.Context, workID string) error {
	iter := rc.c.Scan(ctx, 0, cacheKey(workID, "*"), 100).Iterator()
	var keys []string
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return err
	}
	if len(keys) == 0 {
		return nil
	}
	return rc.c.Del(ctx, keys...).Err()
}

// InvalidateWork deletes all cached manifests for workID.
func (mc *MemoryCache) InvalidateWork(_ context.Context, workID string) error {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	prefix := cacheKey(workID, "")
	for k := range mc.m {
		if strings.HasPrefix(k, prefix) {
			delete(mc.m, k)
		}
	}
	return nil
}

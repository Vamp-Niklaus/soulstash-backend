package rediscache

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// Cache wraps go-redis with short timeouts and async writes so L2 caching never slows down API responses.
type Cache struct {
	client *redis.Client
	logger *slog.Logger
}

func New(redisURL string, logger *slog.Logger) *Cache {
	if redisURL == "" {
		return nil
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		if logger != nil {
			logger.Warn("Invalid REDIS_URL; running with in-memory cache only", slog.String("error", err.Error()))
		}
		return nil
	}
	opt.DialTimeout = 3 * time.Second
	opt.ReadTimeout = 1500 * time.Millisecond
	opt.WriteTimeout = 1500 * time.Millisecond

	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		if logger != nil {
			logger.Warn("Redis ping failed; running with in-memory cache only", slog.String("error", err.Error()))
		}
		_ = client.Close()
		return nil
	}
	if logger != nil {
		logger.Info("Redis L2 cache connected")
	}
	return &Cache{client: client, logger: logger}
}

func (c *Cache) GetBytes(ctx context.Context, key string) ([]byte, bool) {
	if c == nil || c.client == nil {
		return nil, false
	}
	rctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	val, err := c.client.Get(rctx, key).Bytes()
	if err != nil || len(val) == 0 {
		return nil, false
	}
	return val, true
}

func (c *Cache) SetBytesAsync(key string, val []byte, ttl time.Duration) {
	if c == nil || c.client == nil || len(val) == 0 {
		return
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.client.Set(ctx, key, cp, ttl).Err()
	}()
}

func (c *Cache) GetJSON(ctx context.Context, key string, dest any) bool {
	raw, ok := c.GetBytes(ctx, key)
	if !ok {
		return false
	}
	return json.Unmarshal(raw, dest) == nil
}

func (c *Cache) SetJSONAsync(key string, val any, ttl time.Duration) {
	if c == nil || c.client == nil || val == nil {
		return
	}
	raw, err := json.Marshal(val)
	if err != nil || len(raw) == 0 {
		return
	}
	c.SetBytesAsync(key, raw, ttl)
}

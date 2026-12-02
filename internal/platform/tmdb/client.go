package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"soulstash/internal/platform/rediscache"
)

type Client interface {
	Get(ctx context.Context, endpoint string, queryParams map[string]string) (map[string]any, error)
	GetRaw(ctx context.Context, endpoint string, queryParams map[string]string) ([]byte, error)
}

type RedisAwareClient interface {
	Client
	SetRedisCache(rc *rediscache.Cache)
}

type cacheEntry struct {
	data      []byte
	expiresAt time.Time
}

type tmdbClient struct {
	baseURL     string
	bearerToken string
	httpClient  *http.Client
	cacheMu     sync.RWMutex
	cache       map[string]cacheEntry
	redisCache  *rediscache.Cache
}

func (c *tmdbClient) SetRedisCache(rc *rediscache.Cache) {
	c.redisCache = rc
}

func NewClient(baseURL, bearerToken string) Client {
	cleanURL := strings.TrimRight(baseURL, "/")
	cleanURL = strings.ReplaceAll(cleanURL, "api.themoviedb.org", "api.tmdb.org")
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 50,
		IdleConnTimeout:     90 * time.Second,
	}
	return &tmdbClient{
		baseURL:     cleanURL,
		bearerToken: bearerToken,
		httpClient: &http.Client{
			Timeout:   15 * time.Second,
			Transport: transport,
		},
		cache: make(map[string]cacheEntry),
	}
}

func cacheTTLForEndpoint(endpoint string) time.Duration {
	if strings.HasPrefix(endpoint, "/3/search/") {
		return 5 * time.Minute
	}
	return 15 * time.Minute
}

func buildCacheKey(endpoint string, queryParams map[string]string) string {
	if len(queryParams) == 0 {
		return endpoint
	}
	keys := make([]string, 0, len(queryParams))
	for k, v := range queryParams {
		if v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(endpoint)
	b.WriteByte('?')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(queryParams[k])
	}
	return b.String()
}

func (c *tmdbClient) Get(ctx context.Context, endpoint string, queryParams map[string]string) (map[string]any, error) {
	data, err := c.GetRaw(ctx, endpoint, queryParams)
	if err != nil {
		return nil, err
	}
	var res map[string]any
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *tmdbClient) GetRaw(ctx context.Context, endpoint string, queryParams map[string]string) ([]byte, error) {
	cacheKey := buildCacheKey(endpoint, queryParams)
	now := time.Now()
	c.cacheMu.RLock()
	if entry, ok := c.cache[cacheKey]; ok && now.Before(entry.expiresAt) {
		c.cacheMu.RUnlock()
		return entry.data, nil
	}
	c.cacheMu.RUnlock()

	if c.redisCache != nil {
		if raw, ok := c.redisCache.GetBytes(ctx, "tmdb:"+cacheKey); ok {
			ttl := cacheTTLForEndpoint(endpoint)
			c.cacheMu.Lock()
			c.cache[cacheKey] = cacheEntry{data: raw, expiresAt: now.Add(ttl)}
			c.cacheMu.Unlock()
			return raw, nil
		}
	}

	url := fmt.Sprintf("%s%s", c.baseURL, endpoint)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	for k, v := range queryParams {
		if v != "" {
			q.Set(k, v)
		}
	}
	req.URL.RawQuery = q.Encode()

	req.Header.Set("Accept", "application/json")
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("TMDB resource not found (404)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("TMDB API error with status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	ttl := cacheTTLForEndpoint(endpoint)
	c.cacheMu.Lock()
	if len(c.cache) > 2500 {
		for k, v := range c.cache {
			if now.After(v.expiresAt) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) > 2500 {
			c.cache = make(map[string]cacheEntry)
		}
	}
	c.cache[cacheKey] = cacheEntry{data: body, expiresAt: now.Add(ttl)}
	c.cacheMu.Unlock()

	if c.redisCache != nil {
		c.redisCache.SetBytesAsync("tmdb:"+cacheKey, body, ttl)
	}

	return body, nil
}

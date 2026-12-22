/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    cache.go
 * @Brief     :    LRU cache for search results and LLM responses.
 *                  Part of Phase 2 Week 15-16 Performance Optimization (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Cache Implementation
 *------------------------------------------------------------------------------
 */

package agentcommon

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// CacheEntry represents a cached item
type CacheEntry struct {
	Key       string
	Value     any
	CreatedAt time.Time
	ExpiresAt time.Time
	Hits      int
}

// LRUCache is a thread-safe LRU cache implementation
type LRUCache struct {
	mu       sync.RWMutex
	maxItems int
	ttl      time.Duration
	items    map[string]*list.Element
	lruList  *list.List
}

// lruEntry wraps cache entry for list storage
type lruEntry struct {
	key   string
	value *CacheEntry
}

// NewLRUCache creates a new LRU cache
func NewLRUCache(maxItems int, ttl time.Duration) *LRUCache {
	cache := &LRUCache{
		maxItems: maxItems,
		ttl:      ttl,
		items:    make(map[string]*list.Element),
		lruList:  list.New(),
	}

	// Start cleanup goroutine
	go cache.cleanupLoop()

	return cache
}

// Get retrieves a value from cache
func (c *LRUCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, exists := c.items[key]
	if !exists {
		return nil, false
	}

	entry := elem.Value.(*lruEntry)

	// Check expiration
	if entry.value.ExpiresAt.Before(time.Now()) {
		c.removeElement(elem)
		return nil, false
	}

	// Move to front (most recently used)
	c.lruList.MoveToFront(elem)
	entry.value.Hits++

	return entry.value.Value, true
}

// Put stores a value in cache
func (c *LRUCache) Put(key string, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Check if exists
	if elem, exists := c.items[key]; exists {
		entry := elem.Value.(*lruEntry)
		entry.value.Value = value
		entry.value.CreatedAt = time.Now()
		entry.value.ExpiresAt = time.Now().Add(c.ttl)
		c.lruList.MoveToFront(elem)
		return
	}

	// Evict oldest if at capacity
	if c.lruList.Len() >= c.maxItems {
		c.evictOldest()
	}

	// Add new entry
	entry := &CacheEntry{
		Key:       key,
		Value:     value,
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(c.ttl),
		Hits:      0,
	}

	elem := c.lruList.PushFront(&lruEntry{key: key, value: entry})
	c.items[key] = elem
}

// Delete removes a key from cache
func (c *LRUCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, exists := c.items[key]; exists {
		c.removeElement(elem)
	}
}

// Invalidate removes all entries matching a pattern
func (c *LRUCache) Invalidate(pattern string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var toRemove []*list.Element
	for key, elem := range c.items {
		if strings.Contains(key, pattern) {
			toRemove = append(toRemove, elem)
		}
	}

	for _, elem := range toRemove {
		c.removeElement(elem)
	}
}

// Clear removes all entries
func (c *LRUCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.items = make(map[string]*list.Element)
	c.lruList.Init()
}

// Len returns the number of items in cache
func (c *LRUCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lruList.Len()
}

// Stats returns cache statistics
func (c *LRUCache) Stats() (size int, hits int64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	size = c.lruList.Len()
	for _, elem := range c.items {
		entry := elem.Value.(*lruEntry)
		hits += int64(entry.value.Hits)
	}

	return size, hits
}

func (c *LRUCache) removeElement(elem *list.Element) {
	c.lruList.Remove(elem)
	entry := elem.Value.(*lruEntry)
	delete(c.items, entry.key)
}

func (c *LRUCache) evictOldest() {
	elem := c.lruList.Back()
	if elem != nil {
		c.removeElement(elem)
	}
}

func (c *LRUCache) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		c.cleanup()
	}
}

func (c *LRUCache) cleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	var toRemove []*list.Element

	elem := c.lruList.Back()
	for elem != nil {
		entry := elem.Value.(*lruEntry)
		if entry.value.ExpiresAt.Before(now) {
			toRemove = append(toRemove, elem)
		}
		elem = elem.Prev()
	}

	for _, elem := range toRemove {
		c.removeElement(elem)
	}
}

// SearchCache is a specialized cache for search results
type SearchCache struct {
	*LRUCache
}

// NewSearchCache creates a cache for search results
func NewSearchCache() *SearchCache {
	return &SearchCache{
		LRUCache: NewLRUCache(1000, 5*time.Minute),
	}
}

// SearchCacheKey generates a cache key for search queries
func SearchCacheKey(query string, cameraIDs []string, timeRange string) string {
	data := map[string]any{
		"query":      query,
		"cameras":    cameraIDs,
		"time_range": timeRange,
	}

	jsonBytes, _ := json.Marshal(data)
	hash := sha256.Sum256(jsonBytes)
	return fmt.Sprintf("search:%s", hex.EncodeToString(hash[:8]))
}

// LLMResponseCache is a specialized cache for LLM responses
type LLMResponseCache struct {
	*LRUCache
}

// NewLLMResponseCache creates a cache for LLM responses
func NewLLMResponseCache() *LLMResponseCache {
	return &LLMResponseCache{
		LRUCache: NewLRUCache(500, 10*time.Minute),
	}
}

// LLMResponse represents a cached LLM response
type LLMResponse struct {
	Content  string            `json:"content"`
	Tokens   int               `json:"tokens"`
	Model    string            `json:"model"`
	CachedAt time.Time         `json:"cached_at"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// LLMResponseKey generates a cache key for LLM responses
func LLMResponseKey(prompt string, model string, temperature float64) string {
	data := map[string]any{
		"prompt":      prompt,
		"model":       model,
		"temperature": temperature,
	}

	jsonBytes, _ := json.Marshal(data)
	hash := sha256.Sum256(jsonBytes)
	return fmt.Sprintf("llm:%s", hex.EncodeToString(hash[:8]))
}

// Global cache instances
var (
	globalSearchCache      *SearchCache
	globalLLMResponseCache *LLMResponseCache
	once                   sync.Once
)

// GetSearchCache returns the global search cache
func GetSearchCache() *SearchCache {
	once.Do(func() {
		globalSearchCache = NewSearchCache()
	})
	return globalSearchCache
}

// GetLLMResponseCache returns the global LLM response cache
func GetLLMResponseCache() *LLMResponseCache {
	once.Do(func() {
		globalLLMResponseCache = NewLLMResponseCache()
	})
	return globalLLMResponseCache
}

// CacheMiddleware provides caching for agent execution
type CacheMiddleware struct {
	searchCache      *SearchCache
	llmResponseCache *LLMResponseCache
}

// NewCacheMiddleware creates a new cache middleware
func NewCacheMiddleware() *CacheMiddleware {
	return &CacheMiddleware{
		searchCache:      NewSearchCache(),
		llmResponseCache: NewLLMResponseCache(),
	}
}

// GetCachedSearchResult retrieves cached search results
func (m *CacheMiddleware) GetCachedSearchResult(key string) (any, bool) {
	return m.searchCache.Get(key)
}

// CacheSearchResult stores search results
func (m *CacheMiddleware) CacheSearchResult(key string, result any) {
	m.searchCache.Put(key, result)
}

// GetCachedLLMResponse retrieves cached LLM response
func (m *CacheMiddleware) GetCachedLLMResponse(key string) (*LLMResponse, bool) {
	value, ok := m.llmResponseCache.Get(key)
	if !ok {
		return nil, false
	}
	if resp, ok := value.(*LLMResponse); ok {
		return resp, true
	}
	return nil, false
}

// CacheLLMResponse stores LLM response
func (m *CacheMiddleware) CacheLLMResponse(key string, response *LLMResponse) {
	m.llmResponseCache.Put(key, response)
}

// InvalidateSearchCache invalidates search cache entries
func (m *CacheMiddleware) InvalidateSearchCache(pattern string) {
	m.searchCache.Invalidate(pattern)
}

// InvalidateLLMCache invalidates LLM response cache entries
func (m *CacheMiddleware) InvalidateLLMCache(pattern string) {
	m.llmResponseCache.Invalidate(pattern)
}

// GetCacheStats returns cache statistics
func (m *CacheMiddleware) GetCacheStats() (searchSize, llmSize int, searchHits, llmHits int64) {
	searchSize, searchHits = m.searchCache.Stats()
	llmSize, llmHits = m.llmResponseCache.Stats()
	return
}

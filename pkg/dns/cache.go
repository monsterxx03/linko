package dns

import (
	"crypto/sha1"
	"encoding/hex"
	"sync"
	"time"

	"github.com/miekg/dns"
)

var typeMap = map[uint16]string{
	dns.TypeA:     "A",
	dns.TypeAAAA:  "AAAA",
	dns.TypeCNAME: "CNAME",
	dns.TypeMX:    "MX",
	dns.TypeNS:    "NS",
	dns.TypeTXT:   "TXT",
	dns.TypeSOA:   "SOA",
}

// CacheEntry represents a cached DNS response
type CacheEntry struct {
	Response  *dns.Msg
	ExpiresAt time.Time
	CreatedAt time.Time
}

// DNSCache manages DNS response caching
type DNSCache struct {
	cache   map[string]*CacheEntry
	Mutex   sync.RWMutex
	ttl     time.Duration
	maxSize int
	hits    int64
	misses  int64
}

// NewDNSCache creates a new DNS cache
func NewDNSCache(ttl time.Duration, maxSize int) *DNSCache {
	return &DNSCache{
		cache:   make(map[string]*CacheEntry),
		ttl:     ttl,
		maxSize: maxSize,
	}
}

// Get retrieves a cached DNS response
func (c *DNSCache) Get(question *dns.Msg) *dns.Msg {
	c.Mutex.Lock()
	defer c.Mutex.Unlock()

	if len(question.Question) == 0 {
		return nil
	}

	key := c.generateKey(question)
	entry, exists := c.cache[key]

	if !exists {
		c.misses++
		return nil
	}

	if time.Now().After(entry.ExpiresAt) {
		delete(c.cache, key)
		c.misses++
		return nil
	}

	c.hits++
	return entry.Response.Copy()
}

// Set caches a DNS response
func (c *DNSCache) Set(question, response *dns.Msg) {
	c.Mutex.Lock()
	defer c.Mutex.Unlock()

	if len(question.Question) == 0 || len(response.Answer) == 0 {
		return
	}

	key := c.generateKey(question)

	// Calculate TTL from response
	ttl := c.ttl
	if response.Answer[0].Header().Ttl > 0 {
		ttl = min(time.Duration(response.Answer[0].Header().Ttl)*time.Second, c.ttl)
	}

	entry := &CacheEntry{
		Response:  response.Copy(),
		ExpiresAt: time.Now().Add(ttl),
		CreatedAt: time.Now(),
	}

	// Check if cache is full
	if len(c.cache) >= c.maxSize {
		c.evictOldest()
	}

	c.cache[key] = entry
}

// generateKey generates a cache key from DNS question
func (c *DNSCache) generateKey(question *dns.Msg) string {
	if len(question.Question) == 0 {
		return ""
	}

	q := question.Question[0]
	typeStr, exists := typeMap[q.Qtype]
	if !exists {
		typeStr = "UNKNOWN"
	}

	keyData := q.Name + ":" + typeStr
	hash := sha1.Sum([]byte(keyData))
	return hex.EncodeToString(hash[:])
}

// evictOldest removes the oldest entry from cache
func (c *DNSCache) evictOldest() {
	var oldestKey string
	var oldestTime time.Time

	for key, entry := range c.cache {
		if oldestKey == "" || entry.CreatedAt.Before(oldestTime) {
			oldestKey = key
			oldestTime = entry.CreatedAt
		}
	}

	if oldestKey != "" {
		delete(c.cache, oldestKey)
	}
}

// Clear removes all entries from cache
func (c *DNSCache) Clear() {
	c.Mutex.Lock()
	defer c.Mutex.Unlock()
	c.cache = make(map[string]*CacheEntry)
}

// GetStats returns cache statistics
func (c *DNSCache) GetStats() map[string]any {
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()

	stats := make(map[string]any)
	stats["size"] = len(c.cache)
	stats["max_size"] = c.maxSize
	stats["ttl"] = c.ttl.String()
	stats["hits"] = c.hits
	stats["misses"] = c.misses

	total := c.hits + c.misses
	if total > 0 {
		stats["hit_rate"] = float64(c.hits) / float64(total)
	} else {
		stats["hit_rate"] = 0.0
	}

	return stats
}

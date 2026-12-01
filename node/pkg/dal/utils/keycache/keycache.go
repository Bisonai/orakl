package keycache

import (
	"context"
	"sync"
	"time"
)

type entry struct {
	description string
	expiry      time.Time
}

const (
	// InvalidTTL is how long a key the store rejected is answered 401 from
	// memory. Short, so a key added after a client already tried it works soon.
	InvalidTTL = 30 * time.Second
	// MaxInvalid bounds the remembered invalid keys; when full, further ones
	// are not remembered (looked up in the store each time), so a flood of
	// random keys cannot grow memory.
	MaxInvalid = 10_000
)

// KeyCache caches validated API keys with their description for ttl, and
// keys the store rejected for InvalidTTL.
type KeyCache struct {
	mu      sync.RWMutex
	keys    map[string]entry
	invalid map[string]time.Time // key -> expiry
	ttl     time.Duration
}

func NewAPIKeyCache(ttl time.Duration) *KeyCache {
	return &KeyCache{
		keys:    make(map[string]entry),
		invalid: make(map[string]time.Time),
		ttl:     ttl,
	}
}

// SetInvalid remembers that the store rejected key, unless MaxInvalid
// unexpired keys are already remembered.
func (c *KeyCache) SetInvalid(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if _, ok := c.invalid[key]; !ok && len(c.invalid) >= MaxInvalid {
		for k, expiry := range c.invalid {
			if now.After(expiry) {
				delete(c.invalid, k)
			}
		}
		if len(c.invalid) >= MaxInvalid {
			return
		}
	}
	c.invalid[key] = now.Add(InvalidTTL)
}

// IsInvalid reports whether key was rejected by the store within InvalidTTL.
func (c *KeyCache) IsInvalid(key string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	expiry, ok := c.invalid[key]
	return ok && time.Now().Before(expiry)
}

func (c *KeyCache) Set(key, description string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys[key] = entry{description: description, expiry: time.Now().Add(c.ttl)}
}

// Get returns the cached description of key and whether it is cached and unexpired.
func (c *KeyCache) Get(key string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, exists := c.keys[key]
	if !exists || time.Now().After(e.expiry) {
		return "", false
	}
	return e.description, true
}

func (c *KeyCache) CleanupLoop(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.Cleanup()
			}
		}
	}()
}

func (c *KeyCache) Cleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, e := range c.keys {
		if now.After(e.expiry) {
			delete(c.keys, key)
		}
	}
	for key, expiry := range c.invalid {
		if now.After(expiry) {
			delete(c.invalid, key)
		}
	}
}

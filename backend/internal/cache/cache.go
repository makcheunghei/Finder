// Package cache holds short-lived, string-keyed application data in memory.
package cache

import (
	"sync"
	"time"
)

type record[T any] struct {
	value T
	until time.Time
}

// KeyCache expires reads at the deadline, independently of housekeeping.
// A single timer per nonempty cache reclaims idle entries without a process-long goroutine.
type KeyCache[T any] struct {
	mu       sync.RWMutex
	entries  map[string]record[T]
	ttl      time.Duration
	interval time.Duration
	timer    *time.Timer
}

func NewCache[T any](ttl time.Duration, cleanup ...time.Duration) *KeyCache[T] {
	interval := ttl
	if len(cleanup) > 0 && cleanup[0] > 0 {
		interval = cleanup[0]
	}
	if interval <= 0 {
		interval = time.Minute
	}
	return &KeyCache[T]{entries: make(map[string]record[T]), ttl: ttl, interval: interval}
}

func (c *KeyCache[T]) Set(key string, value T) {
	c.SetWithExp(key, value, c.ttl)
}

func (c *KeyCache[T]) SetWithExp(key string, value T, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = record[T]{value: value, until: time.Now().Add(ttl)}
	if c.timer == nil {
		c.timer = time.AfterFunc(c.interval, c.sweep)
	}
}

func (c *KeyCache[T]) Get(key string) (T, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, found := c.entries[key]
	if found && time.Now().Before(r.until) {
		return r.value, true
	}
	var zero T
	return zero, false
}

func (c *KeyCache[T]) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

func (c *KeyCache[T]) ClearAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
}

func (c *KeyCache[T]) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, r := range c.entries {
		if !now.Before(r.until) {
			delete(c.entries, key)
		}
	}
	if len(c.entries) == 0 {
		c.timer = nil
	} else {
		c.timer.Reset(c.interval)
	}
}

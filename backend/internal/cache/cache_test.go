package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestDeadlineAndOverwrite(t *testing.T) {
	c := NewCache[int](time.Hour)
	c.Set("count", 0)
	if v, ok := c.Get("count"); !ok || v != 0 {
		t.Fatal("cached zero must be distinguishable from a miss")
	}
	c.SetWithExp("count", 42, -time.Second)
	if _, ok := c.Get("count"); ok {
		t.Fatal("an expired item was returned before the scheduled sweep")
	}
	c.Set("count", 43)
	if v, ok := c.Get("count"); !ok || v != 43 {
		t.Fatal("fresh replacement unavailable")
	}
	c.Delete("count")
	if _, ok := c.Get("count"); ok {
		t.Fatal("deleted item still cached")
	}
}

func TestIdleReclamationAndRestart(t *testing.T) {
	c := NewCache[string](time.Millisecond, 5*time.Millisecond)
	c.Set("file", "first")
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		idle := len(c.entries) == 0 && c.timer == nil
		c.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("idle expired entry was not reclaimed")
		}
		time.Sleep(time.Millisecond)
	}
	c.SetWithExp("file", "second", time.Hour)
	if v, ok := c.Get("file"); !ok || v != "second" {
		t.Fatal("failed to restart idle cache")
	}
	c.ClearAll()
	if _, ok := c.Get("file"); ok {
		t.Fatal("clear did not remove entry")
	}
}

func TestConcurrentLifecycle(t *testing.T) {
	c := NewCache[int](time.Minute, time.Millisecond)
	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 200 {
				key := fmt.Sprint((worker + n) % 8)
				c.Set(key, n)
				c.Get(key)
				c.Delete(key)
				if n%37 == 0 {
					c.ClearAll()
				}
			}
		}()
	}
	wg.Wait()
	c.ClearAll()
}

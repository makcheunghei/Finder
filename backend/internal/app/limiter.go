package app

import (
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

type window struct {
	count int
	start time.Time
	end   time.Time
}

type limiter struct {
	mu    sync.Mutex
	keys  map[string]window
	sweep time.Time
}

func newLimiter() *limiter {
	return &limiter{keys: make(map[string]window)}
}

func (l *limiter) allow(key string, max int, duration time.Duration, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.sweep) {
		for key, window := range l.keys {
			if !now.Before(window.end) {
				delete(l.keys, key)
			}
		}
		l.sweep = now.Add(time.Minute)
	}
	current, exists := l.keys[key]
	if !exists && len(l.keys) >= 16384 {
		return false
	}
	if !now.Before(current.end) {
		current = window{start: now, end: now.Add(duration)}
	}
	if current.count >= max {
		return false
	}
	current.count++
	l.keys[key] = current
	return true
}

func (a *App) clientIP(r *http.Request) string {
	peerPort, err := netip.ParseAddrPort(r.RemoteAddr)
	peer := peerPort.Addr()
	if err != nil {
		peer, _ = netip.ParseAddr(r.RemoteAddr)
	}
	if !peer.IsValid() {
		return "unknown"
	}
	peerIP := peer.WithZone("").Unmap()
	if peer.Zone() != "" || !a.trustsProxy(peerIP) {
		return peerIP.String()
	}

	// Only the nearest untrusted hop can identify the client. Validate the
	// whole header, including repeated field lines, before using that hop.
	var client netip.Addr
	for _, field := range slices.Backward(r.Header.Values("X-Forwarded-For")) {
		for {
			comma := strings.LastIndexByte(field, ',')
			ip, err := netip.ParseAddr(strings.Trim(field[comma+1:], " \t"))
			if err != nil || ip.Zone() != "" {
				return peerIP.String()
			}
			ip = ip.Unmap()
			if !client.IsValid() && !a.trustsProxy(ip) {
				client = ip
			}
			if comma < 0 {
				break
			}
			field = field[:comma]
		}
	}
	if !client.IsValid() {
		return peerIP.String()
	}
	return client.String()
}

func (a *App) trustsProxy(ip netip.Addr) bool {
	return slices.ContainsFunc(a.cfg.trustedProxyPrefixes, func(prefix netip.Prefix) bool {
		return prefix.Contains(ip)
	})
}

func (l *limiter) release(key string, reserved time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	current, exists := l.keys[key]
	if !exists || current.count == 0 || reserved.Before(current.start) || !reserved.Before(current.end) {
		return
	}
	current.count--
	l.keys[key] = current
}

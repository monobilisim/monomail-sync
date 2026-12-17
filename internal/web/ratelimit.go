package web

import (
	"strings"
	"sync"
	"time"

	"imap-sync/config"
)

const (
	defaultLoginMaxPerIP      = 20
	defaultLoginMaxPerAccount = 10
	defaultRateLimitWindow    = 5 * time.Minute
	defaultMaxRateLimitKeys   = 10000
)

type rateBucket struct {
	timestamps []time.Time
	lastSeen   time.Time
}

type LoginRateLimiter struct {
	mu            sync.Mutex
	maxPerIP      int
	maxPerAccount int
	window        time.Duration
	maxEntries    int
	byIP          map[string]*rateBucket
	byAccount     map[string]*rateBucket
	now           func() time.Time
}

func NewLoginRateLimiter(cfg config.RateLimitConfig) *LoginRateLimiter {
	maxIP := cfg.LoginMaxPerIP
	if maxIP <= 0 {
		maxIP = defaultLoginMaxPerIP
	}
	maxAcc := cfg.LoginMaxPerAccount
	if maxAcc <= 0 {
		maxAcc = defaultLoginMaxPerAccount
	}
	win := time.Duration(cfg.WindowMinutes) * time.Minute
	if win <= 0 {
		win = defaultRateLimitWindow
	}
	return &LoginRateLimiter{
		maxPerIP:      maxIP,
		maxPerAccount: maxAcc,
		window:        win,
		maxEntries:    defaultMaxRateLimitKeys,
		byIP:          make(map[string]*rateBucket),
		byAccount:     make(map[string]*rateBucket),
		now:           time.Now,
	}
}

func (l *LoginRateLimiter) Allow(ip, username string) bool {
	if l == nil {
		return true
	}

	now := l.now()
	cutoff := now.Add(-l.window)
	ipKey := strings.TrimSpace(ip)
	if ipKey == "" {
		ipKey = "unknown"
	}
	accKey := ipKey + "\x00" + strings.ToLower(strings.TrimSpace(username))

	l.mu.Lock()
	defer l.mu.Unlock()

	ipBucket := l.pruneBucket(l.byIP, ipKey, cutoff)
	accBucket := l.pruneBucket(l.byAccount, accKey, cutoff)

	if len(ipBucket.timestamps) >= l.maxPerIP || len(accBucket.timestamps) >= l.maxPerAccount {
		return false
	}

	ipBucket.timestamps = append(ipBucket.timestamps, now)
	ipBucket.lastSeen = now
	accBucket.timestamps = append(accBucket.timestamps, now)
	accBucket.lastSeen = now
	return true
}

func (l *LoginRateLimiter) pruneBucket(m map[string]*rateBucket, key string, cutoff time.Time) *rateBucket {
	b, ok := m[key]
	if ok {
		kept := b.timestamps[:0]
		for _, ts := range b.timestamps {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		b.timestamps = kept
		if len(b.timestamps) == 0 {
			delete(m, key)
			ok = false
		}
	}

	if !ok {
		if len(m) >= l.maxEntries {
			l.evictLocked(m, cutoff)
		}
		b = &rateBucket{lastSeen: cutoff}
		m[key] = b
	}
	return b
}

func (l *LoginRateLimiter) evictLocked(m map[string]*rateBucket, cutoff time.Time) {
	for k, b := range m {
		kept := b.timestamps[:0]
		for _, ts := range b.timestamps {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		b.timestamps = kept
		if len(b.timestamps) == 0 {
			delete(m, k)
		}
	}
	if len(m) < l.maxEntries {
		return
	}

	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, b := range m {
		if first || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
			first = false
		}
	}
	if !first {
		delete(m, oldestKey)
	}
}

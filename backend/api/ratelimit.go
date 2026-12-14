package api

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Tunable limits for the public endpoints. Kept as package constants so the
// guards stay dependency-free and behave identically in every environment.
const (
	// /api/secret: per-IP creation ceiling to prevent Redis memory exhaustion.
	secretCreateIPLimit  = 30
	secretCreateIPWindow = time.Minute

	// /api/secret/get: per-IP request ceiling.
	secretGetIPLimit  = 30
	secretGetIPWindow = time.Minute

	// /api/secret/get: per-extraction-key failed-attempt lockout. This is the
	// anti-brute-force control for the short extraction code: a wrong password
	// returns 404 without consuming the secret, so unlimited guessing must be
	// cut off explicitly (including concurrent in-flight attempts).
	secretGetFailLimit  = 20
	secretGetFailWindow = 10 * time.Minute
	secretGetBlockFor   = 10 * time.Minute

	// /api/transfer/signal: per-IP WebSocket handshake ceiling.
	signalIPLimit  = 30
	signalIPWindow = time.Minute

	// maxTrackerEntries bounds in-memory rate-limit / failure maps against
	// unbounded growth under distributed or subnet-rotation attacks.
	maxTrackerEntries = 50_000
)

// MaxRequestBodyBytes caps the size of a request body accepted by the API.
// Content is limited to 10,000 characters separately; the overhead of JSON
// framing plus UTF-8 expansion fits comfortably here.
const MaxRequestBodyBytes int64 = 128 * 1024

// normalizeRateLimitIP collapses IPv6 addresses to their /64 prefix so a single
// IPv6 /64 allocation cannot rotate through 2^64 addresses to bypass limits.
func normalizeRateLimitIP(raw string) string {
	ip := net.ParseIP(raw)
	if ip == nil {
		return raw
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}

// windowLimiter is a fixed-window request counter keyed by an arbitrary string
// (typically the normalized client IP). Safe for concurrent use.
type windowLimiter struct {
	mu        sync.Mutex
	entries   map[string]*windowEntry
	limit     int
	window    time.Duration
	lastSweep time.Time
}

type windowEntry struct {
	count int
	reset time.Time
}

func newWindowLimiter(limit int, window time.Duration) *windowLimiter {
	return &windowLimiter{
		entries:   make(map[string]*windowEntry),
		limit:     limit,
		window:    window,
		lastSweep: time.Now(),
	}
}

// allow reports whether a request from key may proceed, plus how long to wait
// when it may not.
func (l *windowLimiter) allow(key string) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now, false)

	if e, ok := l.entries[key]; ok && now.Before(e.reset) {
		if e.count >= l.limit {
			return false, time.Until(e.reset)
		}
		e.count++
		return true, 0
	}
	if len(l.entries) >= maxTrackerEntries {
		l.sweep(now, true)
		if len(l.entries) >= maxTrackerEntries {
			return false, l.window
		}
	}
	l.entries[key] = &windowEntry{count: 1, reset: now.Add(l.window)}
	return true, 0
}

// sweep drops expired entries and reallocates shrunk maps so Go GC can reclaim
// bucket arrays after traffic spikes.
func (l *windowLimiter) sweep(now time.Time, force bool) {
	if !force && now.Sub(l.lastSweep) < l.window {
		return
	}
	before := len(l.entries)
	for k, e := range l.entries {
		if !now.Before(e.reset) {
			delete(l.entries, k)
		}
	}
	if before > 1024 && len(l.entries)*4 < before {
		shrunk := make(map[string]*windowEntry, len(l.entries))
		for k, e := range l.entries {
			shrunk[k] = e
		}
		l.entries = shrunk
	}
	l.lastSweep = now
}

// failureLock blocks a specific extraction key after too many failed retrievals
// within a window, including concurrent in-flight attempts, defeating online
// brute force of the short extraction code.
type failureLock struct {
	mu        sync.Mutex
	entries   map[string]*failEntry
	limit     int
	window    time.Duration
	blockFor  time.Duration
	lastSweep time.Time
}

type failEntry struct {
	count        int
	inFlight     int
	windowStart  time.Time
	blockedUntil time.Time
}

func newFailureLock(limit int, window, blockFor time.Duration) *failureLock {
	return &failureLock{
		entries:   make(map[string]*failEntry),
		limit:     limit,
		window:    window,
		blockFor:  blockFor,
		lastSweep: time.Now(),
	}
}

func (f *failureLock) blocked(key string) (bool, time.Duration) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.entries[key]; ok && now.Before(e.blockedUntil) {
		return true, time.Until(e.blockedUntil)
	}
	return false, 0
}

// reserve claims an in-flight attempt slot before running PBKDF2 so concurrent
// requests on the same key cannot exceed f.limit guesses simultaneously.
func (f *failureLock) reserve(key string) (bool, time.Duration) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweep(now, false)

	e, ok := f.entries[key]
	if ok {
		if now.Before(e.blockedUntil) {
			return false, time.Until(e.blockedUntil)
		}
		if e.inFlight == 0 && now.Sub(e.windowStart) > f.window {
			e.count = 0
			e.windowStart = now
		}
		if e.count+e.inFlight >= f.limit {
			return false, f.blockFor
		}
		e.inFlight++
		return true, 0
	}

	if len(f.entries) >= maxTrackerEntries {
		f.sweep(now, true)
		if len(f.entries) >= maxTrackerEntries {
			return false, f.blockFor
		}
	}
	f.entries[key] = &failEntry{inFlight: 1, windowStart: now}
	return true, 0
}

func (f *failureLock) completeFailure(key string) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()

	e, ok := f.entries[key]
	if !ok {
		return
	}
	if e.inFlight > 0 {
		e.inFlight--
	}
	if now.Sub(e.windowStart) > f.window {
		e.count = 0
		e.windowStart = now
	}
	e.count++
	if e.count >= f.limit {
		e.blockedUntil = now.Add(f.blockFor)
		e.count = 0
		e.windowStart = now
	}
}

func (f *failureLock) releaseReservation(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	e, ok := f.entries[key]
	if !ok {
		return
	}
	if e.inFlight > 0 {
		e.inFlight--
	}
	if e.count == 0 && e.inFlight == 0 && !time.Now().Before(e.blockedUntil) {
		delete(f.entries, key)
	}
}

func (f *failureLock) recordFailure(key string) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweep(now, false)

	e, ok := f.entries[key]
	if !ok || (e.inFlight == 0 && now.Sub(e.windowStart) > f.window) {
		if !ok && len(f.entries) >= maxTrackerEntries {
			f.sweep(now, true)
			if len(f.entries) >= maxTrackerEntries {
				return
			}
		}
		e = &failEntry{windowStart: now}
		f.entries[key] = e
	}
	e.count++
	if e.count >= f.limit {
		e.blockedUntil = now.Add(f.blockFor)
		e.count = 0
		e.windowStart = now
	}
}

func (f *failureLock) reset(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, key)
}

func (f *failureLock) sweep(now time.Time, force bool) {
	if !force && now.Sub(f.lastSweep) < f.window {
		return
	}
	before := len(f.entries)
	for k, e := range f.entries {
		if e.inFlight == 0 && now.After(e.blockedUntil) && now.Sub(e.windowStart) > f.window {
			delete(f.entries, k)
		}
	}
	if before > 1024 && len(f.entries)*4 < before {
		shrunk := make(map[string]*failEntry, len(f.entries))
		for k, e := range f.entries {
			shrunk[k] = e
		}
		f.entries = shrunk
	}
	f.lastSweep = now
}

func retryAfter(retry time.Duration) string {
	secs := int(math.Ceil(retry.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return strconv.Itoa(secs)
}

func abortTooManyRequests(c *gin.Context, retry time.Duration, message string) {
	c.Header("Retry-After", retryAfter(retry))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, ErrorResponse{Error: message})
}

func newIPRateGuard(limit int, window time.Duration) gin.HandlerFunc {
	ipLimiter := newWindowLimiter(limit, window)
	return func(c *gin.Context) {
		if allowed, retry := ipLimiter.allow(normalizeRateLimitIP(c.ClientIP())); !allowed {
			abortTooManyRequests(c, retry, "Too many requests, please slow down")
			return
		}
		c.Next()
	}
}

// NewSecretCreateGuard throttles secret creation per client IP so an attacker
// cannot spam POST /api/secret to exhaust Redis memory.
func NewSecretCreateGuard() gin.HandlerFunc {
	return newIPRateGuard(secretCreateIPLimit, secretCreateIPWindow)
}

// NewSecretGetGuard throttles the retrieval endpoint per client IP and locks a
// specific extraction key after repeated password failures. A successful
// retrieval (200) clears that key's failure history; a miss (404) counts.
func NewSecretGetGuard() gin.HandlerFunc {
	ipLimiter := newWindowLimiter(secretGetIPLimit, secretGetIPWindow)
	lock := newFailureLock(secretGetFailLimit, secretGetFailWindow, secretGetBlockFor)
	return func(c *gin.Context) {
		if allowed, retry := ipLimiter.allow(normalizeRateLimitIP(c.ClientIP())); !allowed {
			abortTooManyRequests(c, retry, "Too many requests, please slow down")
			return
		}

		key := c.Query("key")
		if len(key) > maxCredentialLength {
			c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{Error: "Invalid key or password"})
			return
		}
		if key != "" {
			allowed, retry := lock.reserve(key)
			if !allowed {
				abortTooManyRequests(c, retry, "Too many failed attempts for this code, please try again later")
				return
			}
		}

		c.Next()

		if key != "" {
			switch c.Writer.Status() {
			case http.StatusNotFound:
				lock.completeFailure(key)
			case http.StatusOK:
				lock.reset(key)
			default:
				lock.releaseReservation(key)
			}
		}
	}
}

// NewSignalGuard throttles WebSocket signaling handshakes per client IP. It
// does not validate the password (the signal endpoint never reveals whether a
// secret exists), so only a connection-rate ceiling is applied here.
func NewSignalGuard() gin.HandlerFunc {
	return newIPRateGuard(signalIPLimit, signalIPWindow)
}

// NewSecurityHeaders sets hardening headers on API responses. The SPA document
// is served directly by nginx, which sets its own policy there.
func NewSecurityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		c.Next()
	}
}

// NewBodyLimit caps the request body size to prevent memory-abuse denial of
// service. An over-limit body surfaces as *http.MaxBytesError from the reader.
func NewBodyLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}

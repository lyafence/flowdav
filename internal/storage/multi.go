package storage

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"sync"
	"time"

	"github.com/lyafence/flowdav/internal/logger"
)

// ErrBackendUnavailable indicates the pinned backend is temporarily unusable
// (rate-limit cooldown, open circuit breaker, or no backends configured).
var ErrBackendUnavailable = errors.New("no backend available for index")

const (
	cbThreshold       = 3
	cbCooldown        = 30 * time.Second
	rateLimitCooldown = 60 * time.Second
)

type backendHealth struct {
	failures         int
	lastFail         time.Time
	rateLimitedUntil time.Time
}

// isRateLimited returns true if this backend is in rate-limit cooldown.
func (h *backendHealth) isRateLimited() bool {
	return time.Now().Before(h.rateLimitedUntil)
}

// MultiBackend wraps multiple Backend instances with round-robin upload
// fallback (session assignment is random, see socks5.go), a circuit breaker
// (3 failures → 30s cooldown), and a separate 60s rate-limit cooldown.
type MultiBackend struct {
	backends  []Backend
	health    []backendHealth
	mu        sync.Mutex
	rrCounter uint64
}

func NewMultiBackend(backends []Backend) *MultiBackend {
	return &MultiBackend{
		backends: backends,
		health:   make([]backendHealth, len(backends)),
	}
}

func (m *MultiBackend) NumBackends() int {
	return len(m.backends)
}

func (m *MultiBackend) isAvailable(idx int) (ok bool, resetNow bool) {
	if idx >= len(m.health) {
		return false, false
	}
	h := &m.health[idx]
	if h.isRateLimited() {
		return false, false
	}
	if h.failures < cbThreshold {
		return true, false
	}
	if time.Since(h.lastFail) > cbCooldown {
		return true, true
	}
	return false, false
}

func (m *MultiBackend) recordFailure(idx int, err error) {
	if idx >= len(m.health) {
		return
	}
	// A canceled or timed-out call is caller-side shutdown, not a backend fault.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	h := &m.health[idx]
	// Check if this is a 429 rate-limit error — immediate cooldown,
	// not counted as a circuit breaker failure.
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Code == http.StatusTooManyRequests {
		h.rateLimitedUntil = time.Now().Add(rateLimitCooldown)
		logger.Info("MultiBackend: backend[%d] rate-limited (429) until %s", idx, h.rateLimitedUntil.Format(time.RFC3339))
		return
	}
	h.failures++
	h.lastFail = time.Now()
}

func (m *MultiBackend) recordSuccess(idx int) {
	if idx >= len(m.health) {
		return
	}
	m.health[idx].failures = 0
}

func (m *MultiBackend) nextAvailableBackend() (Backend, int) {
	n := len(m.backends)
	if n == 0 {
		return nil, -1
	}
	for i := 0; i < n; i++ {
		idx := int(m.rrCounter % uint64(n))
		m.rrCounter++
		if ok, expired := m.isAvailable(idx); ok {
			if expired {
				m.health[idx].failures = 0
			}
			return m.backends[idx], idx
		}
	}
	return nil, -1
}

func (m *MultiBackend) backendByIndexLocked(idx uint8) Backend {
	n := len(m.backends)
	if n == 0 {
		return nil
	}
	i := int(idx) % n
	if ok, expired := m.isAvailable(i); !ok {
		logger.Info("MultiBackend: backend %d unavailable (circuit open)", i)
		return nil
	} else if expired {
		m.health[i].failures = 0
	}
	return m.backends[i]
}

func (m *MultiBackend) Login(ctx context.Context) error {
	for i, be := range m.backends {
		if err := be.Login(ctx); err != nil {
			return err
		}
		logger.Debug("MultiBackend: backend[%d] login OK", i)
	}
	return nil
}

func (m *MultiBackend) Upload(ctx context.Context, filename string, data io.Reader) error {
	_, err := m.UploadAny(ctx, filename, data)
	return err
}

// UploadAny uploads to the next available backend and returns the chosen
// backend index. Returns an error if no backends are available.
func (m *MultiBackend) UploadAny(ctx context.Context, filename string, data io.Reader) (uint8, error) {
	m.mu.Lock()
	be, idx := m.nextAvailableBackend()
	m.mu.Unlock()
	if be == nil {
		return 0, errors.New("no backends available")
	}
	err := be.Upload(ctx, filename, data)
	m.mu.Lock()
	if err != nil {
		m.recordFailure(idx, err)
	} else {
		m.recordSuccess(idx)
	}
	m.mu.Unlock()
	return uint8(idx), err
}

func (m *MultiBackend) ListQuery(ctx context.Context, prefix string) ([]FileEntry, error) {
	var allFiles []FileEntry
	var errs []error
	attempted := 0
	for i, be := range m.backends {
		m.mu.Lock()
		ok, expired := m.isAvailable(i)
		if expired {
			m.health[i].failures = 0
		}
		m.mu.Unlock()
		if !ok {
			logger.Info("MultiBackend: backend[%d] unavailable (circuit open), skipping list", i)
			continue
		}
		attempted++
		files, err := be.ListQuery(ctx, prefix)
		m.mu.Lock()
		if err != nil {
			m.recordFailure(i, err)
		} else {
			m.recordSuccess(i)
		}
		m.mu.Unlock()
		if err != nil {
			logger.Info("MultiBackend: backend[%d] ListQuery error: %v", i, err)
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			f.BackendIdx = uint8(i)
			allFiles = append(allFiles, f)
		}
	}
	if attempted > 0 && len(errs) == attempted {
		return nil, fmt.Errorf("all %d backends failed to list: %w", attempted, errors.Join(errs...))
	}
	return allFiles, nil
}

func (m *MultiBackend) Download(ctx context.Context, filename string) (io.ReadCloser, error) {
	var errs []error
	skipped := 0
	for i, be := range m.backends {
		m.mu.Lock()
		ok, expired := m.isAvailable(i)
		if expired {
			m.health[i].failures = 0
		}
		m.mu.Unlock()
		if !ok {
			skipped++
			logger.Info("MultiBackend: backend[%d] unavailable (circuit open), skipping download", i)
			continue
		}
		rc, err := be.Download(ctx, filename)
		m.mu.Lock()
		if err == nil {
			m.recordSuccess(i)
		} else if !errors.Is(err, os.ErrNotExist) {
			m.recordFailure(i, err)
		}
		m.mu.Unlock()
		if err == nil {
			return rc, nil
		}
		errs = append(errs, err)
		logger.Info("MultiBackend: backend[%d] Download %s error: %v", i, filename, err)
	}
	// Only claim "not found" when every backend said so, and never chain
	// os.ErrNotExist for an outage: callers treat it as final and skip retries.
	var real []error
	for _, err := range errs {
		if !errors.Is(err, os.ErrNotExist) {
			real = append(real, err)
		}
	}
	if len(real) > 0 {
		return nil, fmt.Errorf("download %s failed on all backends: %w", filename, errors.Join(real...))
	}
	if len(m.backends) == 0 || skipped > 0 {
		// A skipped backend (open breaker or rate-limit cooldown) was never
		// asked, so "not found" would be a guess, not a result.
		return nil, ErrBackendUnavailable
	}
	return nil, fmt.Errorf("file not found in any backend: %w", os.ErrNotExist)
}

func (m *MultiBackend) Delete(ctx context.Context, filename string) error {
	var errs []error
	for i, be := range m.backends {
		if err := be.Delete(ctx, filename); err != nil {
			logger.Info("MultiBackend: backend[%d] Delete %s error: %v", i, filename, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *MultiBackend) UploadByIndex(ctx context.Context, filename string, data io.Reader, idx uint8) error {
	m.mu.Lock()
	be := m.backendByIndexLocked(idx)
	if be == nil {
		m.mu.Unlock()
		return ErrBackendUnavailable
	}
	resolved := int(idx) % len(m.backends)
	m.mu.Unlock()

	err := be.Upload(ctx, filename, data)

	m.mu.Lock()
	if err != nil {
		m.recordFailure(resolved, err)
	} else {
		m.recordSuccess(resolved)
	}
	m.mu.Unlock()
	return err
}

func (m *MultiBackend) DownloadByIndex(ctx context.Context, filename string, idx uint8) (io.ReadCloser, error) {
	m.mu.Lock()
	be := m.backendByIndexLocked(idx)
	if be == nil {
		m.mu.Unlock()
		return nil, ErrBackendUnavailable
	}
	resolved := int(idx) % len(m.backends)
	m.mu.Unlock()

	rc, err := be.Download(ctx, filename)

	m.mu.Lock()
	if err != nil {
		// A missing file is not a backend failure: after a 429 failover it
		// may live on another backend.
		if !errors.Is(err, os.ErrNotExist) {
			m.recordFailure(resolved, err)
		}
	} else {
		m.recordSuccess(resolved)
	}
	m.mu.Unlock()
	return rc, err
}

// BackendStat exposes per-backend health for the health endpoint.
type BackendStat struct {
	URL                string `json:"url"`
	Available          bool   `json:"available"`
	Failures           int    `json:"failures"`
	LastFailAgeSec     int64  `json:"last_failure_age_sec,omitempty"`
	RateLimited        bool   `json:"rate_limited"`
	RateLimitRemainSec int64  `json:"rate_limit_remain_sec,omitempty"`
}

// Stats returns per-backend health snapshots for the health endpoint.
func (m *MultiBackend) Stats() []BackendStat {
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := make([]BackendStat, len(m.backends))
	for i, be := range m.backends {
		var backendURL string
		if wd, ok := be.(*WebDAVBackend); ok {
			backendURL = wd.rootURL
			// Redact any userinfo so the unauthenticated /health endpoint
			// cannot leak WebDAV credentials.
			if u, err := neturl.Parse(backendURL); err == nil {
				backendURL = u.Redacted()
			}
		}
		age := int64(0)
		if !m.health[i].lastFail.IsZero() {
			age = int64(time.Since(m.health[i].lastFail).Seconds())
		}
		rlRemain := int64(0)
		isRL := m.health[i].isRateLimited()
		if isRL {
			rlRemain = int64(time.Until(m.health[i].rateLimitedUntil).Seconds())
		}
		stats[i] = BackendStat{
			URL:                backendURL,
			Available:          (!isRL && (m.health[i].failures < cbThreshold || time.Since(m.health[i].lastFail) > cbCooldown)),
			Failures:           m.health[i].failures,
			LastFailAgeSec:     age,
			RateLimited:        isRL,
			RateLimitRemainSec: rlRemain,
		}
	}
	return stats
}

// CryptoRandInt returns a uniformly distributed int in [0, n) using crypto/rand.
// Uses 64-bit rejection sampling to avoid modulo bias for any
// n; for n | 2^64 (e.g. 2, 4) no values are ever rejected.
func CryptoRandInt(n int) int {
	if n <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	v := binary.BigEndian.Uint64(b[:])
	// Reject the low tail (2^64 mod n values) so the accepted range is an
	// exact multiple of n. -n % n == 2^64 mod n in uint64 arithmetic.
	limit := -uint64(n) % uint64(n)
	for v < limit {
		if _, err := rand.Read(b[:]); err != nil {
			return 0
		}
		v = binary.BigEndian.Uint64(b[:])
	}
	return int(v % uint64(n))
}

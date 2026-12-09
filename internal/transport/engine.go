package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lyafence/flowdav/internal/config"
	"github.com/lyafence/flowdav/internal/logger"
	"github.com/lyafence/flowdav/internal/storage"
)

// Engine manages the local sessions, periodically flushes Tx buffers to files,
// and polls for new Rx files.
//
// Lock ordering: flushMu → sessionMu → Session.mu, and sessionMu →
// closedSessionsMu. No path reverses either. Session.processMu → mu → rxSendMu
// stays inside a session and is never taken under Engine locks.
type Engine struct {
	backend storage.Backend
	myDir   Direction // DirReq for client, DirRes for server

	sessions  map[string]*Session
	sessionMu sync.RWMutex

	// Tombstones for recently closed sessions to prevent re-triggering on delayed packets
	closedSessions   map[string]time.Time
	closedSessionsMu sync.Mutex

	pollTicker      time.Duration
	minPollInterval time.Duration
	maxPollInterval time.Duration
	flushTicker     time.Duration
	pollActivityCh  chan struct{}

	// Server mode handler: called when a new session is discovered
	OnNewSession func(sessionID, targetAddr string, s *Session)

	// OnSessionEnd is called when a session ends (client-side logging)
	OnSessionEnd func(sessionID string)

	// Concurrency control for storage operations (Upload/Download)
	sem chan struct{}

	// Track processed files with timestamps to avoid duplicates and enable TTL cleanup
	processed   map[string]time.Time
	processedMu sync.Mutex

	// Crypto configuration (nil = no encryption)
	cryptoCfg *CryptoConfig

	// Graceful shutdown support
	stopCh  chan struct{}
	wg      sync.WaitGroup
	wgMu    sync.Mutex
	stopped bool

	// MaxSessions limits the total number of concurrent sessions (0 = unlimited)
	MaxSessions int

	// SessionIdleTimeout overrides the default idle timeout for new sessions.
	// 0 = use session default (10s).
	SessionIdleTimeout time.Duration

	// PaddingSize is the bucket size for tail padding (0 = disabled).
	PaddingSize int
	// HoldMax is the max server-side random delay (0 = disabled).
	HoldMax time.Duration

	// pollJitterMin and pollJitterMax define the jitter range for poll
	// intervals. Default 0.25–1.75 (±75%).
	pollJitterMin float64
	pollJitterMax float64

	// flushJitterMin and flushJitterMax define the jitter range for flush
	// intervals. Default 0.5–1.5 (±50%).
	flushJitterMin float64
	flushJitterMax float64

	// downloadPool limits goroutines in pollLoop
	downloadPool *DownloadWorkerPool

	// uploadJobs feeds a fixed pool of upload workers
	uploadJobs chan uploadJob

	// uploadPending covers queued and in-flight jobs; Drain waits for zero.
	uploadPending atomic.Int64

	// uploadDropped counts batches lost during shutdown so Drain can report them.
	uploadDropped atomic.Int64
	// uploadFailed counts batches whose primary and fallback uploads failed.
	uploadFailed atomic.Int64

	// flushMu serializes flushAll (flushLoop vs Drain): gzip.Writer is not
	// safe for concurrent use.
	flushMu sync.Mutex

	uploadRetries   atomic.Int64
	downloadRetries atomic.Int64
}

type uploadJob struct {
	filename   string
	data       []byte
	backendIdx uint8
	sessions   []*Session // sessions contributing to this mux; used for backend migration on 429
}

const (
	defaultPollInterval    = 500 * time.Millisecond
	defaultMaxPollInterval = 60 * time.Second

	// staleFileTTL: drop files left by a dead peer. Session creation is
	// already rejected after maxClockSkew.
	staleFileTTL = 15 * time.Minute

	// tombstoneTTL: ignores replayed files for a closed session.
	tombstoneTTL = 10 * time.Minute

	// shutdownEnqueueGrace lets an extracted batch reach workers after cancel.
	shutdownEnqueueGrace = 5 * time.Second
)

// maxClockSkew bounds the difference between a peer's clock and ours before
// an envelope is treated as stale (replayed).
const maxClockSkew = 5 * time.Minute

// acceptsTimestamp reports whether ts (Unix ms) is fresh enough to create a
// session from. 0 means unset (tests): a forged frame cannot pass GCM anyway.
func acceptsTimestamp(ts uint64) bool {
	if ts == 0 {
		return true
	}
	d := time.Since(time.UnixMilli(int64(ts)))
	return d <= maxClockSkew && d >= -maxClockSkew
}

func NewEngine(backend storage.Backend, isClient bool, cryptoCfg *CryptoConfig) *Engine {
	e := &Engine{
		backend:        backend,
		sessions:       make(map[string]*Session),
		closedSessions: make(map[string]time.Time),
		processed:      make(map[string]time.Time),
		cryptoCfg:      cryptoCfg,
		stopCh:         make(chan struct{}),
		// Default intervals: Poll (RX) and Flush (TX) - safe for cloud rate limits (~1 req/s)
		pollTicker:      defaultPollInterval,
		minPollInterval: defaultPollInterval,
		maxPollInterval: defaultMaxPollInterval,
		flushTicker:     500 * time.Millisecond,
		pollActivityCh:  make(chan struct{}, 1),
		pollJitterMin:   0.25,
		pollJitterMax:   1.75,
		flushJitterMin:  0.5,
		flushJitterMax:  1.5,
	}
	if isClient {
		e.myDir = DirReq
	} else {
		e.myDir = DirRes
	}
	e.sem = make(chan struct{}, 8)
	e.downloadPool = NewDownloadWorkerPool(e, 16)
	e.uploadJobs = make(chan uploadJob, 16)
	return e
}

func (e *Engine) SetPollRate(ms int) {
	if ms > 0 {
		e.pollTicker = time.Duration(ms) * time.Millisecond
	}
}

func (e *Engine) SetMinPollRate(ms int) {
	if ms > 0 {
		e.minPollInterval = time.Duration(ms) * time.Millisecond
	}
}

func (e *Engine) SetMaxPollRate(ms int) {
	if ms > 0 {
		e.maxPollInterval = time.Duration(ms) * time.Millisecond
	}
}

func (e *Engine) SetFlushRate(ms int) {
	if ms > 0 {
		e.flushTicker = time.Duration(ms) * time.Millisecond
	}
}

func (e *Engine) SetMaxSessions(n int) {
	e.sessionMu.Lock()
	defer e.sessionMu.Unlock()
	// Locked: MaxSessions is read under sessionMu in pool.go.
	e.MaxSessions = n
}

func (e *Engine) SetSessionIdleTimeout(ms int) {
	if ms > 0 {
		e.SessionIdleTimeout = time.Duration(ms) * time.Millisecond
	}
}

func (e *Engine) SetPaddingSize(size int) {
	if size > 0 {
		e.PaddingSize = size
	}
}

func (e *Engine) SetHoldMax(ms int) {
	if ms > 0 {
		e.HoldMax = time.Duration(ms) * time.Millisecond
	}
}

// Start launches the engine goroutines. Stop must be called even when ctx is
// canceled: upload workers are bound to stopCh so shutdown can drain them.
func (e *Engine) Start(ctx context.Context) {
	numWorkers := cap(e.sem)
	// Uploads outlive a plain ctx cancel: shutdown is cancel → Drain → Stop,
	// and Drain still has to push the tail. Only Stop cancels them.
	uploadCtx, uploadCancel := context.WithCancel(context.WithoutCancel(ctx))
	e.wg.Add(4 + numWorkers)
	go func() {
		defer e.wg.Done()
		select {
		case <-e.stopCh:
			uploadCancel()
		case <-uploadCtx.Done():
		}
	}()
	go func() {
		defer e.wg.Done()
		e.flushLoop(ctx)
	}()
	go func() {
		defer e.wg.Done()
		e.pollLoop(ctx)
	}()
	go func() {
		defer e.wg.Done()
		e.gcLoop(ctx)
	}()
	for i := 0; i < numWorkers; i++ {
		go func() {
			defer e.wg.Done()
			e.uploadWorker(uploadCtx)
		}()
	}
	e.downloadPool.Start(ctx, e.stopCh)
}

// Stop gracefully shuts down all engine goroutines. Call Drain first to flush
// session buffers; Stop itself does not upload them.
func (e *Engine) Stop() {
	e.wgMu.Lock()
	if e.stopped {
		e.wgMu.Unlock()
		return
	}
	e.stopped = true
	close(e.stopCh)
	e.wgMu.Unlock()

	// Unblock readers/writers before waiting for workers.
	e.sessionMu.Lock()
	sessions := make([]*Session, 0, len(e.sessions))
	for _, s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.sessionMu.Unlock()
	for _, s := range sessions {
		s.Close()
	}

	e.wg.Wait()
	e.downloadPool.Stop()
}

// Drain flushes all pending session data to upload jobs until either all
// txBufs and the uploadJobs channel are empty or ctx is cancelled.
// It is intended to be called during graceful shutdown before Stop.
func (e *Engine) Drain(ctx context.Context) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	e.uploadDropped.Store(0)
	e.uploadFailed.Store(0)

	var gw *gzip.Writer
	if e.cryptoCfg != nil {
		gw, _ = gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		defer gw.Close()
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			// Keep the check and the flush under one lock: otherwise a
			// concurrent flushAll can extract bytes after the check and leave
			// them without an upload worker once Stop closes stopCh.
			e.flushMu.Lock()
			e.flushAllLocked(ctx, gw)

			e.sessionMu.RLock()
			pendingBuf := false
			for _, s := range e.sessions {
				if s.TxBufLen() > 0 {
					pendingBuf = true
					break
				}
			}
			e.sessionMu.RUnlock()
			pending := pendingBuf || e.uploadPending.Load() != 0
			dropped := e.uploadDropped.Load()
			e.flushMu.Unlock()

			if !pending {
				if dropped > 0 {
					return fmt.Errorf("drain dropped %d upload batch(es) during shutdown", dropped)
				}
				if failed := e.uploadFailed.Load(); failed > 0 {
					return fmt.Errorf("drain failed to upload %d batch(es)", failed)
				}
				return nil
			}
		}
	}
}

// ApplyConfigToEngine applies app-level config knobs to an Engine. It centralizes
// the once-triplicated setup in main.go/bridge.go so every new config field needs
// a single edit here instead of three.
func ApplyConfigToEngine(cfg *config.AppConfig, engine *Engine) {
	// Reset sticky package-level defaults first: a config without a field must
	// not inherit values from a previous Android start in the same process.
	MaxMessageSize = DefaultMaxMessageSize
	storage.MaxFileSize = DefaultMaxMessageSize

	engine.pollTicker = defaultPollInterval
	engine.minPollInterval = defaultPollInterval
	engine.maxPollInterval = defaultMaxPollInterval
	engine.flushTicker = defaultPollInterval
	engine.SetMaxSessions(0)
	engine.SessionIdleTimeout = 0
	engine.PaddingSize = 0
	engine.HoldMax = 0

	if cfg.MaxMessageSize > 0 {
		MaxMessageSize = cfg.MaxMessageSize
		storage.MaxFileSize = cfg.MaxMessageSize
	}
	// RefreshRateMs is the legacy alias for the base poll interval. An explicit
	// MinPollMs wins, matching the documented precedence.
	basePoll := 0
	if cfg.RefreshRateMs > 0 {
		basePoll = cfg.RefreshRateMs
	}
	if cfg.MinPollMs > 0 {
		basePoll = cfg.MinPollMs
	}
	if basePoll > 0 {
		engine.SetPollRate(basePoll)
		engine.SetMinPollRate(basePoll)
	}
	if cfg.MaxPollMs > 0 {
		engine.SetMaxPollRate(cfg.MaxPollMs)
	}
	// A base interval above the default ceiling must raise the ceiling;
	// explicit min > max is rejected by ValidateAppConfig.
	if engine.maxPollInterval < engine.minPollInterval {
		engine.maxPollInterval = engine.minPollInterval
	}
	if cfg.FlushRateMs > 0 {
		engine.SetFlushRate(cfg.FlushRateMs)
	}
	if cfg.MaxSessions > 0 {
		engine.SetMaxSessions(cfg.MaxSessions)
	}
	if cfg.IdleTimeoutMs > 0 {
		engine.SetSessionIdleTimeout(cfg.IdleTimeoutMs)
	}
	if cfg.PaddingSize > 0 {
		engine.SetPaddingSize(cfg.PaddingSize)
	}
	if cfg.HoldMs > 0 {
		engine.SetHoldMax(cfg.HoldMs)
	}
}

func (e *Engine) AddSession(s *Session) {
	e.sessionMu.Lock()
	defer e.sessionMu.Unlock()

	select {
	case <-e.stopCh:
		logger.Info("Engine.AddSession: rejected session %s, engine stopped", s.ID)
		return
	default:
	}

	e.sessions[s.ID] = s
	if e.SessionIdleTimeout > 0 {
		s.IdleTimeout = e.SessionIdleTimeout
	}
	s.notifyActivity = func() {
		select {
		case e.pollActivityCh <- struct{}{}:
		default:
		}
	}
	logger.Info("Engine.AddSession: Added session %s (Total now: %d)", s.ID, len(e.sessions))
}

func (e *Engine) flushLoop(ctx context.Context) {
	timer := time.NewTimer(e.flushTicker)
	defer timer.Stop()

	var gw *gzip.Writer
	if e.cryptoCfg != nil {
		gw, _ = gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		defer gw.Close()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stopCh:
			// Drain owns the final flush; flushing here races the upload
			// workers that are already draining their queue.
			return
		case <-timer.C:
			e.flushAll(ctx, gw)
			timer.Reset(e.jitterFlushInterval(e.flushTicker))
		}
	}
}

// enqueueGrace caps the post-cancel enqueue wait by the caller's deadline.
func enqueueGrace(ctx context.Context, max time.Duration) time.Duration {
	grace := max
	if dl, ok := ctx.Deadline(); ok {
		if remaining := time.Until(dl); remaining < grace {
			grace = remaining
		}
	}
	if grace < 0 {
		return 0
	}
	return grace
}

func (e *Engine) flushAll(ctx context.Context, gzipWriter *gzip.Writer) {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()
	e.flushAllLocked(ctx, gzipWriter)
}

// flushAllLocked is flushAll for callers that already hold flushMu. Holding
// the lock across the drain check prevents a concurrent flushAll from
// extracting bytes between the check and the next iteration.
func (e *Engine) flushAllLocked(ctx context.Context, gzipWriter *gzip.Writer) {
	e.sessionMu.Lock()
	sessions := make([]*Session, 0, len(e.sessions))
	for _, s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.sessionMu.Unlock()

	// Server-side hold delay: random sleep before processing to
	// decouple request timing from response timing.
	if e.HoldMax > 0 && e.myDir == DirRes {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			logger.Info("hold delay rand read error: %v", err)
		}
		n := int64(b[0]) | int64(b[1])<<8 | int64(b[2])<<16 | int64(b[3])<<24 |
			int64(b[4])<<32 | int64(b[5])<<40 | int64(b[6])<<48 | int64(b[7])<<56
		if n < 0 {
			n = -n
		}
		d := time.Duration(n % int64(e.HoldMax))
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return
		}
	}

	muxes := make(map[uint8][]Envelope)
	muxSessions := make(map[uint8][]*Session)
	var closedSessionIDs []string
	var sessionsToWake []*Session

	for _, s := range sessions {
		payload, seq, closed, ok := s.ExtractTxBatch(e.myDir == DirReq)
		if !ok {
			continue
		}
		sessionsToWake = append(sessionsToWake, s)

		s.mu.Lock()
		bidx := s.BackendIdx
		s.mu.Unlock()

		env := Envelope{
			SessionID:  s.ID,
			Seq:        seq,
			Timestamp:  uint64(time.Now().UnixMilli()),
			Payload:    payload,
			Close:      closed,
			TargetAddr: s.TargetAddr,
			BackendIdx: bidx,
		}

		if closed {
			closedSessionIDs = append(closedSessionIDs, s.ID)
		}

		muxes[bidx] = append(muxes[bidx], env)
		muxSessions[bidx] = append(muxSessions[bidx], s)
	}

	for _, s := range sessionsToWake {
		s.wakeupTx()
	}

	for key, mux := range muxes {
		// Split muxed envelopes into chunks that fit within the upload limit
		// to prevent silent truncation by WebDAV upload limits
		sessList := muxSessions[key]
		remaining := mux
		for len(remaining) > 0 {
			// The filename is the AAD that binds every frame to this file.
			filename, err := randomFilename(uploadPrefix(e.myDir))
			if err != nil {
				logger.Info("random filename error: %v", err)
				return
			}
			aad := []byte(filename)

			var buf bytes.Buffer
			var consumed int
			for _, env := range remaining {
				// Encode even with a canceled ctx: extracted bytes cannot be
				// put back, and the enqueue below decides.
				before := buf.Len()
				if err := env.encodeWithCrypto(&buf, e.cryptoCfg, gzipWriter, aad); err != nil {
					logger.Info("mux encode error: %v", err)
					return
				}
				if buf.Len() > safeUploadSize() && consumed > 0 {
					buf.Truncate(before)
					break
				}
				consumed++
			}

			// Authenticated padding: hides the payload size, ends the file cleanly.
			if e.PaddingSize > 0 {
				if err := writePaddingFrame(&buf, e.cryptoCfg, e.PaddingSize, safeUploadSize(), aad); err != nil {
					logger.Info("padding error: %v", err)
				}
			}

			// Workers outlive a canceled ctx until Stop: allow a bounded grace,
			// capped by the caller's drain deadline.
			sendCtx := ctx
			cancelSend := func() {}
			if ctx.Err() != nil {
				sendCtx, cancelSend = context.WithTimeout(
					context.WithoutCancel(ctx),
					enqueueGrace(ctx, shutdownEnqueueGrace),
				)
			}
			e.uploadPending.Add(1)
			job := uploadJob{
				filename:   filename,
				data:       buf.Bytes(),
				backendIdx: key,
				sessions:   sessList,
			}
			dropped := false
			// Prefer a ready send: select would otherwise pick stopCh at random.
			select {
			case e.uploadJobs <- job:
			default:
				select {
				case e.uploadJobs <- job:
				case <-sendCtx.Done():
					dropped = true
				case <-e.stopCh:
					dropped = true
				}
			}
			// Cancel now, not deferred: one timer per batch.
			cancelSend()
			if dropped {
				e.uploadPending.Add(-1)
				e.uploadDropped.Add(1)
				logger.Warn("upload dropped during shutdown: %s (%d bytes)", filename, buf.Len())
				return
			}
			remaining = remaining[consumed:]
		}
	}

	for _, id := range closedSessionIDs {
		e.RemoveSession(id)
	}
}

// safeUploadSize returns the effective upload limit, leaving ~12.5% headroom
// for envelope and crypto overhead (binary headers, nonces, GCM tags, HMAC).
// Scales with MaxMessageSize so user-configured limits are respected.
func safeUploadSize() int {
	s := MaxMessageSize * 7 / 8
	if s < 65536 {
		return 65536
	}
	return s
}

func (e *Engine) pollLoop(ctx context.Context) {
	logger.Info("pollLoop: started, peerDir=%s", pollPrefix(e.myDir))
	currentPollInterval := e.pollTicker
	timer := time.NewTimer(currentPollInterval)
	defer timer.Stop()
	backoffTimer := time.NewTimer(100 * time.Millisecond)
	if !backoffTimer.Stop() {
		select {
		case <-backoffTimer.C:
		default:
		}
	}
	defer backoffTimer.Stop()

	// peerPrefix is the direction byte we expect from the other side
	peerPrefix := pollPrefix(e.myDir)

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stopCh:
			return
		case <-e.pollActivityCh:
			currentPollInterval = e.minPollInterval
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(e.jitterPollInterval(currentPollInterval))
			continue
		case <-timer.C:
			if e.myDir == DirReq {
				e.sessionMu.RLock()
				count := len(e.sessions)
				e.sessionMu.RUnlock()
				if count == 0 {
					timer.Reset(e.jitterPollInterval(currentPollInterval))
					continue
				}
			}

			files, err := e.backend.ListQuery(ctx, peerPrefix)
			if err != nil {
				logger.Info("poll list error: %v", err)
				timer.Reset(e.jitterPollInterval(currentPollInterval))
				continue
			}

			if len(files) == 0 {
				// Exponential backoff: double interval, cap at max
				currentPollInterval *= 2
				if currentPollInterval > e.maxPollInterval {
					currentPollInterval = e.maxPollInterval
				}
				timer.Reset(e.jitterPollInterval(currentPollInterval))
				continue
			}

			// Reset to base interval on data received
			currentPollInterval = e.minPollInterval

			for _, entry := range files {
				// Already queued/processing (or awaiting delete retry): the
				// download worker owns the file and deletes it on success.
				// Never GC or re-submit a file with a live processed entry.
				e.processedMu.Lock()
				ts, inFlight := e.processed[entry.Filename]
				e.processedMu.Unlock()
				if inFlight && time.Since(ts) < 5*time.Minute {
					continue
				}

				// GC undeliverable files (dead peer): keeps storage bounded.
				if time.Since(entry.ModTime) > staleFileTTL {
					if err := e.backend.Delete(ctx, entry.Filename); err != nil {
						logger.Info("GC delete error %s: %v", entry.Filename, err)
					}
					continue
				}

				if e.downloadPool.Submit(downloadJob{
					filename:   entry.Filename,
					backendIdx: entry.BackendIdx,
				}, e.stopCh) {
					e.processedMu.Lock()
					e.processed[entry.Filename] = time.Now()
					e.processedMu.Unlock()
				}
			}

			// Burst backoff: fast re-poll after receiving files
			if !backoffTimer.Stop() {
				select {
				case <-backoffTimer.C:
				default:
				}
			}
			backoffTimer.Reset(e.jitterPollInterval(100 * time.Millisecond))
			pollAgain := true
			for pollAgain {
				select {
				case <-backoffTimer.C:
					pollAgain = false
				case <-e.stopCh:
					return
				case <-ctx.Done():
					return
				}
			}

			timer.Reset(e.jitterPollInterval(currentPollInterval))
			continue
		}
	}
}

// jitterPollInterval applies random jitter within the engine's
// configured range to reduce traffic fingerprinting.
func (e *Engine) jitterPollInterval(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		return d
	}
	rng := e.pollJitterMax - e.pollJitterMin
	factor := e.pollJitterMin + float64(b[0])/255.0*rng
	return time.Duration(float64(d) * factor)
}

// jitterFlushInterval applies random jitter within the engine's
// configured flush range to avoid fixed-interval patterns.
func (e *Engine) jitterFlushInterval(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		return d
	}
	rng := e.flushJitterMax - e.flushJitterMin
	factor := e.flushJitterMin + float64(b[0])/255.0*rng
	return time.Duration(float64(d) * factor)
}

// randomFilename generates an obfuscated filename with a direction prefix
// to avoid leaking client ID, timing, or session metadata via filenames.
func randomFilename(dirByte string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("crypto/rand read failed: %w", err)
	}
	return dirByte + hex.EncodeToString(b[:]), nil
}

func (e *Engine) RemoveSession(id string) {
	e.sessionMu.Lock()

	// Add tombstone BEFORE deleting from sessions so that a concurrent
	// download worker cannot recreate the session in the gap.
	e.closedSessionsMu.Lock()
	e.closedSessions[id] = time.Now()
	e.closedSessionsMu.Unlock()

	s := e.sessions[id]
	delete(e.sessions, id)
	count := len(e.sessions)
	e.sessionMu.Unlock()

	// Close it: blocked readers/writers must not hang forever.
	if s != nil {
		s.Close()
	}

	logger.Info("Engine: Session %s removed (Total now: %d)", id, count)

	// Notify listener if set
	if e.OnSessionEnd != nil {
		e.OnSessionEnd(id)
	}
}

func (e *Engine) gcLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.closedSessionsMu.Lock()
			for id, t := range e.closedSessions {
				if time.Since(t) > tombstoneTTL {
					delete(e.closedSessions, id)
				}
			}
			e.closedSessionsMu.Unlock()

			e.processedMu.Lock()
			for key, ts := range e.processed {
				if time.Since(ts) > 5*time.Minute {
					delete(e.processed, key)
				}
			}
			e.processedMu.Unlock()
		}
	}
}

// stopDrainBudget bounds how long shutdown may spend draining already-queued
// upload jobs before dropping them.
const stopDrainBudget = 5 * time.Second

// uploadWorker is a fixed goroutine that processes upload jobs from flushAll.
//
// Worker lifetime is bound to stopCh rather than ctx: during shutdown the
// engine context is canceled before Drain runs (see runClient/runServer), and
// workers must stay alive to upload the jobs Drain produces. On stop, already
// queued jobs are drained before exit so extracted payloads are not dropped.
func (e *Engine) uploadWorker(ctx context.Context) {
	for {
		select {
		case <-e.stopCh:
			e.drainUploadJobs(ctx)
			return
		case job, ok := <-e.uploadJobs:
			if !ok {
				return
			}
			e.processUploadJob(ctx, job)
			e.uploadPending.Add(-1)
		}
	}
}

// drainUploadJobs processes upload jobs that are already queued at shutdown
// time. It runs on a context detached from the engine context (which may
// already be canceled) and bounded by stopDrainBudget.
func (e *Engine) drainUploadJobs(ctx context.Context) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopDrainBudget)
	defer cancel()
	for {
		select {
		case job, ok := <-e.uploadJobs:
			if !ok {
				return
			}
			e.processUploadJob(dctx, job)
			e.uploadPending.Add(-1)
		default:
			return
		}
	}
}

// reassignSession moves a session to a different backend when multiple
// backends are configured. It is a no-op for single-backend setups and for
// sessions that have already been removed.
func (e *Engine) reassignSession(id string) {
	mb, ok := e.backend.(*storage.MultiBackend)
	if !ok || mb.NumBackends() < 2 {
		return
	}
	e.sessionMu.RLock()
	s := e.sessions[id]
	e.sessionMu.RUnlock()
	if s == nil {
		return
	}
	if s.ReassignBackend(mb.NumBackends()) {
		logger.Info("session %s migrated to a different backend", id)
	}
}

// processUploadJob uploads a single job, falling back to any healthy backend
// when the pinned one fails. The payload was already extracted from the
// session buffer, so dropping it is the last resort.
func (e *Engine) processUploadJob(ctx context.Context, job uploadJob) {
	defer func() {
		if r := recover(); r != nil {
			logger.Info("upload panic %s: %v", job.filename, r)
		}
	}()
	attempts, err := retryStorage(ctx, e.stopCh, "upload "+job.filename, func() error {
		return e.backend.UploadByIndex(ctx, job.filename, bytes.NewReader(job.data), job.backendIdx)
	})
	if err == nil {
		select {
		case e.pollActivityCh <- struct{}{}:
		default:
		}
	}
	if attempts > 1 {
		e.uploadRetries.Add(int64(attempts - 1))
	}
	if err != nil {
		logger.Info("upload error %s (backend %d): %v — trying fallback backend", job.filename, job.backendIdx, err)
		// The pinned backend is unhealthy (429, open breaker, 5xx): try
		// another one instead of dropping an already-extracted payload.
		newIdx, fallbackErr := e.backend.UploadAny(ctx, job.filename, bytes.NewReader(job.data))
		if fallbackErr == nil {
			logger.Info("upload fallback succeeded %s → backend %d", job.filename, newIdx)
			if storage.IsRateLimited(err) || errors.Is(err, storage.ErrBackendUnavailable) {
				// A pinned backend in 429 cooldown or with an open breaker
				// returns ErrBackendUnavailable, not a raw HTTPError. Migrate
				// on both signals so a session cannot stay stuck on it.
				for _, s := range job.sessions {
					e.reassignSession(s.ID)
				}
			}
			return
		}
		logger.Info("upload fallback also failed %s: %v", job.filename, fallbackErr)
		e.uploadFailed.Add(1)
	}
}

// StorageRoundTrip verifies the storage path end to end — upload, readback, and
// delete — using a random probe file placed outside the request/response
// directories so neither peer treats it as a session. It backs the app's
// connection self-test: unlike a proxied request, it does not depend on the
// peer's polling cadence, so it is a fast, deterministic check of the
// client↔WebDAV leg (URL, credentials, TLS, permissions).
func (e *Engine) StorageRoundTrip(ctx context.Context) error {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("probe rand: %w", err)
	}
	suffix := hex.EncodeToString(raw[:])
	// Leading '_' keeps the name out of the r/s session directories; nothing
	// else in name or payload is fingerprintable by a storage observer.
	name := "_" + suffix
	payload := raw[:]

	idx, err := e.backend.UploadAny(ctx, name, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("probe upload: %w", err)
	}
	defer func() {
		if derr := e.backend.Delete(context.WithoutCancel(ctx), name); derr != nil {
			logger.Info("StorageRoundTrip: probe cleanup %s: %v", name, derr)
		}
	}()

	rc, err := e.backend.DownloadByIndex(ctx, name, idx)
	if err != nil {
		return fmt.Errorf("probe download: %w", err)
	}
	defer rc.Close()

	got, err := io.ReadAll(io.LimitReader(rc, int64(len(payload))+1))
	if err != nil {
		return fmt.Errorf("probe readback: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return fmt.Errorf("probe readback mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	return nil
}

type EngineStats struct {
	ActiveSessions  int                   `json:"active_sessions"`
	ProcessedFiles  int                   `json:"processed_files"`
	ClosedSessions  int                   `json:"closed_sessions"`
	UploadRetries   int64                 `json:"upload_retries"`
	DownloadRetries int64                 `json:"download_retries"`
	TxQueueBytes    int64                 `json:"tx_queue_bytes"`
	TxQueueSessions int                   `json:"tx_queue_sessions"`
	PollTickerMs    int                   `json:"poll_ticker_ms"`
	FlushTickerMs   int                   `json:"flush_ticker_ms"`
	Role            string                `json:"role"`
	Backends        []storage.BackendStat `json:"backends,omitempty"`
}

func (e *Engine) txQueueStats() (bytes int64, sessions int) {
	e.sessionMu.RLock()
	defer e.sessionMu.RUnlock()
	for _, s := range e.sessions {
		b := s.TxBufLen()
		bytes += int64(b)
		if b > 0 {
			sessions++
		}
	}
	return
}

func (e *Engine) Stats() EngineStats {
	e.sessionMu.RLock()
	sessions := len(e.sessions)
	e.sessionMu.RUnlock()

	e.processedMu.Lock()
	processed := len(e.processed)
	e.processedMu.Unlock()

	e.closedSessionsMu.Lock()
	closed := len(e.closedSessions)
	e.closedSessionsMu.Unlock()

	txBytes, txSessions := e.txQueueStats()

	var backends []storage.BackendStat
	if mb, ok := e.backend.(*storage.MultiBackend); ok {
		backends = mb.Stats()
	}

	role := "client"
	if e.myDir == DirRes {
		role = "server"
	}

	return EngineStats{
		ActiveSessions:  sessions,
		ProcessedFiles:  processed,
		ClosedSessions:  closed,
		UploadRetries:   e.uploadRetries.Load(),
		DownloadRetries: e.downloadRetries.Load(),
		TxQueueBytes:    txBytes,
		TxQueueSessions: txSessions,
		PollTickerMs:    int(e.pollTicker.Milliseconds()),
		FlushTickerMs:   int(e.flushTicker.Milliseconds()),
		Role:            role,
		Backends:        backends,
	}
}

// uploadPrefix returns the one-byte filename prefix for files uploaded by this side.
// Client uploads "r" (request), server uploads "s" (response).
func uploadPrefix(myDir Direction) string {
	if myDir == DirReq {
		return "r"
	}
	return "s"
}

// pollPrefix returns the one-byte filename prefix for files this side should poll.
// Client polls "s" (responses from server), server polls "r" (requests from client).
func pollPrefix(myDir Direction) string {
	if myDir == DirReq {
		return "s"
	}
	return "r"
}

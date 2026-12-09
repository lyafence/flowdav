package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/lyafence/flowdav/internal/logger"
	"github.com/lyafence/flowdav/internal/storage"
)

const (
	retryAttempts = 3
	retryBaseWait = 100 * time.Millisecond
)

func retryStorage(ctx context.Context, stopCh <-chan struct{}, desc string, fn func() error) (attempts int, err error) {
	for attempt := 0; attempt < retryAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return attempt, ctx.Err()
			case <-stopCh:
				return attempt, context.Canceled
			default:
			}
		}

		err = fn()
		if err == nil {
			return attempt + 1, nil
		}

		// A 429 is a cooldown, not a transient failure: retrying within the
		// 60s rate-limit window is pointless and would mask the 429 from the
		// fallback logic in uploadWorker/processDownload (which keys on
		// IsRateLimited). Return it immediately so the caller can migrate.
		if storage.IsRateLimited(err) {
			return attempt + 1, err
		}
		// A missing file will not appear by retrying: let the caller drop it.
		if errors.Is(err, os.ErrNotExist) {
			return attempt + 1, err
		}

		if attempt < retryAttempts-1 {
			wait := retryBaseWait << attempt
			logger.Info("retry %s: attempt %d failed, retrying in %v: %v", desc, attempt+1, wait, err)
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return attempt + 1, ctx.Err()
			case <-stopCh:
				timer.Stop()
				return attempt + 1, context.Canceled
			}
		}
	}
	logger.Info("retry %s: all %d attempts failed: %v", desc, retryAttempts, err)
	return retryAttempts, err
}

type downloadJob struct {
	filename   string
	backendIdx uint8
}

// DownloadWorkerPool manages a fixed pool of goroutines for downloading
// and decoding multiplexed WebDAV files.
type DownloadWorkerPool struct {
	engine  *Engine
	jobs    chan downloadJob
	workers int
	wg      sync.WaitGroup
}

func NewDownloadWorkerPool(engine *Engine, numWorkers int) *DownloadWorkerPool {
	return &DownloadWorkerPool{
		engine:  engine,
		jobs:    make(chan downloadJob, numWorkers*2),
		workers: numWorkers,
	}
}

func (p *DownloadWorkerPool) Start(ctx context.Context, stopCh <-chan struct{}) {
	for i := 0; i < p.workers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-stopCh:
					return
				case job, ok := <-p.jobs:
					if !ok {
						return
					}
					p.processDownload(ctx, stopCh, &job)
				}
			}
		}()
	}
}

func (p *DownloadWorkerPool) Stop() {
	p.wg.Wait()
}

func (p *DownloadWorkerPool) Submit(job downloadJob, stopCh <-chan struct{}) bool {
	select {
	case p.jobs <- job:
		return true
	case <-stopCh:
		return false
	default:
		return false
	}
}

func (p *DownloadWorkerPool) processDownload(ctx context.Context, stopCh <-chan struct{}, job *downloadJob) {
	defer func() {
		if r := recover(); r != nil {
			logger.Info("download panic %s: %v\n%s", job.filename, r, debug.Stack())
		}
	}()

	e := p.engine

	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		return
	case <-stopCh:
		return
	}
	defer func() { <-e.sem }()

	var gr *gzip.Reader
	{
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Close()
		gr, _ = gzip.NewReader(&buf)
	}
	defer gr.Close()

	var rc io.ReadCloser
	backendUnavailable := false
	attempts, err := retryStorage(ctx, stopCh, "download "+job.filename, func() error {
		var err error
		rc, err = e.backend.DownloadByIndex(ctx, job.filename, job.backendIdx)
		return err
	})
	if attempts > 1 {
		e.downloadRetries.Add(int64(attempts - 1))
	}
	if err != nil {
		_, multiBackend := e.backend.(*storage.MultiBackend)
		// A 404 on a pinned multi-backend may live on another backend after a
		// failover; a single backend has nothing else to ask.
		fallback := storage.IsRateLimited(err) ||
			errors.Is(err, storage.ErrBackendUnavailable) ||
			(multiBackend && errors.Is(err, os.ErrNotExist))
		if fallback {
			backendUnavailable = true
			logger.Info("download backend unavailable %s (backend %d): trying fallback across all backends", job.filename, job.backendIdx)
			if rc != nil {
				rc.Close()
			}
			rc, err = e.backend.Download(ctx, job.filename)
			if err == nil {
				logger.Info("download fallback succeeded %s", job.filename)
			}
		}
		if err != nil {
			if rc != nil {
				rc.Close()
			}
			logger.Info("download error %s (backend %d): %v", job.filename, job.backendIdx, err)
			// Keep the processed entry: a stale PROPFIND listing would
			// otherwise retry the same missing file in a hot loop.
			return
		}
	}
	defer rc.Close()

	migrateIDs := make(map[string]struct{})
	var decodeErr error
	for {
		var env Envelope
		if e.cryptoCfg != nil {
			decodedEnv, err := decodeEnvelopeWithCrypto(rc, e.cryptoCfg, gr, []byte(job.filename))
			if err != nil {
				decodeErr = err
				if err != io.EOF && err != io.ErrUnexpectedEOF {
					logger.Info("mux crypto decode error %s: %v", job.filename, err)
				}
				break
			}
			env = *decodedEnv
		} else {
			if err := env.Decode(rc); err != nil {
				decodeErr = err
				if err != io.EOF && err != io.ErrUnexpectedEOF {
					logger.Info("mux decode error %s: %v", job.filename, err)
				}
				break
			}
		}

		if backendUnavailable {
			migrateIDs[env.SessionID] = struct{}{}
		}

		e.closedSessionsMu.Lock()
		if _, exists := e.closedSessions[env.SessionID]; exists {
			e.closedSessionsMu.Unlock()
			continue
		}
		e.closedSessionsMu.Unlock()

		e.sessionMu.RLock()
		s, exists := e.sessions[env.SessionID]
		e.sessionMu.RUnlock()

		if !exists && e.myDir == DirRes && e.OnNewSession != nil {
			// A captured file replayed later carries its original timestamp:
			// refuse to open a session for it and tombstone the ID so the
			// rest of the file is ignored too.
			if !acceptsTimestamp(env.Timestamp) {
				e.closedSessionsMu.Lock()
				e.closedSessions[env.SessionID] = time.Now()
				e.closedSessionsMu.Unlock()
				logger.Info("Engine: dropping stale/replayed session %s (ts=%d)", env.SessionID, env.Timestamp)
				continue
			}
			e.sessionMu.Lock()
			s, exists = e.sessions[env.SessionID] // double-check
			if !exists {
				e.closedSessionsMu.Lock()
				if _, tombstoned := e.closedSessions[env.SessionID]; tombstoned {
					e.closedSessionsMu.Unlock()
					e.sessionMu.Unlock()
					continue
				}
				e.closedSessionsMu.Unlock()

				if e.MaxSessions > 0 && len(e.sessions) >= e.MaxSessions {
					e.sessionMu.Unlock()
					logger.Info("Engine: session limit reached (%d), dropping new session %s", e.MaxSessions, env.SessionID)
					continue
				}
				s = NewSession(env.SessionID)
				s.BackendIdx = env.BackendIdx
				s.notifyActivity = func() {
					select {
					case e.pollActivityCh <- struct{}{}:
					default:
					}
				}
				e.sessions[env.SessionID] = s
			}
			sessionID := env.SessionID
			targetAddr := env.TargetAddr
			backendIdx := env.BackendIdx
			e.sessionMu.Unlock()
			if !exists {
				logger.Info("Engine: Triggering new session %s (backend %d)", sessionID, backendIdx)
				e.OnNewSession(sessionID, targetAddr, s)
			}
		}

		if s != nil {
			envCopy := env
			s.ProcessRx(&envCopy)
		}
	}

	for id := range migrateIDs {
		e.reassignSession(id)
	}

	// A truncated read may be a transient WebDAV/network problem. Keep the
	// file so the processed-entry TTL can retry it; malformed/foreign files
	// (auth/format errors) are deleted only after the name filter in
	// ListQuery has already restricted the set to flowdav payload names.
	if decodeErr != nil && errors.Is(decodeErr, io.ErrUnexpectedEOF) {
		logger.Info("download truncated %s: keeping file for retry", job.filename)
		// Keep the entry: the processed TTL is the retry backoff, otherwise a
		// permanently truncated file is re-downloaded in a hot loop.
		e.processedMu.Lock()
		e.processed[job.filename] = time.Now()
		e.processedMu.Unlock()
		return
	}

	if _, err := retryStorage(ctx, stopCh, "delete "+job.filename, func() error {
		return e.backend.Delete(ctx, job.filename)
	}); err != nil {
		logger.Info("delete error %s: %v — keeping processed entry for TTL-based retry", job.filename, err)
	} else {
		e.processedMu.Lock()
		delete(e.processed, job.filename)
		e.processedMu.Unlock()
	}
}

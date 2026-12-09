package transport

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/lyafence/flowdav/internal/logger"
	"github.com/lyafence/flowdav/internal/storage"
)

// wakeupTx wakes all goroutines blocked in EnqueueTxCtx due to backpressure.
// Must be called without holding s.mu.
func (s *Session) wakeupTx() {
	s.mu.Lock()
	ch := s.txWait
	s.txWait = make(chan struct{})
	s.mu.Unlock()
	close(ch)
}

// Direction indicates if a file is rq (client to server) or rs (server to client)
type Direction string

const (
	DirReq Direction = "rq"
	DirRes Direction = "rs"
)

// MaxRxQueueSize limits out-of-order packet queue to prevent memory exhaustion
const (
	MaxRxQueueSize  = 1000
	MaxRxQueueBytes = 256 * 1024 * 1024 // 256MB per session
	// DefaultRxChanSize is the RxChan buffer depth (64 slots, ~256KB at 4KB payloads).
	DefaultRxChanSize = 64
)

// Session represents an active proxy connection mapped to files.
type Session struct {
	ID           string
	mu           sync.Mutex
	txBuf        []byte
	txSeq        uint64
	rxSeq        uint64
	rxQueue      map[uint64]Envelope
	rxQueueBytes int // total payload bytes in rxQueue; checked alongside MaxRxQueueSize
	lastActivity time.Time
	closed       bool
	rxClosed     bool // set once RxChan is closed
	rxDoneOnce   sync.Once
	rxChanOnce   sync.Once
	rxSendMu     sync.RWMutex  // readers of the RX send path; Close takes write lock
	rxDone       chan struct{} // Closed before RxChan; select on this to stop senders
	// processMu serializes commit + delivery in ProcessRx, otherwise two
	// workers can send seq N+1 before N. Lock order: processMu → mu → rxSendMu.
	processMu  sync.Mutex
	TargetAddr string

	// txWait is closed to wake blocked EnqueueTx callers; replaced each wakeup.
	txWait chan struct{}

	// RxChan carries payloads from the remote side to the app.
	RxChan chan []byte

	// BackendIdx is the index of the WebDAV backend assigned to this session.
	// Assigned on seq=0 (client writes it). Server reads it and uses the same backend.
	BackendIdx uint8

	// notifyActivity is set by Engine.AddSession to reset the poll timer
	// when new data is enqueued, ensuring fast polling after idle backoff.
	notifyActivity func()

	// IdleTimeout is the inactivity duration after which the session is
	// automatically closed. Overridden by Engine.SessionIdleTimeout
	// if set. Default 10s.
	IdleTimeout time.Duration
}

// ReassignBackend picks a new random backend index different from the
// current one. Returns false if there are fewer than 2 backends or a
// distinct index could not be drawn within a bounded number of attempts
// (crypto/rand failure) — never loops forever.
func (s *Session) ReassignBackend(numBackends int) bool {
	if numBackends < 2 {
		return false
	}
	s.mu.Lock()
	current := int(s.BackendIdx)
	s.mu.Unlock()

	// Draws happen outside the lock: crypto/rand may block briefly
	// (getrandom at early boot).
	for attempt := 0; attempt < 8; attempt++ {
		newIdx := storage.CryptoRandInt(numBackends)
		if newIdx == current {
			continue
		}
		s.mu.Lock()
		s.BackendIdx = uint8(newIdx)
		s.mu.Unlock()
		return true
	}
	// Repeated draws (or a crypto/rand failure) must not leave the session on
	// the backend that asked it to move.
	s.mu.Lock()
	s.BackendIdx = uint8((current + 1) % numBackends)
	s.mu.Unlock()
	return true
}

func NewSession(id string) *Session {
	s := &Session{
		ID:           id,
		rxQueue:      make(map[uint64]Envelope),
		lastActivity: time.Now(),
		RxChan:       make(chan []byte, DefaultRxChanSize),
		txWait:       make(chan struct{}),
		rxDone:       make(chan struct{}),
		IdleTimeout:  10 * time.Second,
	}
	return s
}

// Close marks the session as closed and wakes any blocked writers.
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	s.rxClosed = true
	s.mu.Unlock()
	s.closeRx()
	s.wakeupTx()
}

// closeRx closes rxDone first to wake blocked senders, then waits for any
// in-flight ProcessRx send before closing RxChan. This prevents a send on a
// closed channel without holding the session mutex during a blocking send.
func (s *Session) closeRx() {
	s.rxDoneOnce.Do(func() { close(s.rxDone) })
	s.rxSendMu.Lock()
	s.rxChanOnce.Do(func() { close(s.RxChan) })
	s.rxSendMu.Unlock()
}

func (s *Session) TxBufLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.txBuf)
}

// EnqueueTx is a best-effort wrapper around EnqueueTxCtx for callers that
// cannot act on the error (session-creation pings, benchmarks, tests).
func (s *Session) EnqueueTx(ctx context.Context, data []byte) {
	if ctx == nil {
		ctx = context.Background()
	}
	_ = s.EnqueueTxCtx(ctx, data)
}

// EnqueueTxCtx appends data to the session transmit buffer, blocking while
// the buffer is over the backpressure limit. It returns context.Canceled when
// ctx is canceled while waiting and io.ErrClosedPipe when the session is
// closed — callers forwarding real traffic must propagate the error, because
// reporting success after a silent drop makes the peer believe the bytes
// were delivered.
func (s *Session) EnqueueTxCtx(ctx context.Context, data []byte) error {
	_, err := s.EnqueueTxN(ctx, data)
	return err
}

// EnqueueTxN is EnqueueTxCtx that also reports how many bytes were queued.
// Forwarding callers must use the count on partial failure, or the peer
// resends bytes that were already accepted.
func (s *Session) EnqueueTxN(ctx context.Context, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, s.enqueueTxChunk(ctx, nil)
	}
	// Chunk at the limit: one oversized write would never fit and wait forever.
	written := 0
	for written < len(data) {
		n := len(data) - written
		if n > maxTxBufSize {
			n = maxTxBufSize
		}
		if err := s.enqueueTxChunk(ctx, data[written:written+n]); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

// maxTxBufSize is the per-session transmit buffer backpressure limit.
const maxTxBufSize = 2 * 1024 * 1024

func (s *Session) enqueueTxChunk(ctx context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for (len(s.txBuf) > maxTxBufSize || len(s.txBuf)+len(data) > maxTxBufSize) && !s.closed {
		if err := ctx.Err(); err != nil {
			return err
		}
		waitCh := s.txWait
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			s.mu.Lock()
			return ctx.Err()
		case <-waitCh:
		}
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	if s.closed {
		return io.ErrClosedPipe
	}

	s.txBuf = append(s.txBuf, data...)
	s.lastActivity = time.Now()
	if s.notifyActivity != nil {
		s.notifyActivity()
	}
	return nil
}

// maxPayloadChunk bounds a single envelope payload so its encoded form fits
// within safeUploadSize(), including the envelope header, session ID, target
// address and crypto wrapper (nonce, GCM tag, HMAC, length prefix).
func (s *Session) maxPayloadChunk() int {
	margin := 1024 + len(s.ID) + len(s.TargetAddr)
	m := safeUploadSize() - margin
	if m < 1024 {
		m = 1024
	}
	return m
}

// ExtractTxBatch atomically reads and clears (up to one chunk of) the tx
// buffer under lock. Returns the buffered data, sequence number, close flag,
// and whether there is anything to send.
//
// Payloads larger than maxPayloadChunk() are split across multiple envelopes
// (multiple sequence numbers) to keep every upload within safeUploadSize();
// Close is only set on the final chunk so the receiver does not tear down the
// session while payload chunks are still pending.
func (s *Session) ExtractTxBatch(isClient bool) (payload []byte, seq uint64, closed bool, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if time.Since(s.lastActivity) > s.IdleTimeout {
		s.closed = true
	}

	shouldSend := len(s.txBuf) > 0 || (s.txSeq == 0 && isClient) || s.closed
	if !shouldSend {
		return nil, 0, false, false
	}

	maxChunk := s.maxPayloadChunk()
	if len(s.txBuf) > maxChunk {
		payload = s.txBuf[:maxChunk]
		s.txBuf = s.txBuf[maxChunk:]
	} else {
		payload = s.txBuf
		s.txBuf = nil
	}
	seq = s.txSeq
	s.txSeq++
	closed = s.closed && len(s.txBuf) == 0
	return payload, seq, closed, true
}

func (s *Session) ProcessRx(env *Envelope) {
	s.processMu.Lock()
	defer s.processMu.Unlock()

	s.mu.Lock()

	if s.rxClosed {
		s.mu.Unlock()
		return // RxChan is closed; nothing can be delivered.
	}

	// Collect payloads to send outside the lock to avoid deadlock
	var payloadsToSend [][]byte
	closeChannel := false

	if env.Seq == s.rxSeq {
		s.lastActivity = time.Now()
		if len(env.Payload) > 0 {
			// Deep copy to be consistent with queued packets
			payloadsToSend = append(payloadsToSend, append([]byte{}, env.Payload...))
		}
		s.rxSeq++
		if env.Close {
			s.rxClosed = true
			s.closed = true
			closeChannel = true
		}
		// Capture backend index on first packet (seq=0)
		if s.rxSeq == 1 {
			s.BackendIdx = env.BackendIdx
		}

		// process any queued future packets
		for {
			if nextEnv, ok := s.rxQueue[s.rxSeq]; ok {
				if len(nextEnv.Payload) > 0 {
					payloadsToSend = append(payloadsToSend, append([]byte{}, nextEnv.Payload...))
				}
				s.rxQueueBytes -= len(nextEnv.Payload)
				delete(s.rxQueue, s.rxSeq)
				s.rxSeq++
				if nextEnv.Close {
					s.rxClosed = true
					s.closed = true
					closeChannel = true
					break
				}
			} else {
				break
			}
		}
	} else if env.Seq > s.rxSeq {
		// Check queue size to prevent memory exhaustion from out-of-order packets
		if len(s.rxQueue) >= MaxRxQueueSize || s.rxQueueBytes >= MaxRxQueueBytes {
			logger.Warn("Session %s: rxQueue full (%d items, %d bytes), dropping packet seq=%d",
				s.ID, len(s.rxQueue), s.rxQueueBytes, env.Seq)
			s.mu.Unlock()
			return
		}
		// Deep-copy payload so the queued envelope does not alias the
		// decoder's buffer.
		payloadLen := len(env.Payload)
		s.rxQueue[env.Seq] = Envelope{
			SessionID:  env.SessionID,
			Seq:        env.Seq,
			TargetAddr: env.TargetAddr,
			Payload:    append([]byte{}, env.Payload...), // deep copy of slice
			Close:      env.Close,
		}
		s.rxQueueBytes += payloadLen
	}
	s.mu.Unlock()

	// Send payloads outside the lock to avoid deadlock
	// Reusable timer to prevent per-iteration timer leak
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for _, payload := range payloadsToSend {
		timer.Reset(30 * time.Second)
		s.rxSendMu.RLock()
		select {
		case <-s.rxDone:
			s.rxSendMu.RUnlock()
			return
		default:
		}
		select {
		case s.RxChan <- payload:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			s.rxSendMu.RUnlock()
		case <-s.rxDone:
			s.rxSendMu.RUnlock()
			return
		case <-timer.C:
			logger.Warn("Session %s: RxChan blocked for 30s, dropping payload", s.ID)
			s.rxSendMu.RUnlock()
		}
	}
	if closeChannel {
		s.closeRx()
	}
}

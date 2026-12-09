package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/lyafence/flowdav/internal/storage"
)

type mockBackend struct {
	mu         sync.Mutex
	uploaded   []string
	downloaded []string
	deleted    []string
	listFiles  []storage.FileEntry
}

func (m *mockBackend) Login(_ context.Context) error { return nil }
func (m *mockBackend) Upload(_ context.Context, name string, _ io.Reader) error {
	m.mu.Lock()
	m.uploaded = append(m.uploaded, name)
	m.mu.Unlock()
	return nil
}
func (m *mockBackend) ListQuery(_ context.Context, _ string) ([]storage.FileEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listFiles, nil
}
func (m *mockBackend) Download(_ context.Context, name string) (io.ReadCloser, error) {
	m.mu.Lock()
	m.downloaded = append(m.downloaded, name)
	m.mu.Unlock()
	return nil, nil
}
func (m *mockBackend) Delete(_ context.Context, name string) error {
	m.mu.Lock()
	m.deleted = append(m.deleted, name)
	m.mu.Unlock()
	return nil
}
func (m *mockBackend) UploadByIndex(ctx context.Context, name string, data io.Reader, _ uint8) error {
	return m.Upload(ctx, name, data)
}
func (m *mockBackend) DownloadByIndex(ctx context.Context, name string, _ uint8) (io.ReadCloser, error) {
	_, _ = m.Download(ctx, name)
	return nil, nil
}
func (m *mockBackend) UploadAny(ctx context.Context, name string, data io.Reader) (uint8, error) {
	return 0, m.Upload(ctx, name, data)
}
func TestEngineFastShutdownOnStopSignal(t *testing.T) {
	backend := &mockBackend{}
	engine := NewEngine(backend, true, nil)

	ctx, cancel := context.WithCancel(context.Background())
	engine.Start(ctx)

	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	engine.Stop()
	cancel()
	elapsed := time.Since(start)

	if elapsed > 200*time.Millisecond {
		t.Errorf("Engine.Stop() took too long: %v (expected <200ms with fast shutdown)", elapsed)
	}
}

// AddSessionAfterStop verifies AddSession is rejected after Stop.
func TestAddSessionAfterStop(t *testing.T) {
	backend := &mockBackend{}
	engine := NewEngine(backend, true, nil)

	ctx, cancel := context.WithCancel(context.Background())
	engine.Start(ctx)
	time.Sleep(50 * time.Millisecond)

	engine.Stop()
	cancel()

	session := NewSession("test-session-after-stop")
	engine.AddSession(session)

	engine.sessionMu.RLock()
	count := len(engine.sessions)
	engine.sessionMu.RUnlock()

	if count != 0 {
		t.Errorf("expected 0 sessions after AddSession on stopped engine, got %d", count)
	}
}

// TestFlushAllRespectsStopCh verifies that flushAll returns promptly
// when stopCh is closed, rather than blocking on a full uploadJobs channel.
func TestFlushAllRespectsStopCh(t *testing.T) {
	backend := &mockBackend{}
	engine := NewEngine(backend, true, nil)
	engine.SetFlushRate(3600000) // prevent spontaneous flushLoop ticks (1 hour in ms)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// No engine.Start: upload workers would drain the channel and the test
	// would pass without the stopCh branch ever being taken.
	for i := 0; i < cap(engine.uploadJobs); i++ {
		engine.uploadJobs <- uploadJob{filename: fmt.Sprintf("filler-%d", i)}
	}

	// Add a session with pending data so flushAll has work to do.
	session := NewSession("flush-stop-test")
	session.txBuf = []byte("pending data")
	engine.sessionMu.Lock()
	engine.sessions[session.ID] = session
	engine.sessionMu.Unlock()

	// Close stopCh as Stop() would.
	engine.wgMu.Lock()
	engine.stopped = true
	close(engine.stopCh)
	engine.wgMu.Unlock()

	done := make(chan struct{})
	go func() {
		engine.flushAll(ctx, nil)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("flushAll blocked on full uploadJobs channel despite closed stopCh")
	}
}

// gatedUploadBackend wraps mockBackend and blocks Upload until the gate
// opens, modeling a slow storage backend. Like the production WebDAV
// backend, Upload ignores the context.
type gatedUploadBackend struct {
	mockBackend
	gate chan struct{}
}

func (g *gatedUploadBackend) Upload(_ context.Context, name string, r io.Reader) error {
	<-g.gate
	return g.mockBackend.Upload(context.Background(), name, r)
}

func (g *gatedUploadBackend) UploadByIndex(ctx context.Context, name string, r io.Reader, _ uint8) error {
	return g.Upload(ctx, name, r)
}

func (g *gatedUploadBackend) UploadAny(ctx context.Context, name string, r io.Reader) (uint8, error) {
	return 0, g.Upload(ctx, name, r)
}

// saturateUploadWorkerPool queues more jobs than the pool can hold in flight
// (8 workers blocked on the gate + remaining jobs queued), then returns the
// total number of jobs queued.
func saturateUploadWorkerPool(t *testing.T, engine *Engine) (total int) {
	t.Helper()
	const totalJobs = 20
	for i := 0; i < totalJobs; i++ {
		select {
		case engine.uploadJobs <- uploadJob{filename: fmt.Sprintf("drain-%d", i)}:
		case <-time.After(2 * time.Second):
			t.Fatalf("filling uploadJobs stalled at job %d", i)
		}
	}
	// Let workers pick up the first batch (they block on the gate).
	time.Sleep(100 * time.Millisecond)
	return totalJobs
}

func waitForUploads(t *testing.T, backend *gatedUploadBackend, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		backend.mu.Lock()
		n := len(backend.uploaded)
		backend.mu.Unlock()
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			backend.mu.Lock()
			uploaded := append([]string(nil), backend.uploaded...)
			backend.mu.Unlock()
			t.Fatalf("uploaded %d/%d jobs — queued data lost (got %v)", n, want, uploaded)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestUploadWorkerDrainsQueueOnStop is a regression test: jobs already queued
// when the engine stops must be uploaded instead of dropped. Data loss here
// breaks the graceful-shutdown contract (Drain before Stop).
func TestUploadWorkerDrainsQueueOnStop(t *testing.T) {
	backend := &gatedUploadBackend{gate: make(chan struct{})}
	engine := NewEngine(backend, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine.Start(ctx)

	total := saturateUploadWorkerPool(t, engine)

	stopped := make(chan struct{})
	go func() {
		engine.Stop()
		close(stopped)
	}()

	// Release the backend: in-flight uploads finish, the shutdown drain must
	// pick up the queued remainder.
	close(backend.gate)

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("engine.Stop blocked — shutdown drain did not terminate")
	}
	waitForUploads(t, backend, total, time.Second)
}

// TestUploadWorkerDrainsQueueOnCancel pins the same guarantee for context
// cancellation: runClient/runServer cancel the engine context before Drain,
// so workers must survive ctx cancellation (their lifetime is bound to
// stopCh) and keep uploading queued jobs.
func TestUploadWorkerDrainsQueueOnCancel(t *testing.T) {
	backend := &gatedUploadBackend{gate: make(chan struct{})}
	engine := NewEngine(backend, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	engine.Start(ctx)
	t.Cleanup(engine.Stop)

	total := saturateUploadWorkerPool(t, engine)

	cancel()
	close(backend.gate)

	waitForUploads(t, backend, total, 5*time.Second)
}

// TestEngineDrain flushes pending session data to the backend. It mirrors the
// production order: the engine context is canceled before Drain.
func TestEngineDrain(t *testing.T) {
	backend := &dataTrackingBackend{}
	engine := NewEngine(backend, true, nil)
	engine.SetFlushRate(3600000) // prevent spontaneous flushLoop ticks (1 hour in ms)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine.Start(ctx)
	defer engine.Stop()

	session := NewSession("drain-test")
	session.txBuf = []byte("pending drain data")
	engine.sessionMu.Lock()
	engine.sessions[session.ID] = session
	engine.sessionMu.Unlock()

	cancel()
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	if err := engine.Drain(drainCtx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		backend.mu.Lock()
		total := int64(0)
		for _, n := range backend.uploadedData {
			total += n
		}
		backend.mu.Unlock()
		if total >= int64(len("pending drain data")) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Drain lost payload: uploaded %d bytes", total)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEnqueueGraceBoundedByDeadline(t *testing.T) {
	if got := enqueueGrace(context.Background(), 5*time.Second); got != 5*time.Second {
		t.Fatalf("no deadline: got %v, want 5s", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if got := enqueueGrace(ctx, 5*time.Second); got <= 0 || got > 2*time.Second {
		t.Fatalf("2s deadline: got %v, want (0, 2s]", got)
	}

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if got := enqueueGrace(expired, 5*time.Second); got != 0 {
		t.Fatalf("expired deadline: got %v, want 0", got)
	}

	long, cancelLong := context.WithTimeout(context.Background(), time.Minute)
	defer cancelLong()
	if got := enqueueGrace(long, 5*time.Second); got != 5*time.Second {
		t.Fatalf("long deadline: got %v, want 5s", got)
	}
}

// TestDrainWaitsForInFlightFlush pins the shutdown contract: Drain checks for
// pending data under flushMu, so bytes already extracted by a concurrent
// flushAll cannot look "already delivered" and then be orphaned by Stop.
func TestDrainWaitsForInFlightFlush(t *testing.T) {
	backend := &dataTrackingBackend{}
	engine := NewEngine(backend, true, nil)
	engine.SetFlushRate(3600000) // no spontaneous flush ticks

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine.Start(ctx)
	defer engine.Stop()

	session := NewSession("inflight-flush")
	session.mu.Lock()
	session.txBuf = []byte("inflight payload")
	session.mu.Unlock()
	engine.AddSession(session)

	extracted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFlush := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFlush()
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		engine.flushMu.Lock()
		// Simulate flushAll: payload is taken out of the session, but the
		// upload job is not queued yet.
		_, _, _, _ = session.ExtractTxBatch(true)
		close(extracted)
		<-release
		engine.uploadPending.Add(1)
		engine.uploadJobs <- uploadJob{filename: "inflight", data: []byte("inflight payload")}
		engine.flushMu.Unlock()
	}()
	<-extracted

	drainDone := make(chan error, 1)
	go func() {
		dctx, cancelDrain := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelDrain()
		drainDone <- engine.Drain(dctx)
	}()

	select {
	case err := <-drainDone:
		t.Fatalf("Drain returned before the in-flight flush completed: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	releaseFlush()

	select {
	case err := <-drainDone:
		if err != nil {
			t.Fatalf("Drain failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not finish after the flush completed")
	}
	<-producerDone
}

// TestEngineDrainTimeout verifies Drain returns ctx.Err() when data cannot
// be flushed within the timeout.
func TestEngineDrainTimeout(t *testing.T) {
	backend := &mockBackend{}
	engine := NewEngine(backend, true, nil)
	engine.SetFlushRate(3600000)

	// Do not start engine so uploadJobs has no consumers.

	// Saturate uploadJobs so flushAll cannot make progress.
	for i := 0; i < cap(engine.uploadJobs); i++ {
		engine.uploadJobs <- uploadJob{filename: fmt.Sprintf("filler-%d", i)}
	}

	session := NewSession("drain-timeout-test")
	session.txBuf = []byte("pending data")
	engine.sessionMu.Lock()
	engine.sessions[session.ID] = session
	engine.sessionMu.Unlock()

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelDrain()
	err := engine.Drain(drainCtx)
	if err == nil {
		t.Error("expected Drain to timeout")
	}
}

func TestBackendIdxDataRace(t *testing.T) {
	be := &mockBackend{}
	engine := NewEngine(be, true, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine.Start(ctx)
	t.Cleanup(engine.Stop)

	const numSessions = 100
	for i := range numSessions {
		s := NewSession(fmt.Sprintf("race-session-%d", i))
		s.TargetAddr = "example.com:80"
		s.mu.Lock()
		s.txBuf = []byte("data")
		s.mu.Unlock()
		engine.AddSession(s)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	ready := make(chan struct{})
	start := make(chan struct{})

	// Writer: ProcessRx writes BackendIdx on Seq=0 for each session
	go func() {
		close(ready)
		<-start
		defer wg.Done()
		for i := 0; i < numSessions; i++ {
			env := &Envelope{
				SessionID:  fmt.Sprintf("race-session-%d", i),
				Seq:        0,
				Payload:    []byte("hello"),
				BackendIdx: uint8(i % 4),
			}
			engine.sessionMu.RLock()
			s, exists := engine.sessions[fmt.Sprintf("race-session-%d", i)]
			engine.sessionMu.RUnlock()
			if exists {
				s.ProcessRx(env)
			}
		}
	}()

	// Reader: flushAll reads BackendIdx; re-seed txBuf after each call
	go func() {
		<-ready
		close(start)
		defer wg.Done()
		for iter := 0; iter < 50; iter++ {
			engine.flushAll(ctx, nil)
			for j := range numSessions {
				engine.sessionMu.RLock()
				s, exists := engine.sessions[fmt.Sprintf("race-session-%d", j)]
				engine.sessionMu.RUnlock()
				if exists {
					s.mu.Lock()
					s.txBuf = []byte("more data")
					s.mu.Unlock()
				}
			}
		}
	}()

	wg.Wait()
}

// TestRemoveSessionDataRace verifies that RemoveSession does not perform a data race
// on len(e.sessions) after releasing the sessionMu lock.
func TestRemoveSessionDataRace(_ *testing.T) {
	backend := &mockBackend{}
	engine := NewEngine(backend, true, nil)

	for i := 0; i < 100; i++ {
		s := NewSession(fmt.Sprintf("session-%d", i))
		engine.AddSession(s)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				engine.RemoveSession(fmt.Sprintf("session-%d", id*10+j))
			}
		}(i)
	}
	wg.Wait()
}

// TestFlushAllSplitsOversizedMux verifies that flushAll splits multiplexed
// envelopes into multiple files when the total exceeds the safe upload size,
// preventing silent truncation of data by WebDAV upload limits.
func TestFlushAllSplitsOversizedMux(t *testing.T) {
	be := &mockBackend{}
	engine := NewEngine(be, false, nil)
	engine.SetPollRate(50)
	engine.SetFlushRate(50)

	ctx, cancel := context.WithCancel(context.Background())
	defer engine.Stop()
	defer cancel()

	// Start the engine so upload workers are running
	engine.Start(ctx)
	time.Sleep(50 * time.Millisecond)

	// Bypass EnqueueTx backpressure by writing directly to txBuf.
	// Use small payloads (1MB) but enough sessions to exceed the 14MB split threshold.
	// All sessions share the same BackendIdx for multiplexing.
	payload := make([]byte, 1*1024*1024)
	for i := 0; i < 20; i++ {
		s := NewSession(fmt.Sprintf("session-%d", i))
		s.TargetAddr = "example.com:80"
		s.mu.Lock()
		s.txBuf = append(s.txBuf, payload...)
		s.mu.Unlock()
		engine.AddSession(s)
	}

	// Call flushAll directly (this runs in the test goroutine)
	engine.flushAll(ctx, nil)

	// Wait for upload workers to finish all queued jobs before checking.
	// Poll be.uploaded with timeout instead of relying on engine.Stop() —
	// closing stopCh may cause workers to abandon jobs still in the uploadJobs buffer.
	var uploadCount int
	for i := 0; i < 50; i++ {
		be.mu.Lock()
		uploadCount = len(be.uploaded)
		be.mu.Unlock()
		if uploadCount >= 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	engine.Stop()

	// 20 sessions × 1MB ≈ 20MB raw payload → must split into ≥2 files
	if uploadCount < 2 {
		t.Errorf("expected at least 2 uploaded files from oversized mux, got %d", uploadCount)
	}
}

// dataTrackingBackend records uploaded filenames AND their content fingerprints
// to prove that flushAll split does not lose data.
type dataTrackingBackend struct {
	mockBackend
	mu           sync.Mutex
	uploadedData map[string]int64 // filename → total bytes
}

func (d *dataTrackingBackend) UploadByIndex(_ context.Context, name string, data io.Reader, _ uint8) error {
	content, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.uploaded = append(d.uploaded, name)
	if d.uploadedData == nil {
		d.uploadedData = make(map[string]int64)
	}
	d.uploadedData[name] = int64(len(content))
	d.mu.Unlock()
	return nil
}

func TestJitterPollInterval(t *testing.T) {
	e := NewEngine(&mockBackend{}, true, nil)
	tests := []struct {
		name     string
		input    time.Duration
		minRatio float64
		maxRatio float64
	}{
		{"zero", 0, 0, 0},
		{"100ms", 100 * time.Millisecond, 0.25, 1.75},
		{"5s", 5 * time.Second, 0.25, 1.75},
		{"1h", time.Hour, 0.25, 1.75},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := 0; i < 100; i++ {
				got := e.jitterPollInterval(tt.input)
				if tt.input == 0 {
					if got != 0 {
						t.Fatalf("expected 0, got %v", got)
					}
					continue
				}
				ratio := float64(got) / float64(tt.input)
				if ratio < tt.minRatio || ratio > tt.maxRatio {
					t.Fatalf("jitter ratio %.4f out of range [%.2f, %.2f] for %v", ratio, tt.minRatio, tt.maxRatio, tt.input)
				}
			}
		})
	}
}

func TestJitterFlushInterval(t *testing.T) {
	e := NewEngine(&mockBackend{}, true, nil)
	for i := 0; i < 100; i++ {
		got := e.jitterFlushInterval(500 * time.Millisecond)
		if got == 0 {
			t.Fatal("flush jitter returned 0")
		}
		if got > 750*time.Millisecond || got < 250*time.Millisecond {
			t.Fatalf("flush jitter %v outside expected range [250ms, 750ms]", got)
		}
	}
	// Zero input
	if got := e.jitterFlushInterval(0); got != 0 {
		t.Errorf("expected 0 for zero input, got %v", got)
	}
}

// TestFlushAllDataIntegrity proves that NO data is silently lost during
// flushAll mux splitting. It creates 15 sessions × 1MB = 15MB of payload,
// triggers flushAll, then verifies the sum of bytes across all uploaded
// chunks at least equals the original total (overhead from envelope
// encoding adds extra bytes).
//
// Regression: mux split must preserve data across chunked uploads.
func TestFlushAllDataIntegrity(t *testing.T) {
	be := &dataTrackingBackend{}
	engine := NewEngine(be, false, nil)
	engine.SetPollRate(50)
	engine.SetFlushRate(50)

	ctx, cancel := context.WithCancel(context.Background())
	defer engine.Stop()
	defer cancel()

	engine.Start(ctx)
	time.Sleep(50 * time.Millisecond)

	// Create 15 sessions with 1MB each = 15MB total (enough to trigger split near 14MB)
	var expectedTotal int64
	for i := 0; i < 15; i++ {
		payload := make([]byte, 1*1024*1024)
		for j := range payload {
			payload[j] = byte(i)
		}
		s := NewSession(fmt.Sprintf("session-%d", i))
		s.TargetAddr = "example.com:80"
		s.mu.Lock()
		s.txBuf = append(s.txBuf, payload...)
		s.mu.Unlock()
		expectedTotal += int64(len(payload))
		engine.AddSession(s)
	}

	engine.flushAll(ctx, nil)
	time.Sleep(200 * time.Millisecond)
	engine.Stop()

	// Sum all uploaded bytes (includes envelope overhead: session ID,
	// seq number, target addr, binary headers — this is OK; we only
	// need to prove data was NOT lost, meaning uploaded >= expected)
	var uploadedTotal int64
	be.mu.Lock()
	for _, size := range be.uploadedData {
		uploadedTotal += size
	}
	fileCount := len(be.uploaded)
	be.mu.Unlock()

	if fileCount < 2 {
		t.Errorf("expected ≥2 chunked uploads, got %d — data integrity vulnerable to truncation", fileCount)
	}
	// uploaded must be at least expected (overhead makes it larger;
	// if uploaded < expected, data was silently truncated)
	if uploadedTotal < expectedTotal {
		t.Errorf("DATA LOSS: uploaded %d bytes, expected at least %d bytes (mux split lost data)", uploadedTotal, expectedTotal)
	}
}

// ctxAwareBackend fails storage calls as soon as the context is canceled,
// like the real WebDAV backend (http.NewRequestWithContext).
type ctxAwareBackend struct {
	mockBackend
	uploadedBytes int
}

func (m *ctxAwareBackend) Upload(ctx context.Context, _ string, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, _ := io.ReadAll(r)
	m.uploadedBytes += len(b)
	return nil
}

func (m *ctxAwareBackend) UploadByIndex(ctx context.Context, name string, r io.Reader, _ uint8) error {
	return m.Upload(ctx, name, r)
}

func (m *ctxAwareBackend) UploadAny(ctx context.Context, name string, r io.Reader) (uint8, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, m.Upload(ctx, name, r)
}

// TestDrainUploadsAfterContextCancel pins the shutdown contract: the engine
// context is canceled before Drain runs, but Drain must still upload the tx
// tail and must not report success while nothing was written.
func TestDrainUploadsAfterContextCancel(t *testing.T) {
	be := &ctxAwareBackend{}
	engine := NewEngine(be, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	engine.Start(ctx)

	s := NewSession("sess-drain")
	engine.AddSession(s)
	if err := s.EnqueueTxCtx(context.Background(), []byte("tail-data")); err != nil {
		t.Fatalf("EnqueueTxCtx: %v", err)
	}

	cancel()
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	if err := engine.Drain(drainCtx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	engine.Stop()

	if be.uploadedBytes == 0 {
		t.Fatalf("Drain reported success but uploaded nothing")
	}
}

// TestPaddingFrameTinyBuckets verifies every produced padding frame is a
// readable frame (clean io.EOF), including buckets smaller than the overhead.
func TestPaddingFrameTinyBuckets(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  bytes.Repeat([]byte{0x01}, 32),
		HMacKey: bytes.Repeat([]byte{0x02}, 32),
	}
	for bucket := 1; bucket <= 128; bucket++ {
		var buf bytes.Buffer
		if err := writePaddingFrame(&buf, cfg, bucket, 1<<20, nil); err != nil {
			t.Fatalf("bucket %d: %v", bucket, err)
		}
		if buf.Len() > 1<<20 {
			t.Fatalf("bucket %d: size %d exceeds max", bucket, buf.Len())
		}
		if buf.Len() > 0 {
			if _, err := decodeEnvelopeWithCrypto(&buf, cfg, nil, nil); err != io.EOF {
				t.Fatalf("bucket %d: padding frame is not a clean end of stream: %v", bucket, err)
			}
		}
	}
}

// TestProcessRxSerializesDelivery pins the ordering guarantee: a second
// ProcessRx must not commit a later sequence while the first is still
// delivering, otherwise RxChan can receive N+1 before N.
func TestProcessRxSerializesDelivery(t *testing.T) {
	s := NewSession("sess-order")
	// Fill the channel so the first delivery blocks while it holds processMu.
	capChan := cap(s.RxChan)
	for i := 0; i < capChan; i++ {
		s.RxChan <- []byte("filler")
	}

	done := make(chan struct{})
	go func() {
		s.ProcessRx(&Envelope{SessionID: s.ID, Seq: 0, Payload: []byte("A")})
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		seq := s.rxSeq
		s.mu.Unlock()
		if seq == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("seq 0 was not committed")
		}
		time.Sleep(time.Millisecond)
	}

	second := make(chan struct{})
	go func() {
		s.ProcessRx(&Envelope{SessionID: s.ID, Seq: 1, Payload: []byte("B")})
		close(second)
	}()

	// While seq 0 is blocked on the full channel, seq 1 must not commit.
	time.Sleep(50 * time.Millisecond)
	s.mu.Lock()
	seq := s.rxSeq
	s.mu.Unlock()
	if seq != 1 {
		t.Fatalf("concurrent ProcessRx bypassed serialization: rxSeq=%d, want 1", seq)
	}

	// Unblock seq 0, then drain the fillers it queued behind: A must come
	// before B because the channel is FIFO and seq 0 holds processMu.
	for i := 0; i < capChan; i++ {
		if got := <-s.RxChan; string(got) != "filler" {
			t.Fatalf("unexpected fifo head %q", got)
		}
	}
	if got := <-s.RxChan; string(got) != "A" {
		t.Fatalf("first delivered payload = %q, want A", got)
	}
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("second ProcessRx did not finish after unblocking")
	}
	if got := <-s.RxChan; string(got) != "B" {
		t.Fatalf("second delivered payload = %q, want B", got)
	}
	<-done
}

// TestPaddingFrameWithoutCrypto: without encryption there is no frame to
// authenticate, so padding is a no-op.
func TestPaddingFrameWithoutCrypto(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("payload")
	if err := writePaddingFrame(&buf, nil, 4096, 1<<20, nil); err != nil {
		t.Fatalf("writePaddingFrame(nil cfg): %v", err)
	}
	if got := buf.String(); got != "payload" {
		t.Errorf("padding must not touch the buffer without crypto, got %q", got)
	}
}

func TestAcceptsTimestamp(t *testing.T) {
	now := uint64(time.Now().UnixMilli())
	if !acceptsTimestamp(now) {
		t.Error("fresh timestamp rejected")
	}
	if acceptsTimestamp(uint64(time.Now().Add(-time.Hour).UnixMilli())) {
		t.Error("stale timestamp accepted (replay)")
	}
	if acceptsTimestamp(uint64(time.Now().Add(time.Hour).UnixMilli())) {
		t.Error("far-future timestamp accepted")
	}
	if !acceptsTimestamp(0) {
		t.Error("unset timestamp must be accepted (tests/legacy)")
	}
}

func TestPaddingFrameDecodesCleanly(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  bytes.Repeat([]byte{0x01}, 32),
		HMacKey: bytes.Repeat([]byte{0x02}, 32),
	}
	aad := []byte("rTESTPADDING")
	var buf bytes.Buffer
	env := Envelope{SessionID: "sess", Seq: 7, Payload: []byte("payload")}
	if err := env.encodeWithCrypto(&buf, cfg, nil, aad); err != nil {
		t.Fatalf("encode: %v", err)
	}
	before := buf.Len()
	if err := writePaddingFrame(&buf, cfg, 4096, 1<<20, aad); err != nil {
		t.Fatalf("writePaddingFrame: %v", err)
	}
	if buf.Len() <= before {
		t.Fatalf("padding frame not written: %d -> %d", before, buf.Len())
	}

	got, err := decodeEnvelopeWithCrypto(&buf, cfg, nil, aad)
	if err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if got.Seq != env.Seq || string(got.Payload) != "payload" {
		t.Errorf("decoded envelope = seq %d payload %q", got.Seq, got.Payload)
	}
	// The padding frame must terminate the stream as a clean EOF, not as a
	// decode error that makes processDownload retry the file.
	if _, err := decodeEnvelopeWithCrypto(&buf, cfg, nil, aad); err != io.EOF {
		t.Fatalf("padding frame must end the stream cleanly, got err=%v", err)
	}
}

func TestPaddingFrameRespectsMaxSize(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  bytes.Repeat([]byte{0x01}, 32),
		HMacKey: bytes.Repeat([]byte{0x02}, 32),
	}
	var buf bytes.Buffer
	buf.Write(make([]byte, 65000))
	if err := writePaddingFrame(&buf, cfg, 4096, 65536, nil); err != nil {
		t.Fatalf("writePaddingFrame: %v", err)
	}
	if buf.Len() <= 65000 {
		t.Errorf("no padding frame written: %d", buf.Len())
	}
	if buf.Len() > 65536 {
		t.Errorf("buf.Len()=%d > maxSize=65536", buf.Len())
	}

	var full bytes.Buffer
	full.Write(make([]byte, 65536))
	if err := writePaddingFrame(&full, cfg, 4096, 65536, nil); err != nil {
		t.Fatalf("writePaddingFrame at max: %v", err)
	}
	if full.Len() != 65536 {
		t.Errorf("padding beyond max: got %d, want 65536", full.Len())
	}
}

// TestIndividualSetters verifies that individual setters work and
// that zero values do not override already-set values.
func TestIndividualSetters(t *testing.T) {
	engine := NewEngine(&mockBackend{}, true, nil)
	engine.SetPaddingSize(65536)
	engine.SetHoldMax(2000)

	if engine.PaddingSize != 65536 {
		t.Errorf("PaddingSize = %d, want 65536", engine.PaddingSize)
	}
	if engine.HoldMax != 2*time.Second {
		t.Errorf("HoldMax = %v, want 2s", engine.HoldMax)
	}

	// Zero values should not change defaults
	engine.SetPaddingSize(0)
	engine.SetHoldMax(0)
	if engine.PaddingSize != 65536 {
		t.Errorf("PaddingSize changed on zero set")
	}
}

func TestHoldDelayRange(t *testing.T) {
	engine := NewEngine(&mockBackend{}, false, nil)
	engine.HoldMax = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var maxDelay time.Duration
	for i := 0; i < 30; i++ {
		start := time.Now()
		engine.flushAll(ctx, nil)
		d := time.Since(start)
		if d > maxDelay {
			maxDelay = d
		}
	}
	if maxDelay >= engine.HoldMax+time.Millisecond {
		t.Errorf("max delay %v exceeds HoldMax %v", maxDelay, engine.HoldMax)
	}
	if maxDelay < engine.HoldMax/4 {
		t.Errorf("max delay %v is too small for HoldMax %v — hold delay likely disabled", maxDelay, engine.HoldMax)
	}
}

func TestHoldDelayDisabledOnClient(t *testing.T) {
	engine := NewEngine(&mockBackend{}, true, nil)
	engine.HoldMax = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	engine.flushAll(ctx, nil)
	elapsed := time.Since(start)
	if elapsed > time.Millisecond {
		t.Errorf("client-side engine had non-trivial hold delay: %v", elapsed)
	}
}

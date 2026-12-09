package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

var ErrTooManyConns = fmt.Errorf("too many concurrent connections")

// VirtualConn acts as a bridge fulfilling the net.Conn interface for use by standard
// SOCKS5 libraries, but routing data covertly through the WebDAV Session.
//
// Lock ordering: mu and deadlineMu guard disjoint fields and are never held
// simultaneously. Neither mu nor deadlineMu is ever held during a call into
// Session (session.mu is acquired only after releasing VirtualConn locks).
type VirtualConn struct {
	ctx     context.Context
	session *Session
	engine  *Engine
	readBuf []byte
	mu      sync.Mutex
	onClose func()

	readDeadline  time.Time
	writeDeadline time.Time
	deadlineMu    sync.Mutex

	closeOnce sync.Once     // prevents double-close deadlock
	readWake  chan struct{} // closed on Close() to unblock Read
}

func NewVirtualConnWithOnClose(ctx context.Context, s *Session, e *Engine, fn func()) *VirtualConn {
	if ctx == nil {
		ctx = context.Background()
	}
	return &VirtualConn{
		ctx:      ctx,
		session:  s,
		engine:   e,
		onClose:  fn,
		readWake: make(chan struct{}),
	}
}

func (v *VirtualConn) Read(b []byte) (n int, err error) {
	for {
		v.mu.Lock()
		if len(v.readBuf) > 0 {
			n = copy(b, v.readBuf)
			v.readBuf = v.readBuf[n:]
			v.mu.Unlock()
			return n, nil
		}
		v.mu.Unlock()

		data, err := v.readRxChan()
		if err != nil {
			return 0, err
		}

		if len(data) > 0 {
			v.mu.Lock()
			n = copy(b, data)
			if n < len(data) {
				v.readBuf = data[n:]
			}
			v.mu.Unlock()
			return n, nil
		}

		// 0-byte heartbeat: wait for wake signal or timeout
		select {
		case <-v.readWake:
		case <-time.After(time.Millisecond):
		}

		v.session.mu.Lock()
		closed := v.session.closed
		v.session.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
	}
}

func (v *VirtualConn) readRxChan() ([]byte, error) {
	v.deadlineMu.Lock()
	rd := v.readDeadline
	if rd.IsZero() {
		v.deadlineMu.Unlock()
		select {
		case data, ok := <-v.session.RxChan:
			if !ok {
				return nil, io.EOF
			}
			return data, nil
		case <-v.readWake:
			select {
			case data, ok := <-v.session.RxChan:
				if ok {
					return data, nil
				}
			default:
			}
			return nil, io.EOF
		}
	}

	d := time.Until(rd)
	if d <= 0 {
		v.deadlineMu.Unlock()
		return nil, os.ErrDeadlineExceeded
	}

	v.deadlineMu.Unlock()

	// One timer per call: concurrent Reads on the same conn must not share
	// and reset each other's deadline timer (net.Conn allows concurrent calls).
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case data, ok := <-v.session.RxChan:
		if !ok {
			return nil, io.EOF
		}
		return data, nil
	case <-timer.C:
		return nil, os.ErrDeadlineExceeded
	case <-v.readWake:
		select {
		case data, ok := <-v.session.RxChan:
			if ok {
				return data, nil
			}
		default:
		}
		return nil, io.EOF
	}
}

func (v *VirtualConn) Write(b []byte) (n int, err error) {
	if len(b) == 0 {
		return 0, nil
	}

	v.deadlineMu.Lock()
	wd := v.writeDeadline
	v.deadlineMu.Unlock()
	if !wd.IsZero() && time.Now().After(wd) {
		return 0, os.ErrDeadlineExceeded
	}

	v.session.mu.Lock()
	closed := v.session.closed
	v.session.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}

	// Honor the write deadline while blocked on backpressure, not just before
	// the call: EnqueueTxCtx selects on ctx.Done.
	ctx := v.ctx
	if !wd.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, wd)
		defer cancel()
	}
	n, err = v.session.EnqueueTxN(ctx, b)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return n, os.ErrDeadlineExceeded
		}
		return n, err
	}
	return n, nil
}

func (v *VirtualConn) Close() error {
	v.closeOnce.Do(func() {
		v.session.mu.Lock()
		v.session.closed = true
		v.session.mu.Unlock()
		v.session.wakeupTx()
		close(v.readWake)

		if v.onClose != nil {
			v.onClose()
		}
	})

	// Session data remains in engine for flushLoop to upload remaining
	// txBuf and send close envelope. Engine.flushAll handles removal.
	return nil
}

func (v *VirtualConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 65535}
}
func (v *VirtualConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 65535}
}
func (v *VirtualConn) SetDeadline(t time.Time) error {
	v.deadlineMu.Lock()
	v.readDeadline = t
	v.writeDeadline = t
	v.deadlineMu.Unlock()
	return nil
}
func (v *VirtualConn) SetReadDeadline(t time.Time) error {
	v.deadlineMu.Lock()
	v.readDeadline = t
	v.deadlineMu.Unlock()
	return nil
}
func (v *VirtualConn) SetWriteDeadline(t time.Time) error {
	v.deadlineMu.Lock()
	v.writeDeadline = t
	v.deadlineMu.Unlock()
	return nil
}

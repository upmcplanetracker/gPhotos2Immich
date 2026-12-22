// Package stall ends network transfers that stop making progress. Large videos
// make an overall timeout useless (any limit is either too short for them or
// too long for everything else), but without one a connection that goes silent
// blocks its reader forever and with it the whole sync loop.
package stall

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

// ErrStalled replaces the cancellation error of a transfer that was ended
// because no data moved for the idle limit.
var ErrStalled = errors.New("transfer stalled: no data for too long")

// DefaultIdle is how long a transfer may go without moving any data.
const DefaultIdle = 2 * time.Minute

// Watchdog cancels a request when it is not touched for the idle limit.
type Watchdog struct {
	idle   time.Duration
	cancel context.CancelFunc
	timer  *time.Timer
	fired  atomic.Bool
}

// NewWatchdog starts a running watchdog that calls cancel when it expires.
func NewWatchdog(cancel context.CancelFunc, idle time.Duration) *Watchdog {
	w := &Watchdog{idle: idle, cancel: cancel}
	w.timer = time.AfterFunc(idle, func() {
		w.fired.Store(true)
		cancel()
	})
	return w
}

// Touch restarts the idle limit.
func (w *Watchdog) Touch() { w.timer.Reset(w.idle) }

// Pause stops the clock while the caller, not the network, is the slow side.
func (w *Watchdog) Pause() { w.timer.Stop() }

// Err returns ErrStalled in place of err when the watchdog ended the transfer.
func (w *Watchdog) Err(err error) error {
	if err != nil && w.fired.Load() {
		return ErrStalled
	}
	return err
}

// body times only the reads of a response body, so a consumer that is busy
// between reads is never mistaken for a dead connection.
type body struct {
	io.ReadCloser
	w *Watchdog
}

// Body wraps a response body so a read that gets no data for the idle limit
// fails with ErrStalled. Closing it stops w and releases the request context.
func Body(rc io.ReadCloser, w *Watchdog) io.ReadCloser {
	w.Pause()
	return &body{ReadCloser: rc, w: w}
}

func (b *body) Read(p []byte) (int, error) {
	b.w.Touch()
	n, err := b.ReadCloser.Read(p)
	b.w.Pause()
	if err == io.EOF {
		return n, err
	}
	return n, b.w.Err(err)
}

func (b *body) Close() error {
	b.w.Pause()
	err := b.ReadCloser.Close()
	b.w.cancel()
	return err
}

// source times the gaps between reads of a request body: the HTTP transport
// only asks for more data once the server has accepted what it was sent.
type source struct {
	io.Reader
	w *Watchdog
}

// Source wraps a request body so an upload whose receiver stops accepting data
// is cancelled. The clock stops at the end of the body; the response header
// timeout of the transport covers the wait for the answer.
func Source(r io.Reader, w *Watchdog) io.Reader { return &source{Reader: r, w: w} }

func (s *source) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if err != nil {
		s.w.Pause()
	} else {
		s.w.Touch()
	}
	return n, err
}

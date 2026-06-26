package httpapi

import (
	"context"
	"time"

	"agent-gateway/internal/gateway"
)

// Limiter bounds concurrent CLI runs with a buffered channel and a bounded queue
// wait. A request that cannot get a slot before queueTimeout is rejected as
// overloaded rather than piling up.
type Limiter struct {
	sem          chan struct{}
	queueTimeout time.Duration
}

// NewLimiter builds a limiter of the given size and queue timeout. Size is
// clamped to a minimum of 1.
func NewLimiter(size int, queueTimeout time.Duration) *Limiter {
	if size < 1 {
		size = 1
	}
	return &Limiter{sem: make(chan struct{}, size), queueTimeout: queueTimeout}
}

// Acquire blocks for a slot, returning a classified error on queue timeout or
// client cancellation.
func (l *Limiter) Acquire(ctx context.Context) *gateway.RunError {
	timer := time.NewTimer(l.queueTimeout)
	defer timer.Stop()
	select {
	case l.sem <- struct{}{}:
		return nil
	case <-timer.C:
		return gateway.NewRunError(gateway.ErrOverloaded, "queue timeout waiting for a run slot")
	case <-ctx.Done():
		return gateway.NewRunError(gateway.ErrClientCancelled, "client cancelled while queued")
	}
}

// Release returns a slot. Call exactly once per successful Acquire.
func (l *Limiter) Release() { <-l.sem }

package server

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// Waiters keep their place when the owner changes the concurrency limit.
type requestQueue struct {
	mu             sync.Mutex
	limit, running int
	pending        []chan struct{}
}

func (q *requestQueue) dispatchLocked() {
	for q.running < q.limit && len(q.pending) > 0 {
		q.running++
		close(q.pending[0])
		q.pending = q.pending[1:]
	}
}

func (q *requestQueue) resize(limit int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.limit = max(1, limit)
	q.dispatchLocked()
}

func (q *requestQueue) acquire(ctx context.Context) error {
	q.mu.Lock()
	if len(q.pending) >= 100 {
		q.mu.Unlock()
		return errors.New("请求队列已满，请稍后重试")
	}
	ready := make(chan struct{})
	q.pending = append(q.pending, ready)
	q.dispatchLocked()
	q.mu.Unlock()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		q.mu.Lock()
		defer q.mu.Unlock()
		if i := slices.Index(q.pending, ready); i >= 0 {
			q.pending = slices.Delete(q.pending, i, i+1)
		} else {
			q.running--
			q.dispatchLocked()
		}
		return ctx.Err()
	}
}

func (q *requestQueue) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.running--
	q.dispatchLocked()
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"context"
	"errors"
	"sync"
)

// Health reports liveness and readiness for an optional probe handler.
// A failed dependency check affects readiness only. Boot exposes no routes.
// Check callbacks receive a context canceled when the probe or service stops.
func Health(ctx context.Context) (live, ready bool, err error) {
	return defaultBoot.health.status(ctx)
}

type health struct {
	mu     sync.Mutex
	live   bool
	checks []instance
	ctx    context.Context
	cancel context.CancelFunc
	active sync.WaitGroup
}

func (h *health) start() {
	h.mu.Lock()
	h.live = true
	h.mu.Unlock()
}

func (h *health) publish(components []instance) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ctx, h.cancel = context.WithCancel(context.Background())
	for _, c := range components {
		if c.Check != nil {
			h.checks = append(h.checks, c)
		}
	}
}

func (h *health) status(ctx context.Context) (bool, bool, error) {
	h.mu.Lock()
	if h.cancel == nil || len(h.checks) == 0 {
		live, ready := h.live, h.cancel != nil
		h.mu.Unlock()
		return live, ready, nil
	}
	checks, running := h.checks, h.ctx
	h.active.Add(1)
	h.mu.Unlock()
	defer h.active.Done()

	probe, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(running, cancel)
	defer stop()

	var result error
	for _, c := range checks {
		if running.Err() != nil || probe.Err() != nil {
			break
		}
		err := invoke(c.name, "check", func() error { return c.Check(probe) })
		result = errors.Join(result, err)
	}
	return true, running.Err() == nil && ctx.Err() == nil && result == nil, errors.Join(result, ctx.Err())
}

// Stop admitting checks before cancellation. Wait outside the lock so no
// adapter is still using a resource when deregistration begins.
func (h *health) stop() {
	h.mu.Lock()
	cancel := h.cancel
	h.ctx, h.cancel, h.checks = nil, nil, nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		h.active.Wait()
	}
}

func (h *health) close() {
	h.stop()
	h.mu.Lock()
	h.live = false
	h.mu.Unlock()
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package requestscope shares inbound metadata with generated clients.
// Only the serving goroutine can read the live context. Captured tasks
// retain neither the HTTP request nor a pooled GBL context.
package requestscope

import (
	"context"
	"net/http"
	"sync"
)

// Snapshot contains only data that may outlive the request. Trace must be
// detached from the server's context and its cancellation tree.
type Snapshot struct {
	Headers http.Header     // Shared read-only snapshot. Clone the map and values before editing.
	Trace   context.Context // Detached trace parent without the live request deadline.
}

type binding struct {
	Snapshot
	parent func() context.Context
}

func (b binding) empty() bool { return b.Headers == nil && b.Trace == nil && b.parent == nil }

type shard struct {
	sync.RWMutex
	active map[uint64]binding
}

var bindings [64]shard

func current() (*shard, uint64) {
	key := currentKey()
	// Goroutine addresses are aligned. Mix in higher bits before indexing.
	return &bindings[(key^(key>>8)^(key>>16))%uint64(len(bindings))], key
}

// Current returns the shared, read-only headers, or nil outside a request.
// Use Clone before modifying the map or any of its value slices.
func Current() http.Header { return lookup().Headers }

// Context supplies the live request deadline only on the serving goroutine.
func Context() context.Context {
	if parent := lookup().parent; parent != nil {
		return parent()
	}
	return context.Background()
}

// TraceContext returns the detached trace parent, including on a worker.
func TraceContext() context.Context { return lookup().Trace }

// Capture drops the live context before a task can leave the request.
func Capture() Snapshot { return lookup().Snapshot }

func lookup() binding {
	s, key := current()
	s.RLock()
	h := s.active[key]
	s.RUnlock()
	return h
}

// Run binds an already detached snapshot for the duration of fn. Nested calls,
// including those with nil headers, restore the previous binding on exit.
func Run(headers http.Header, fn func()) { Snapshot{Headers: headers}.Run(fn) }

// Run binds a detached snapshot to the current worker for one task.
func (h Snapshot) Run(fn func()) { h.RunRequest(nil, fn) }

// RunRequest binds the live context accessor only while the handler runs.
func (h Snapshot) RunRequest(parent func() context.Context, fn func()) {
	b := binding{h, parent}
	s, key := current()
	s.Lock()
	previous := s.active[key]
	if b.empty() && previous.empty() {
		s.Unlock()
		fn()
		return
	}
	if !b.empty() {
		if s.active == nil {
			s.active = make(map[uint64]binding)
		}
		s.active[key] = b
	} else {
		// An empty task must also mask any outer request on this worker.
		delete(s.active, key)
	}
	s.Unlock()

	// Always remove the entry before the runtime can recycle this goroutine.
	defer func() {
		s.Lock()
		if previous.empty() {
			delete(s.active, key)
		} else {
			s.active[key] = previous
		}
		s.Unlock()
	}()
	fn()
}

// Wrap captures the current headers now and binds them while fn runs later.
// It also works with an existing worker pool that accepts func() tasks.
func Wrap(fn func()) func() {
	if fn == nil {
		return nil
	}
	h := Capture()
	return func() { h.Run(fn) }
}

// WrapErr is the error-returning form of Wrap for task groups. Each invocation
// owns its result, even if the same captured task is run concurrently.
func WrapErr(fn func() error) func() error {
	if fn == nil {
		return nil
	}
	h := Capture()
	return func() (err error) {
		h.Run(func() { err = fn() })
		return err
	}
}

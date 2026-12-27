// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package lifecycle

import (
	"context"
	"net/http"
	"time"
)

// HTTP describes one server exchange or one logical client call. Subscribers
// may derive Context, populate Trace with detached propagation data and set
// Blocked. Only outbound headers may be changed. Never retain an exchange.
type HTTP struct {
	Client                  bool
	Method, Route, Service  string
	Context                 context.Context
	Trace                   context.Context
	Header                  http.Header
	Started                 time.Time
	Duration                time.Duration
	Status, Bytes, Attempts int
	Blocked, Panicked       bool
	Err                     error

	started bool
	finish  []func()
}

// Hook observes the start of an exchange and can return a completion callback.
type Hook func(*HTTP) func()

// Begin runs once, including when a request failed before route matching.
func (x *HTTP) Begin(hooks []Hook) {
	if x.started {
		return
	}
	x.started = true
	if x.Route == "" {
		x.Route = "<unmatched>"
	}
	for _, hook := range hooks {
		if done := hook(x); done != nil {
			x.finish = append(x.finish, done)
		}
	}
}

// End records the duration and unwinds the hooks in reverse registration order.
func (x *HTTP) End() {
	x.Duration = time.Since(x.Started)
	for i := len(x.finish) - 1; i >= 0; i-- {
		x.finish[i]()
	}
}

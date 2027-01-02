// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// HTTP describes one server exchange or one logical client call. Subscribers
// may derive Context, populate Trace with detached propagation data and set
// Blocked. Only outbound headers may be changed. Never retain an exchange.
type HTTP struct {
	Client                  bool            // True for an outbound logical call.
	Method, Route, Service  string          // HTTP verb, matched template and logical service name.
	Context                 context.Context // Live context for this exchange. Do not retain it.
	Trace                   context.Context // Detached propagation parent for asynchronous work.
	Header                  http.Header     // Inbound headers are read-only. Outbound hooks may add headers.
	Started                 time.Time       // Start of the logical operation, including retries.
	Duration                time.Duration   // Elapsed time at the start of completion callbacks.
	Status, Bytes, Attempts int             // Final status (zero without a response), body bytes (zero for HEAD), and client sends.
	Blocked, Panicked       bool            // A guard blocked dispatch, or a handler or observer panicked.
	Err                     error           // Final call or observer error, when available.

	started bool
	finish  []func()
}

var errHTTPCallback = errors.New("gbl: HTTP completion callback panicked")

// Hook observes the start of an exchange and can return a completion callback.
type Hook func(*HTTP) func()

// Begin runs once, including when a request failed before route matching.
func (x *HTTP) Begin(hooks []Hook) {
	if x.started {
		return
	}
	x.started = true
	// Client code cannot install cleanup until Begin returns. The server
	// already owns cleanup and must render the final status before End.
	completed := false
	defer func() {
		if !completed {
			x.Panicked = true
			if x.Client {
				x.End()
			}
		}
	}()
	if x.Route == "" {
		x.Route = "<unmatched>"
	}
	for _, hook := range hooks {
		if done := hook(x); done != nil {
			x.finish = append(x.finish, done)
		}
	}
	completed = true
}

// EndServer includes unmatched requests that never reached route dispatch.
// Their hooks begin after response rendering, outside the handler's recovery.
func (x *HTTP) EndServer(hooks []Hook) {
	if !x.started {
		x.complete(func() { x.Begin(hooks) })
	}
	x.End()
}

// End records the duration and unwinds the hooks in reverse registration order.
func (x *HTTP) End() {
	x.Duration = time.Since(x.Started)
	callbacks := x.finish
	x.finish = nil
	for i := len(callbacks) - 1; i >= 0; i-- {
		x.complete(callbacks[i])
	}
}

// Never let one observer suppress another observer or replace a business
// panic. Avoid logging callback data, which can contain private headers.
func (x *HTTP) complete(fn func()) {
	completed := false
	defer func() {
		if !completed {
			_ = recover()
			x.Panicked = true
			x.Err = errors.Join(x.Err, errHTTPCallback)
			slog.Error(errHTTPCallback.Error())
		}
	}()
	fn()
	completed = true
}

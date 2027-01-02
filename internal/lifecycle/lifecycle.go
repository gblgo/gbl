// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package lifecycle is the private boundary between the GBL engine and Boot.
// It must not import either implementation.
package lifecycle

import (
	"context"
	"net"
	"time"
)

// Settings contains request hooks and server overrides. Nil server overrides
// preserve engine defaults, including when a zero would disable a timeout.
type Settings struct {
	HTTP              []Hook         // Observers in startup order.
	ClientScope       bool           // Bind the live request context for synchronous adapters.
	Port              *string        // Decimal port. Zero requests an ephemeral port.
	CertFile          *string        // TLS certificate chain, paired with KeyFile.
	KeyFile           *string        // TLS private key, paired with CertFile.
	ReadTimeout       *time.Duration // Maximum time to read the entire request.
	ReadHeaderTimeout *time.Duration // Header read budget. Zero inherits ReadTimeout.
	WriteTimeout      *time.Duration // Response budget, renewed per SSE frame.
	IdleTimeout       *time.Duration // Maximum keep-alive idle time. Zero inherits ReadTimeout.
	ShutdownTimeout   *time.Duration // signal shutdown and startup rollback
}

// Lifecycle owns components for one Run. Calls are serialized. Implementations
// must honor cancellation promptly and must not synchronously call Shutdown.
// Contexts bound the operation, not the lifetime of the components.
type Lifecycle interface {
	// Prepare may return nil for the default settings. Track partial startup
	// so Close can release acquired resources even when Prepare fails.
	Prepare(context.Context) (*Settings, error)
	// Ready receives the actual bound address once HTTP(S) is serving.
	Ready(context.Context, net.Addr) error
	// Stopping undoes Ready (including partial registration) before HTTP drain.
	// It is skipped when Ready was never entered.
	Stopping(context.Context) error
	// Close releases components in reverse order after drain or on rollback.
	// During forced shutdown the context may already be expired.
	Close(context.Context) error
}

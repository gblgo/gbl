// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

// lifecycleRun exists only when an integration was registered. The engine
// publishes it under startMu at the same time as the single-use Run claim.
type lifecycleRun struct {
	hooks   lifecycle.Lifecycle
	startup context.Context
	cancel  context.CancelFunc
	grace   atomic.Int64 // signal handling may begin before Prepare returns

	// An early Shutdown supplies its own cleanup deadline, under startMu.
	earlyStop context.Context
	earlyErr  error // published by closing startDone

	// startMu coordinates entry into Ready with startup cancellation.
	// After cancellation, the readyDone field no longer changes.
	// Closing the channel signals that Ready has finished and Stopping can begin.
	readyDone   chan struct{}
	forced      chan struct{} // unblocks Run after forced transport shutdown
	forcing     atomic.Bool
	stopResult  chan error
	closeResult chan error
	stopping    bool // protected by shutdownMu, including retries
}

func newLifecycleRun(hooks lifecycle.Lifecycle) *lifecycleRun {
	ctx, cancel := context.WithCancel(context.Background())
	l := &lifecycleRun{hooks: hooks, startup: ctx, cancel: cancel, forced: make(chan struct{})}
	l.grace.Store(int64(shutdownGracePeriod))
	return l
}

// prepareLifecycle runs outside engine locks. A concurrent Shutdown can cancel
// a remote configuration read and wait for rollback via startDone.
func (e *engine) prepareLifecycle() {
	l := e.life
	settings, err := l.hooks.Prepare(l.startup)
	if l.startup.Err() != nil {
		return
	}
	if err != nil {
		e.failStartup(fmt.Errorf("gbl: lifecycle Prepare: %w", err))
	}
	if settings != nil && settings.ShutdownTimeout != nil {
		if *settings.ShutdownTimeout < 0 {
			e.failStartup("gbl: ShutdownTimeout must not be negative")
		}
		l.grace.Store(int64(*settings.ShutdownTimeout))
	}
	if settings != nil {
		e.httpHooks = settings.HTTP
		e.clientScope = settings.ClientScope
	}
	e.prepareConfig(settings)
	e.prepareWeb(l.hooks)
}

// prepareWeb runs before route compilation. The optional interface keeps
// existing lifecycle implementations and the public registration freeze intact.
func (e *engine) prepareWeb(hooks lifecycle.Lifecycle) {
	web, ok := hooks.(interface {
		AssembleWeb(func() []Route) ([]HandlerFunc, []Route, error)
	})
	if !ok {
		return
	}
	guards, extra, err := web.AssembleWeb(func() []Route {
		routes := make([]Route, 0, len(e.routeMetaSlice))
		for _, m := range e.routeMetaSlice {
			routes = append(routes, Route{
				Method:     methodNames[m.method],
				Path:       normalizedPath(strings.TrimSpace(m.path)),
				Handler:    m.fn,
				ParamNames: slices.Clone(m.paramNames),
				Doc:        m.doc.clone(),
			})
		}
		return routes
	})
	if err != nil {
		e.failStartup(err)
	}
	if len(guards) > 0 {
		e.middlewares = slices.Concat(guards, e.middlewares)
	}
	for _, route := range extra {
		method, ok := methodOf(route.Method)
		if !ok {
			e.failStartup("gbl: unsupported component route method " + route.Method)
		}
		e.registerDocumentedRoute(method, route.Path, route.Handler, route.ParamNames, route.Doc)
	}
}

// A cleanup panic must not skip later phases or mask an earlier startup failure.
// The completion flag also covers panic(nil) with GODEBUG=panicnil=1.
func callLifecycle(stage string, fn func() error) (err error) {
	completed := false
	defer func() {
		if !completed {
			err = fmt.Errorf("gbl: lifecycle %s panicked: %s", stage, formatPanicValue(recover()))
		}
	}()
	err = fn()
	completed = true
	if err != nil {
		return fmt.Errorf("gbl: lifecycle %s: %w", stage, err)
	}
	return nil
}

func (l *lifecycleRun) close(ctx context.Context) error {
	return callLifecycle("Close", func() error { return l.hooks.Close(ctx) })
}

// rollbackPreparation runs only before the server is published. Shutdown
// cannot enter drainServer until this has completed and startDone closes.
func (e *engine) rollbackPreparation() {
	l := e.life
	e.startMu.Lock()
	l.cancel()
	early := l.earlyStop
	l.earlyStop = nil
	e.startMu.Unlock()
	if early != nil {
		l.earlyErr = l.close(early)
		e.shutdownDone.Store(true)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(l.grace.Load()))
	defer cancel()
	if err := l.close(ctx); err != nil {
		e.logger.Warn("startup rollback failed", "error", err)
	}
}

// serveWithLifecycle waits for net/http to finish listener and TLS setup.
// BaseContext runs once, after the server tracks its listener and just before
// the accept loop. Ready can make a real HTTP request without blocking Serve.
func (e *engine) serveWithLifecycle(server *http.Server, ln net.Listener) error {
	l := e.life
	accepting := make(chan struct{})
	server.BaseContext = func(net.Listener) context.Context {
		close(accepting)
		return context.Background()
	}
	served := make(chan error, 1)
	go func() {
		err := e.serve(server, ln)
		l.cancel() // also interrupt Ready on an unexpected listener failure
		served <- err
	}()
	select {
	case err := <-served:
		return err
	case <-accepting:
	}

	e.startMu.Lock()
	if l.startup.Err() != nil {
		e.startMu.Unlock()
		return <-served
	}
	l.readyDone = make(chan struct{})
	e.startMu.Unlock()

	var err error
	go func() {
		defer close(l.readyDone)
		err = callLifecycle("Ready", func() error {
			// Publish the actual listener settings, including explicit SetConfig
			// overrides. Adapters can still advertise a different public scheme.
			return l.hooks.Ready(context.WithValue(l.startup, http.ServerContextKey, server), ln.Addr())
		})
	}()
	select {
	case <-l.readyDone:
	case <-l.forced:
		return <-served
	}
	if l.startup.Err() == nil {
		if err != nil {
			// A failed registration may have partially succeeded. Undo it and
			// join the serving goroutine before reporting the startup failure.
			e.shutdownWithTimeout()
			<-served
			e.failStartup(err)
		}
		e.logStartupSuccess()
	}
	return <-served
}

func (e *engine) cancelStartup() {
	e.startMu.Lock()
	e.shutdownStarted.Store(true)
	e.life.cancel()
	e.startMu.Unlock()
}

// closeComponents runs under shutdownMu after a full or forced drain.
// A timed-out caller leaves one owner of Close. A retry joins that owner,
// even if the first caller's context was already canceled.
func (e *engine) closeComponents(ctx context.Context, force bool) error {
	l := e.life
	if l.closeResult == nil {
		l.closeResult = make(chan error, 1)
		go func() { l.closeResult <- l.close(ctx) }()
	}
	var err error
	if force {
		err = <-l.closeResult
	} else {
		select {
		case err = <-l.closeResult:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.shutdownDone.Store(true)
	if err != nil {
		e.logger.Warn("component cleanup failed", "error", err)
	}
	return err
}

// stopRegistration is called with shutdownMu held and startup canceled. Never
// overlap deregistration with a still-pending Ready, even on a shutdown retry.
func (l *lifecycleRun) stopRegistration(ctx context.Context, force bool) error {
	if l.readyDone == nil || l.stopping {
		return nil
	}
	if !force {
		select {
		case <-l.readyDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	} else {
		<-l.readyDone
	}
	// A timeout leaves exactly one owner of Stopping. A retry waits for
	// that owner and cannot close resources still used by health probes.
	if l.stopResult == nil {
		l.stopResult = make(chan error, 1)
		go func() { l.stopResult <- callLifecycle("Stopping", func() error { return l.hooks.Stopping(ctx) }) }()
	}
	var err error
	if force {
		err = <-l.stopResult
	} else {
		select {
		case err = <-l.stopResult:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	l.stopping = true
	return err
}

// watchSignals is installed before potentially blocking component preparation
// for integrated applications. Standalone servers retain the original timing.
func (e *engine) watchSignals() func() {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-stop:
			e.shutdownWithTimeout()
		case <-done:
		}
	}()
	return func() {
		signal.Stop(stop)
		close(done)
		<-exited
	}
}

// Signals and abnormal service exits have a bounded grace period. A manual
// Shutdown, in contrast, leaves active connections and dependencies retryable.
func (e *engine) shutdownWithTimeout() {
	timeout := shutdownGracePeriod
	if e.life != nil {
		timeout = time.Duration(e.life.grace.Load())
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := e.shutdown(ctx)
	if err == nil || e.shutdownDone.Load() {
		return
	}

	e.startMu.Lock()
	server := e.server
	ln := e.startupListener
	e.startMu.Unlock()
	if server == nil {
		return // pre-publication rollback belongs to Run
	}
	e.logger.Warn("graceful shutdown failed; forcing connections closed", "error", err)
	_ = server.Close()
	if ln != nil {
		_ = ln.Close()
	}
	e.cancelStreams()
	e.hijacks.closeAll()
	if l := e.life; l != nil && l.forcing.CompareAndSwap(false, true) {
		e.cancelStartup()
		// Never race a slow Ready, health check or manual shutdown. Only this
		// finalizer may outlive the deadline, in order to release resources safely.
		go func() {
			// Run may already have returned while component cleanup was
			// outstanding. The last owner must release the logging sink.
			defer e.finishLogging()
			e.shutdownMu <- struct{}{}
			defer func() { <-e.shutdownMu }()
			if !e.shutdownDone.Load() {
				if stopErr := l.stopRegistration(ctx, true); stopErr != nil {
					e.logger.Warn("lifecycle shutdown failed", "error", stopErr)
				}
				_ = e.closeComponents(ctx, true)
			}
		}()
		close(l.forced)
	}
}

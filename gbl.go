// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package gbl serves HTTP routes compiled by the GBL CLI. Configure the
// engine before its single Run call. Explicit SetConfig settings take
// precedence over Boot. JSON inputs use exact field names by default.
package gbl

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

// engine owns generated routes, global middleware, lifecycle and runtime configuration.
type engine struct {
	// one routing tree per supported method (dynamic routes with path params)
	roots []*routeNode
	// registrations queued before generateRoute
	routeMetaSlice []*routeMeta
	// routesLoaded records whether the CLI-generated route table was installed.
	routesLoaded bool
	// clientHeaders enables inbound snapshots only for generated request hooks.
	clientHeaders bool
	clientScope   bool
	httpHooks     []lifecycle.Hook
	// global middleware shared by every compiled route
	middlewares []HandlerFunc

	// user hook that renders panic values
	panicProcessor PanicProcessor
	// sink for internal logs; installed once during serial initialization
	logger Logger
	// true once SetLogger has claimed the single custom Logger slot
	loggerCustom atomic.Bool
	// configSet records whether SetConfig claimed its single configuration slot.
	configSet atomic.Bool
	// corsSet records whether SetCorsConfig claimed its single configuration slot.
	corsSet atomic.Bool
	// compressSet records whether SetCompress claimed its single policy slot.
	compressSet atomic.Bool
	// maxBodySizeSet records whether SetMaxBodySize claimed its single-use slot.
	maxBodySizeSet atomic.Bool
	// maxFileSizeSet records whether SetMaxFileSize claimed its single-use slot.
	maxFileSizeSet atomic.Bool
	// maxUploadFileSizeSet records whether SetMaxUploadFileSize claimed its single-use slot.
	maxUploadFileSizeSet atomic.Bool
	// lifetime shared by every SSE stream and canceled when shutdown starts
	streamCtx context.Context

	// O(1) lookup for static routes (no path params)
	staticRoutes [methodCount]map[string]*routeHandler
	// runtime configuration; an explicit SetConfig snapshot wins over Boot
	cfg *Config
	// nil disables the CORS layer
	cors *CorsConfig
	// Published together with startupListener before startup logging.
	server *http.Server
	// startupListener lets Shutdown close the bound listener before Serve starts.
	startupListener net.Listener
	// owns connections removed from net/http by Hijack
	hijacks *hijackRegistry
	// cancels streamCtx so long-lived SSE handlers can drain
	cancelStreams context.CancelFunc

	// sync primitives
	// assemblyMu serializes the Run claim with every assembling mutation.
	assemblyMu sync.Mutex
	// guards server and startup-listener publication; net.Listen deliberately runs outside this lock
	startMu sync.Mutex
	// serializes shutdown attempts so Run can wait for an in-progress drain
	shutdownMu chan struct{}

	// runState makes the single-use claim atomic, independently of route generation
	runState atomic.Uint32
	// assemblyFailure prevents recursive logging when a Logger rejects assembly again.
	assemblyFailure atomic.Bool
	// startupFailure prevents recursive failStartup logging from a custom Logger.
	startupFailure atomic.Bool
	// closed when Run publishes its server and listener or aborts startup, unblocking an early Shutdown
	startDone chan struct{}
	// set once Shutdown owns the server, so startup logging and Serve can stop promptly
	shutdownStarted atomic.Bool
	// the server has been drained successfully; later Shutdown calls are no-ops
	shutdownDone atomic.Bool
	// life is nil for standalone HTTP applications.
	life *lifecycleRun
	// methodsByDepth holds one method mask per registered path depth for Allow probes.
	methodsByDepth []uint8
}

// shutdownGracePeriod bounds signal-triggered graceful shutdown.
const shutdownGracePeriod = 5 * time.Second

// runState values. A failed first Run still consumes the single-use claim, while
// runStateIdle alone allows Shutdown before Run starts without latching.
const (
	runStateIdle uint32 = iota
	// runStateStarting makes concurrent Run calls fail and lets Shutdown wait.
	runStateStarting
	// runStateRunning marks a published server.
	runStateRunning
	// runStateStopped permanently consumes the single-use Run claim.
	runStateStopped
)

// defaultEngine is the one and only engine, backing the entire package-level
// API. It is created through newEngine so the constructor has a single path.
var defaultEngine = newEngine()

// newEngine builds an empty engine with no routes and no hooks. Package-level
// operations use defaultEngine; additional instances remain internal.
func newEngine() *engine {
	streamCtx, cancelStreams := context.WithCancel(context.Background())
	e := &engine{
		roots:         make([]*routeNode, methodCount),
		logger:        newStdLogger(),
		cfg:           defaultConfig(),
		hijacks:       newHijackRegistry(),
		streamCtx:     streamCtx,
		cancelStreams: cancelStreams,
		startDone:     make(chan struct{}),
		shutdownMu:    make(chan struct{}, 1),
	}
	return e
}

// Run starts the single public engine on the configured address and blocks
// until it stops. Only the first call may start it; concurrent and subsequent
// calls panic with a duplicate-run diagnostic, even if the first startup fails.
//
// The GBL CLI supplies annotated handlers and parameter names at build time.
// Startup requires that generated table, even when it contains no routes.
// Route compilation reads neither executable DWARF nor application source files.
//
// On SIGINT or SIGTERM it performs a graceful shutdown instead of exiting
// abruptly: the listener closes and in-flight requests get a window to finish.
// Signal delivery is platform-specific: Windows typically raises only SIGINT,
// from Ctrl+C, and does not deliver SIGTERM, so a Windows service should call
// Shutdown from its own control handler rather than wait for a signal.
// Startup errors panic unless a custom Logger failure terminates the process.
func Run() { defaultEngine.run() }

// Shutdown gracefully stops the server started by Run, waiting for active
// requests until ctx expires. A successful shutdown also closes connections
// previously hijacked by handlers. It is safe to call more than once and from
// another goroutine than Run; a failed attempt can be retried for the remaining
// active connections. Calling it before Run starts returns http.ErrServerClosed.
// A call during component preparation cancels it and waits for rollback.
// Otherwise, Shutdown waits for server publication and drains the server.
// A listener that has not reached Serve is closed directly.
// It is also the portable stop path: on platforms where SIGTERM is not
// delivered, notably Windows, call it from the process's own shutdown hook.
func Shutdown(ctx context.Context) error { return defaultEngine.shutdown(ctx) }

// run is the instance-level counterpart of the package-level Run.
func (e *engine) run() { e.runWithLifecycle(lifecycle.Freeze()) }

func (e *engine) runWithLifecycle(hooks lifecycle.Lifecycle) {
	// Claim the engine before any startup work so concurrent callers cannot race
	// into route generation or net.Listen and produce a port error instead of the
	// single-use diagnostic.
	e.assemblyMu.Lock()
	e.startMu.Lock()
	claimed := e.runState.CompareAndSwap(runStateIdle, runStateStarting)
	if claimed && hooks != nil {
		e.life = newLifecycleRun(hooks)
	}
	e.startMu.Unlock()
	e.assemblyMu.Unlock()
	if !claimed {
		e.failStartup("gbl: Run called twice; the engine serves only once")
	}
	defer e.finishLogging()
	defer e.runState.Store(runStateStopped)

	// Startup failure must also release a Shutdown already waiting for publication.
	// The successful path closes the channel at publication instead of at Run exit.
	// The same deferred cleanup stops the signal watcher on every exit path.
	startDoneClosed := false
	var stopWatcher func()
	defer func() {
		if !startDoneClosed {
			close(e.startDone)
		}
		if stopWatcher != nil {
			stopWatcher()
		}
	}()

	if !e.routesLoaded {
		e.failStartup("gbl: generated routes are missing; use the GBL CLI to run, test or build")
	}

	if e.life != nil {
		stopWatcher = e.watchSignals()
		defer func() {
			if !startDoneClosed {
				e.rollbackPreparation()
			}
		}()
		e.prepareLifecycle()
		if e.life.startup.Err() != nil {
			return
		}
	}

	// Configuration is final before TLS loading, route compilation and bind.
	cfg := e.cfg
	server := e.configuredServer(cfg)

	// Build the routing trees from everything registered so far.
	e.generateRoute()

	// Listen outside startMu: callers may hold that publication lock while
	// waiting for the listener to become observable.
	ln, err := net.Listen("tcp", server.Addr)
	if err != nil {
		e.failStartup(err)
	}
	defer func() {
		e.startMu.Lock()
		e.startupListener = nil
		e.startMu.Unlock()
		_ = ln.Close()
	}()

	server.Handler = e.buildHandler()

	if stopWatcher == nil {
		stopWatcher = e.watchSignals()
	}

	// Publish ownership before invoking application logging. A custom Logger may
	// block indefinitely; Shutdown must still be able to close the bound listener
	// and prevent Run from later entering Serve on a server already being drained.
	e.startMu.Lock()
	if e.life != nil && e.life.startup.Err() != nil {
		e.startMu.Unlock()
		return
	}
	e.server = server
	e.startupListener = ln
	e.runState.Store(runStateRunning)
	close(e.startDone)
	startDoneClosed = true
	e.startMu.Unlock()

	// Each startup Logger call is a cancellation point. If Shutdown begins while
	// one is blocked, skip the remaining readiness output rather than reporting a
	// successful startup for a listener that shutdown already closed.
	if !e.shutdownStarted.Load() {
		e.printBanner(cfg, ln.Addr())
	}
	if !e.shutdownStarted.Load() {
		e.probeLogger()
	}
	if e.life == nil && !e.shutdownStarted.Load() {
		e.logStartupSuccess()
	}

	// Empty file names tell ServeTLS to use the certificate already installed in
	// TLSConfig, preserving HTTP/2 setup without reopening the key pair. When
	// shutdown won the startup race, use the same unwind path as a Serve that
	// observes http.ErrServerClosed, including waiting for the active drain.
	var serveErr error
	if e.shutdownStarted.Load() {
		serveErr = http.ErrServerClosed
	} else if e.life != nil {
		serveErr = e.serveWithLifecycle(server, ln)
	} else {
		serveErr = e.serve(server, ln)
	}

	// A manual Shutdown owns its own context, so Run waits for that attempt to
	// release shutdownMu before returning as well. Signal-watcher cleanup itself
	// is deferred above so startup panics cannot leave a registered watcher behind.
	if errors.Is(serveErr, http.ErrServerClosed) {
		// A caller with http.ServerContextKey can also stop net/http directly.
		// In that case no engine shutdown owns the components yet.
		if e.life != nil && !e.shutdownStarted.Load() {
			e.shutdownWithTimeout()
		}
		var forced <-chan struct{}
		if e.life != nil {
			forced = e.life.forced
		}
		select {
		case e.shutdownMu <- struct{}{}:
			<-e.shutdownMu
		case <-forced:
		}
	}

	// ErrServerClosed is the expected result of a graceful shutdown, not a
	// crash: only genuine failures propagate as a panic. An abnormal Serve exit
	// owns cleanup because there is no successful Shutdown path to drain it.
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		if e.life != nil {
			e.shutdownWithTimeout()
		} else {
			_ = server.Close()
			e.cancelStreams()
			e.hijacks.closeAll()
		}
		e.failStartup(serveErr)
	}
}

// Load TLS material before binding a port. Handler assembly follows route
// compilation and listener acquisition, as required by startup rollback.
func (e *engine) configuredServer(cfg *Config) *http.Server {
	var certificate tls.Certificate
	if cfg.useTLS {
		var err error
		certificate, err = tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			e.failStartup(err)
		}
	}
	server := &http.Server{
		Addr:              colon + cfg.Port,
		ReadTimeout:       cfg.ReadTimeout,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		// net/http would answer OPTIONS * with an empty 200; the engine answers it
		// with 204 and an Allow header listing every supported method.
		DisableGeneralOptionsHandler: true,
	}
	if cfg.useTLS {
		server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{certificate}}
	}
	return server
}

func (e *engine) serve(server *http.Server, ln net.Listener) error {
	if e.cfg.useTLS {
		return server.ServeTLS(ln, empty, empty)
	}
	return server.Serve(ln)
}

// shutdown is the instance-level counterpart of the package-level Shutdown.
func (e *engine) shutdown(ctx context.Context) error {
	defer e.finishLogging()
	if e.shutdownDone.Load() {
		return nil
	}
	// Taking startMu first preserves the before-Run behavior while also waiting for
	// any layer holding the publication lock. Never wait for startDone while holding
	// it: Run needs the lock to publish.
	e.startMu.Lock()
	state := e.runState.Load()
	server := e.server
	if state == runStateStarting && e.life != nil && e.life.startup.Err() == nil {
		e.life.earlyStop = ctx
		e.life.cancel()
	}
	e.startMu.Unlock()

	if state == runStateIdle && server == nil {
		return http.ErrServerClosed
	}
	if state == runStateStarting {
		select {
		case <-e.startDone:
			if e.life != nil && e.shutdownDone.Load() {
				return e.life.earlyErr // Run rolled back the canceled preparation
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	select {
	case e.shutdownMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-e.shutdownMu }()

	// Only a completed drain latches: an expired grace period or an interrupted
	// wait keeps remaining non-SSE connections alive, so the same call can be
	// made again. SSE streams are canceled as soon as shutdown starts.
	if e.shutdownDone.Load() {
		return nil
	}

	e.startMu.Lock()
	server = e.server
	listener := e.startupListener
	e.startMu.Unlock()
	if server == nil {
		return http.ErrServerClosed
	}

	return e.drainServer(ctx, server, listener)
}

// drainServer owns the fixed shutdown sequence after the drain lock is held.
// A failed drain leaves shutdownDone unset so a later call can retry it.
func (e *engine) drainServer(ctx context.Context, server *http.Server, listener net.Listener) error {
	// Publish shutdown before touching the server so a Run blocked in startup
	// logging can observe the request and skip Serve after the Logger returns.
	var stopErr error
	if e.life != nil {
		e.cancelStartup()
		stopErr = e.life.stopRegistration(ctx, false)
		if stopErr != nil {
			if !e.life.stopping {
				return stopErr // Ready is still running; a retry can finish stopping.
			}
			e.logger.Warn("lifecycle shutdown failed", "error", stopErr)
		}
	} else {
		e.shutdownStarted.Store(true)
	}
	e.cancelStreams()
	shutdownErr := server.Shutdown(ctx)
	if listener != nil {
		// Shutdown closes listeners registered with http.Server. During startup
		// Serve has not registered this one yet, so close it explicitly to release
		// the port even if the custom Logger remains blocked.
		_ = listener.Close()
		e.startMu.Lock()
		e.startupListener = nil
		e.startMu.Unlock()
	}
	if shutdownErr != nil {
		return shutdownErr
	}
	e.hijacks.closeAll()
	if e.life != nil {
		return errors.Join(stopErr, e.closeComponents(ctx, false))
	}
	e.shutdownDone.Store(true)
	return nil
}

// buildHandler assembles the http.Handler chain: the CORS layer wraps the
// engine only when a configuration has been registered.
func (e *engine) buildHandler() http.Handler {
	if e.cors == nil {
		return e
	}
	return newCorsHandler(e, e.cors)
}

// ServeHTTP lets an engine act directly as an http.Handler, delegating to the
// full request pipeline.
func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.serveHTTP(w, r)
}

// assertAssembling enforces the read-only contract after the Run claim and
// serializes assembling mutations. Route registration, middleware, loggers, CORS,
// panic renderers and size limits must all be set before Run. Once Run is claimed,
// those setters can no longer take effect, so a wrong registration order is logged
// and fails fast instead of being silently ignored.
func (e *engine) assertAssembling(op string) func() {
	e.assemblyMu.Lock()
	if e.runState.Load() != runStateIdle {
		e.assemblyMu.Unlock()
		e.failAssembling(op)
	}
	return e.assemblyMu.Unlock
}

// failAssembling records an API-order violation and then panics with the reason.
// A custom Logger failure terminates the process through its fatal path instead.
func (e *engine) failAssembling(op string) {
	reason := "gbl: " + op + " must be called before Run; the engine is read-only while serving"
	if !e.assemblyFailure.CompareAndSwap(false, true) {
		panic(reason)
	}
	defer e.assemblyFailure.Store(false)
	e.logger.Error("assembly rejected", "reason", reason)
	panic(reason)
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// engine holds all mutable framework state: the routing trees, the queued
// registrations, the middleware chain and the panic renderer.
//
// GBL exposes exactly one public engine — the package-level API (Get, Post,
// Group, Use, Run, ...) operates on the single defaultEngine behind the scenes,
// so registration and startup can never land on two different instances. The
// type stays unexported: it exists only so package tests can build
// isolated engines (each with its own routes and logger) without a listening
// port, by driving generateRoute and ServeHTTP directly.
type engine struct {
	// one routing tree per supported method (dynamic routes with path params)
	roots []*routeNode
	// registrations queued before generateRoute
	routeMetaSlice []*routeMeta
	// global chain, merged with each group at generation
	middlewares []HandlerFunc

	// user hook that renders panic values
	panicProcessor PanicProcessor
	// sink for internal logs; installed once during serial initialization
	logger Logger
	// true once SetLogger has claimed the single custom Logger slot
	loggerCustom atomic.Bool
	// configSet records whether SetConfig claimed its single configuration slot.
	configSet atomic.Bool
	// corsSet records whether SetCORS claimed its single configuration slot.
	corsSet atomic.Bool
	// compressSet records whether SetCompress claimed its single policy slot.
	compressSet atomic.Bool
	// maxBodySizeSet records whether the body limit was installed.
	maxBodySizeSet atomic.Bool
	// maxFileSizeSet records whether the multipart memory limit was installed.
	maxFileSizeSet atomic.Bool
	// maxUploadFileSizeSet records whether the upload file limit was installed.
	maxUploadFileSizeSet atomic.Bool
	// lifetime shared by every SSE stream and canceled when shutdown starts
	streamCtx context.Context

	// O(1) lookup for static routes (no path params)
	staticRoutes [methodCount]map[string]*routeHandler
	// runtime configuration; defaults until SetConfig installs a full replacement
	cfg *Config
	// nil disables the CORS layer
	cors *CorsConfig
	// dwarfIndex maps file:line positions to parameter names recovered from binary DWARF.
	dwarfIndex map[string]dwarfParamNames
	// dwarfIndexErr records why the last DWARF index build failed, so route
	// generation can report the real cause instead of the generic stripped-DWARF
	// guidance. It is written and read only during serial route generation.
	dwarfIndexErr error
	// handler positions collected before generation so DWARF indexes only relevant entries
	dwarfTargets map[string]struct{}
	// paramNameResolver lets tests force the production DWARF path explicitly.
	paramNameResolver func(reflect.Value) ([]string, bool, string)
	// server and startupListener are published by Run before startup logging;
	// startupListener keeps the bound listener visible to the Shutdown method
	// until Run exits.
	server          *http.Server
	startupListener net.Listener
	// owns connections removed from net/http by Hijack
	hijacks *hijackRegistry
	// cancels streamCtx so long-lived SSE handlers can drain
	cancelStreams context.CancelFunc

	// Process and network seams are per-engine so tests can inject failures on
	// an isolated engine instead of mutating process-wide state. newEngine fills
	// them with the standard library defaults; production never changes them.
	signalNotify        func(chan<- os.Signal, ...os.Signal)
	signalStop          func(chan<- os.Signal)
	netListen           func(network, address string) (net.Listener, error)
	shutdownGracePeriod time.Duration
	shutdownStart       func()
	gzipWriteAndClose   func(io.WriteCloser, []byte) (error, error)

	// sync primitives
	// assemblyMu serializes the Run claim with every assembling mutation.
	assemblyMu sync.RWMutex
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
}

// runState values. A failed first Run still consumes the single-use claim, while
// runStateIdle alone allows Shutdown before Run starts without latching.
const (
	// runStateIdle permits the first Run and a pre-start Shutdown.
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

// newEngine builds an empty engine with no routes and no hooks. It is internal:
// callers reach the framework through the package-level functions, while tests
// use it to stand up an isolated instance.
func newEngine() *engine {
	streamCtx, cancelStreams := context.WithCancel(context.Background())
	e := &engine{
		roots:               make([]*routeNode, methodCount),
		logger:              newStdLogger(),
		cfg:                 defaultConfig(),
		hijacks:             newHijackRegistry(),
		streamCtx:           streamCtx,
		cancelStreams:       cancelStreams,
		signalNotify:        signal.Notify,
		signalStop:          signal.Stop,
		netListen:           net.Listen,
		shutdownGracePeriod: 5 * time.Second,
		shutdownStart:       func() {},
		gzipWriteAndClose:   writeGzipAndClose,
		startDone:           make(chan struct{}),
		shutdownMu:          make(chan struct{}, 1),
	}
	return e
}

// Run starts the single public engine on the configured address and blocks
// until it stops. Only the first call may start it; concurrent and subsequent
// calls panic with a duplicate-run diagnostic, even if the first startup fails.
//
// On SIGINT or SIGTERM it performs a graceful shutdown instead of exiting
// abruptly: the listener closes and in-flight requests get a window to finish.
// Signal delivery is platform-specific: Windows typically raises only SIGINT,
// from Ctrl+C, and does not deliver SIGTERM, so a Windows service should call
// Shutdown from its own control handler rather than wait for a signal. Any
// fatal startup error panics, matching the existing framework contract.
func Run() { defaultEngine.run() }

// Shutdown gracefully stops the server started by Run, waiting for active
// requests until ctx expires. A successful shutdown also closes connections
// previously hijacked by handlers. It is safe to call more than once and from
// another goroutine than Run; a failed attempt can be retried for the remaining
// active connections. Calling it before Run starts returns http.ErrServerClosed.
// A call during startup waits for the server and listener to be published, then
// drains that server. A listener that has not reached Serve is closed directly.
// It is also the portable stop path: on platforms where SIGTERM is not
// delivered, notably Windows, call it from the process's own shutdown hook.
func Shutdown(ctx context.Context) error { return defaultEngine.shutdown(ctx) }

// run is the instance-level counterpart of the package-level Run.
func (e *engine) run() {
	// Claim the engine before any startup work so concurrent callers cannot race
	// into route generation or net.Listen and produce a port error instead of the
	// single-use diagnostic.
	e.assemblyMu.Lock()
	claimed := e.runState.CompareAndSwap(runStateIdle, runStateStarting)
	e.assemblyMu.Unlock()
	if !claimed {
		e.failStartup("gbl: Run called twice; the engine serves only once")
	}
	defer e.runState.Store(runStateStopped)

	// Startup failure must also release a Shutdown already waiting for publication.
	// The successful path closes the channel at publication instead of at Run exit.
	// The same deferred cleanup stops the signal watcher on every exit path.
	startDoneClosed := false
	var stop chan os.Signal
	var done, watcherDone chan struct{}
	defer func() {
		if !startDoneClosed {
			close(e.startDone)
		}
		if stop != nil {
			e.signalStop(stop)
			close(done)
			<-watcherDone
		}
	}()

	// The configuration is whatever SetConfig left on the engine, defaults
	// included. The kernel reads no file; an integration layer resolves its
	// own sources and calls SetConfig before Run. Load TLS material once and let
	// ServeTLS reuse it rather than reading the same files a second time.
	cfg := e.cfg
	var certificate tls.Certificate
	if cfg.useTLS {
		var err error
		certificate, err = tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			e.failStartup(err)
		}
	}

	// Build the routing trees from everything registered so far.
	e.generateRoute()

	// Listen outside startMu: callers may hold that publication lock while
	// waiting for the listener to become observable.
	addr := colon + cfg.Port
	ln, err := e.netListen("tcp", addr)
	if err != nil {
		e.failStartup(err)
	}
	defer func() {
		e.startMu.Lock()
		e.startupListener = nil
		e.startMu.Unlock()
		_ = ln.Close()
	}()

	server := &http.Server{
		Addr:              addr,
		Handler:           e.buildHandler(),
		ReadTimeout:       cfg.ReadTimeout,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
	if cfg.useTLS {
		server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{certificate}}
	}

	// A signal-triggered graceful shutdown makes Serve return ErrServerClosed;
	// without this watcher the signal would never initiate the drain. The done
	// channel lets the goroutine exit when Serve returns on its own (e.g. a manual
	// Shutdown), while watcherDone lets Run wait for any signal drain already in
	// progress before it returns.
	stop = make(chan os.Signal, 1)
	e.signalNotify(stop, syscall.SIGINT, syscall.SIGTERM)
	done = make(chan struct{})
	watcherDone = make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-stop:
			ctx, cancel := context.WithTimeout(context.Background(), e.shutdownGracePeriod)
			defer cancel()
			if err := e.shutdown(ctx); err != nil {
				e.logger.Warn("graceful shutdown failed; forcing connections closed", "error", err)
				_ = server.Close()
				e.hijacks.closeAll()
			}
		case <-done:
		}
	}()

	// Publish ownership before invoking application logging. A custom Logger may
	// block indefinitely; Shutdown must still be able to close the bound listener
	// and prevent Run from later entering Serve on a server already being drained.
	e.startMu.Lock()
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
	if !e.shutdownStarted.Load() {
		e.logStartupSuccess()
	}

	// Empty file names tell ServeTLS to use the certificate already installed in
	// TLSConfig, preserving HTTP/2 setup without reopening the key pair. When
	// shutdown won the startup race, use the same unwind path as a Serve that
	// observes http.ErrServerClosed, including waiting for the active drain.
	var serveErr error
	if e.shutdownStarted.Load() {
		serveErr = http.ErrServerClosed
	} else if cfg.useTLS {
		serveErr = server.ServeTLS(ln, empty, empty)
	} else {
		serveErr = server.Serve(ln)
	}

	// A manual Shutdown owns its own context, so Run waits for that attempt to
	// release shutdownMu before returning as well. Signal-watcher cleanup itself
	// is deferred above so startup panics cannot leave a registered watcher behind.
	if errors.Is(serveErr, http.ErrServerClosed) {
		e.shutdownMu <- struct{}{}
		<-e.shutdownMu
	}

	// ErrServerClosed is the expected result of a graceful shutdown, not a
	// crash: only genuine failures propagate as a panic. An abnormal Serve exit
	// owns cleanup because there is no successful Shutdown path to drain it.
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		_ = server.Close()
		e.cancelStreams()
		e.hijacks.closeAll()
		e.failStartup(serveErr)
	}
}

// shutdown is the instance-level counterpart of the package-level Shutdown.
func (e *engine) shutdown(ctx context.Context) error {
	if e.shutdownDone.Load() {
		return nil
	}
	e.shutdownStart()
	// Taking startMu first preserves the before-Run behavior while also waiting
	// behind a test or integration layer that deliberately holds the publication
	// lock. Never wait for startDone while holding it: Run needs the lock to publish.
	e.startMu.Lock()
	state := e.runState.Load()
	server := e.server
	e.startMu.Unlock()

	if state == runStateIdle && server == nil {
		return http.ErrServerClosed
	}
	if state == runStateStarting {
		select {
		case <-e.startDone:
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
	e.shutdownStarted.Store(true)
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

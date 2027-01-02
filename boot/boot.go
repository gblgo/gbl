// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package boot connects optional integration packages to GBL. Applications
// import their adapters, enable components in configuration and call gbl.Run.
package boot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/gblgo/gbl"
	"github.com/gblgo/gbl/boot/internal/snapshot"
	"github.com/gblgo/gbl/internal/lifecycle"
)

var defaultBoot coordinator

var clientHooks atomic.Pointer[[]lifecycle.Hook]

// BeginClient starts the installed observers for one logical HTTP call.
// A nil return leaves the caller's normal fast path untouched.
func BeginClient(ctx context.Context, service, method, route string, parent func() context.Context) *HTTP {
	hooks := clientHooks.Load()
	if hooks == nil {
		return nil
	}
	x := &HTTP{Client: true, Context: ctx, Service: service, Method: method, Route: route, Started: time.Now(), Header: make(http.Header)}
	if parent != nil {
		x.Trace = parent()
	}
	x.Begin(*hooks)
	return x
}

func init() {
	lifecycle.Register(&defaultBoot)
}

type coordinator struct {
	registry  registry
	health    health
	started   []instance
	published int
	remote    *remoteConfig
}

type instance struct {
	name string
	Component
}

func (b *coordinator) Prepare(ctx context.Context) (*lifecycle.Settings, error) {
	entries := b.registry.freeze()
	// Even failed source reads must release buffered diagnostics.
	if b == &defaultBoot {
		defer lifecycle.Logging.Publish(nil, nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	in, err := load(os.DirFS("."), os.Environ(), os.Args[1:], entries)
	if err != nil {
		return nil, err
	}
	cfg, err := b.configuration(ctx, in)
	if err != nil {
		return nil, err
	}
	logger, err := prepareLogger(ctx, cfg, entries)
	if err != nil {
		return nil, err
	}
	settings, err := cfg.settings()
	if err != nil {
		return nil, err
	}
	enabled, err := cfg.switches(entries)
	if err != nil {
		return nil, err
	}
	names, err := order(entries, enabled)
	if err != nil {
		return nil, err
	}
	if err := snapshot.Default.Publish(Config{root: cfg}.Bind); err != nil {
		return nil, err
	}
	components := make([]instance, 0, len(names))
	if logger != nil {
		components = append(components, *logger)
		settings.ClientScope = logger.RequestContext
		if logger.HTTP != nil {
			settings.HTTP = append(settings.HTTP, logger.HTTP)
		}
	}
	for _, name := range names {
		if entries[name].open != nil || entries[name].logger != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := instance{name: name}
		err := invoke(name, "configure", func() error {
			var err error
			c.Component, err = entries[name].configure(Config{cfg, name})
			return err
		})
		if err != nil {
			return nil, err
		}
		components = append(components, c)
		settings.ClientScope = settings.ClientScope || c.RequestContext
		if c.HTTP != nil {
			settings.HTTP = append(settings.HTTP, c.HTTP)
		}
	}

	// GBL calls Close on every failure, including a partially completed Start.
	for i, c := range components {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.started = components[:i+1]
		if c.Start != nil {
			if err := invoke(c.name, "start", func() error { return c.Start(ctx) }); err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(settings.HTTP) > 0 {
		clientHooks.Store(&settings.HTTP)
	}
	if b.remote != nil {
		if err := b.remote.watch(in, &snapshot.Default, components...); err != nil {
			return nil, err
		}
	}
	b.health.start()
	return settings, nil
}

// prepareLogger selects a sink independently of import order and dependency sorting.
// The sink is already live when other components validate their options.
func prepareLogger(ctx context.Context, cfg section, entries map[string]definition) (*instance, error) {
	if lifecycle.Logging.Custom() {
		return nil, nil
	}
	var name string
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		if entries[key].logger == nil {
			continue
		}
		var enabled bool
		if err := decode(key+".enabled", cfg.lookup(key+".enabled"), &enabled); err != nil {
			return nil, err
		}
		if enabled {
			if name != "" {
				return nil, fmt.Errorf("boot: conflicting loggers %s and %s", name, key)
			}
			name = key
		}
	}
	if name == "" {
		lifecycle.Logging.Publish(nil, nil)
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var sink gbl.Logger
	c := &instance{name: name}
	err := invoke(name, "configure", func() error {
		var err error
		sink, c.Component, err = entries[name].logger(Config{cfg, name})
		return err
	})
	if err != nil {
		return nil, err
	}
	if sink == nil || (reflect.ValueOf(sink).Kind() == reflect.Pointer && reflect.ValueOf(sink).IsNil()) {
		return nil, fmt.Errorf("boot: %s supplied a nil logger", name)
	}
	if c.Start != nil {
		if err := invoke(name, "start", func() error { return c.Start(ctx) }); err != nil {
			if c.Close != nil {
				err = errors.Join(err, invoke(name, "close", func() error { return c.Close(ctx) }))
			}
			return nil, err
		}
	}
	lifecycle.Logging.Publish(sink, c.Close)
	c.Start, c.Close = nil, nil
	return c, nil
}

// AssembleWeb orders guards by responsibility, independently of package init
// order. Only endpoint providers need a snapshot of the CLI route metadata.
func (b *coordinator) AssembleWeb(snapshot func() []gbl.Route) ([]gbl.HandlerFunc, []gbl.Route, error) {
	var guards []gbl.HandlerFunc
	var routes []gbl.Route
	for _, c := range b.started {
		if c.Authenticate != nil {
			guards = append(guards, c.Authenticate)
		}
	}
	for _, c := range b.started {
		if c.Authorize != nil {
			guards = append(guards, c.Authorize)
		}
		if c.Routes != nil {
			err := invoke(c.name, "routes", func() error {
				extra, err := c.Routes(snapshot())
				routes = append(routes, extra...)
				return err
			})
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return guards, routes, nil
}

func (b *coordinator) Ready(ctx context.Context, addr net.Addr) error {
	for i, c := range b.started {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.published = i + 1
		if c.Ready != nil {
			if err := invoke(c.name, "ready", func() error { return c.Ready(ctx, addr) }); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.health.publish(b.started)
	return nil
}

func (b *coordinator) Stopping(ctx context.Context) error {
	b.health.stop()
	components := b.started[:b.published]
	b.published = 0
	var result error
	for _, c := range slices.Backward(components) {
		if c.Stopping != nil {
			err := invoke(c.name, "stopping", func() error { return c.Stopping(ctx) })
			result = errors.Join(result, err)
		}
	}
	return result
}

func (b *coordinator) Close(ctx context.Context) error {
	b.health.close()
	clientHooks.Store(nil)
	if b.remote != nil {
		b.remote.stop()
	}
	components := b.started
	b.started = nil
	var result error
	for _, c := range slices.Backward(components) {
		if c.Close != nil {
			err := invoke(c.name, "close", func() error { return c.Close(ctx) })
			result = errors.Join(result, err)
		}
	}
	if b.remote != nil {
		result = errors.Join(result, b.remote.close())
		b.remote = nil
	}
	snapshot.Default.Clear()
	return result
}

// Isolate callbacks so a panic during cleanup cannot strand other components.
func invoke(name, stage string, fn func() error) (err error) {
	completed := false
	defer func() {
		if !completed {
			err = fmt.Errorf("boot: %s %s panicked: %v", name, stage, recover())
		}
	}()
	err = fn()
	completed = true
	if err != nil {
		return fmt.Errorf("boot: %s %s: %w", name, stage, err)
	}
	return nil
}

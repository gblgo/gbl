// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gblgo/gbl"
	"github.com/gblgo/gbl/boot/internal/snapshot"
)

// Source is a remote YAML document. Changes coalesces notifications, and
// Load always fetches the current full document. Close releases the listener.
type Source interface {
	Load(context.Context) ([]byte, error)
	Changes() <-chan struct{}
	Close() error
}

// RegisterSource declares a configuration provider. Only an enabled source
// is opened, using local settings, before the other components are configured.
func RegisterSource(name string, open func(context.Context, Config) (Source, error)) {
	defaultBoot.registry.add(name, definition{open: open})
}

// Only acquisition failures are retryable. Invalid documents must wait for a new version.
type loadFailure struct{ error }

func (e loadFailure) Unwrap() error { return e.error }

type remoteConfig struct {
	src     Source
	initial section
	// A nil Reload commit leaves that adapter on its previous version.
	applied map[string]section
	cancel  context.CancelFunc
	done    chan struct{}
}

// Only local files, environment variables and flags can bootstrap a source.
// Rebuilding the candidate from a clean base also handles deleted remote keys.
func (b *coordinator) configuration(ctx context.Context, in *inputs) (section, error) {
	local, err := in.resolve(nil)
	if err != nil {
		return nil, err
	}
	var selected string
	for _, name := range slices.Sorted(maps.Keys(in.entries)) {
		if in.entries[name].open == nil {
			continue
		}
		var enabled bool
		if err := decode(name+".enabled", local.lookup(name+".enabled"), &enabled); err != nil {
			return nil, err
		}
		if !enabled {
			continue
		}
		if selected != "" {
			return nil, fmt.Errorf("boot: conflicting sources %s and %s", selected, name)
		}
		selected = name
	}
	if selected == "" {
		return local, nil
	}
	var src Source
	err = invoke(selected, "open", func() error {
		var openErr error
		src, openErr = in.entries[selected].open(ctx, Config{local, selected})
		return openErr
	})
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fmt.Errorf("boot: missing source %s", selected)
	}
	b.remote = &remoteConfig{src: src}
	b.remote.initial, err = b.remote.read(ctx, in)
	return b.remote.initial, err
}

func (r *remoteConfig) read(ctx context.Context, in *inputs) (section, error) {
	document, err := r.src.Load(ctx)
	if err != nil {
		return nil, loadFailure{fmt.Errorf("boot: load remote configuration: %w", err)}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	remote, err := parse(bytes.NewReader(document), "remote configuration")
	if err != nil || len(remote) == 0 {
		// Parser diagnostics may contain private values.
		return nil, errors.New("boot: expected one nonempty YAML mapping under gbl")
	}
	localOnly := []string{"application.name", "profiles"}
	for name, entry := range in.entries {
		if entry.open == nil {
			continue
		}
		if i := strings.LastIndexByte(name, '.'); i > 0 {
			name = name[:i]
		}
		localOnly = append(localOnly, name)
	}
	for _, path := range localOnly {
		current := remote
		// Replacing an ancestor with a scalar would also erase the local key.
		parts := strings.Split(path, ".")
		for i, key := range parts {
			if _, ok := current[key]; !ok {
				break
			}
			next, ok := current[key].(section)
			if !ok || i == len(parts)-1 {
				return nil, fmt.Errorf("boot: gbl.%s must be configured locally", path)
			}
			current = next
		}
	}
	return in.resolve(remote)
}

func (r *remoteConfig) refresh(ctx context.Context, in *inputs, bindings *snapshot.Registry, components []instance) error {
	return invoke("configuration", "refresh", func() error {
		cfg, err := r.read(ctx, in)
		if err != nil {
			return err
		}
		if _, err := cfg.settings(); err != nil {
			return err
		}
		if _, err := cfg.switches(in.entries); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return r.publish(cfg, bindings, components)
	})
}

// Rebuild the prior candidate only on failure. This preserves the existing
// Reload contract, including components whose commit captures a prepared SDK rule.
func (r *remoteConfig) publish(cfg section, bindings *snapshot.Registry, components []instance) error {
	type change struct {
		component instance
		commit    func() error
	}
	var changes []change
	for _, c := range components {
		if c.Reload == nil {
			continue
		}
		commit, err := c.Reload(Config{root: cfg, name: c.name})
		if err != nil {
			return fmt.Errorf("boot: reload %s: %w", c.name, err)
		}
		if commit != nil {
			changes = append(changes, change{c, commit})
		}
	}
	err := bindings.Publish(Config{root: cfg}.Bind, func() error {
		for i, next := range changes {
			if err := invoke(next.component.name, "commit", next.commit); err != nil {
				// The failing commit may also have mutated state before panicking.
				for j := i; j >= 0; j-- {
					c := changes[j].component
					err = errors.Join(err, r.restore(c))
				}
				return err
			}
		}
		return nil
	})
	if err == nil {
		if r.applied == nil {
			r.applied = make(map[string]section)
		}
		for _, ch := range changes {
			r.applied[ch.component.name] = cfg
		}
	}
	return err
}

func (r *remoteConfig) restore(c instance) error {
	return invoke(c.name, "restore", func() error {
		previous := r.applied[c.name]
		if previous == nil {
			previous = r.initial
		}
		undo, err := c.Reload(Config{root: previous, name: c.name})
		if err != nil {
			return err
		}
		if undo == nil {
			return errors.New("no restore action for previous configuration")
		}
		return undo()
	})
}

func (r *remoteConfig) watch(in *inputs, bindings *snapshot.Registry, components ...instance) error {
	// Only publish a stop handle once we can start its matching worker.
	// Otherwise startup rollback could wait forever if Changes panics.
	var changes <-chan struct{}
	if err := invoke("configuration", "watch", func() error {
		changes = r.src.Changes()
		return nil
	}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		const initial = 250 * time.Millisecond
		delay := initial
		var retry <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-changes:
				if !ok {
					return
				}
			case <-retry:
			}
			if ctx.Err() != nil {
				return
			}
			err := r.refresh(ctx, in, bindings, components)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				gbl.Warn("boot: configuration refresh failed, previous bindings retained", "error", err)
			}
			if _, ok := errors.AsType[loadFailure](err); ok {
				// A provider may acknowledge this notification even though the
				// follow-up read was throttled. Don't wait for another edit.
				retry = time.After(delay)
				delay = min(2*delay, 15*time.Second)
			} else {
				retry = nil
				delay = initial
			}
		}
	}()
	return nil
}

func (r *remoteConfig) stop() {
	if r.cancel != nil {
		r.cancel()
		<-r.done
		r.cancel = nil
	}
}

func (r *remoteConfig) close() error {
	r.stop()
	return invoke("configuration", "close", r.src.Close)
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package snapshot publishes validated bindings together in a single store.
package snapshot

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
)

// Decoder reads one path from the same immutable input for every binding.
type Decoder func(path string, dst any) error
type binding func(Decoder) (any, error)
type values []any

// Registry assigns each accessor a stable slot before the first publication.
type Registry struct {
	mu      sync.Mutex
	entries []binding
	frozen  bool
	current atomic.Pointer[values]
}

// Default connects package-level bindings to the Boot coordinator.
var Default Registry

// Bind captures a typed accessor. Clone simple containers and re-decode
// other mutable values to isolate the published snapshot from its readers.
func Bind[T any](r *Registry, path string, validate func(T) error) func() T {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen || path == "" {
		panic("boot: bind a nonempty configuration path before startup")
	}
	index := len(r.entries)
	copyOnRead := hasReferences(reflect.TypeFor[T]())
	r.entries = append(r.entries, func(decode Decoder) (any, error) {
		var v T
		if err := decode(path, &v); err != nil {
			return nil, fmt.Errorf("gbl.%s: invalid value", path)
		}
		if validate != nil {
			if err := validate(v); err != nil {
				return nil, fmt.Errorf("gbl.%s: validation failed: %w", path, err)
			}
		}
		if !copyOnRead {
			return func() T { return v }, nil
		}
		// A shallow clone is complete for these exact, immutable element
		// types. Never share nested mutable data or bypass a named decoder.
		switch data := any(v).(type) {
		case []string:
			return func() T { return any(slices.Clone(data)).(T) }, nil
		case []int:
			return func() T { return any(slices.Clone(data)).(T) }, nil
		case map[string]string:
			return func() T { return any(maps.Clone(data)).(T) }, nil
		}
		return func() T {
			var out T
			if err := decode(path, &out); err != nil {
				panic("boot: inconsistent configuration decoder for " + path)
			}
			return out
		}, nil
	})
	return func() T {
		s := r.current.Load()
		if s == nil {
			panic("boot: configuration unavailable before startup or after shutdown")
		}
		return (*s)[index].(func() T)()
	}
}

// hasReferences reports whether copying a value of type t could share mutable
// state between readers. Stop at pointers so recursive types terminate.
func hasReferences(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Map, reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return true
	case reflect.Array:
		return hasReferences(t.Elem())
	case reflect.Struct:
		for field := range t.Fields() {
			if hasReferences(field.Type) {
				return true
			}
		}
	default:
		// Scalars and immutable strings can be shared across reads.
	}
	return false
}

// Publish validates all bindings, then runs one coordinated commit.
// Independent callbacks have no undo information. Boot must combine them
// with their restore actions before crossing this publication boundary.
func (r *Registry) Publish(decode Decoder, commits ...func() error) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(commits) > 1 {
		return fmt.Errorf("boot: group commits with rollback before publication")
	}
	r.frozen = true
	stage := "validator"
	published := false
	defer func() {
		// A nil panic also returns nil from recover in panicnil=1 mode.
		// A successful publication must have reached the atomic store.
		if !published && err == nil {
			_ = recover()
			err = fmt.Errorf("boot: configuration %s panicked", stage)
		}
	}()
	next := make(values, len(r.entries))
	for i, bind := range r.entries {
		v, err := bind(decode)
		if err != nil {
			return err
		}
		next[i] = v
	}
	stage = "commit"
	for _, commit := range commits {
		if err := commit(); err != nil {
			return err
		}
	}
	r.current.Store(&next)
	published = true
	return nil
}

// Clear makes accessors unavailable on shutdown without changing their slots.
func (r *Registry) Clear() { r.current.Store(nil) }

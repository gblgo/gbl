// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package snapshot publishes validated bindings together in a single store.
package snapshot

import (
	"fmt"
	"reflect"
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

// Bind captures a typed accessor. Reference-bearing values are decoded from
// the immutable input on read so callers cannot mutate the active snapshot.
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

// Publish validates every binding before running the component callbacks.
// Readers keep seeing the previous snapshot until all callbacks succeed.
func (r *Registry) Publish(decode Decoder, commits ...func() error) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = true
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("boot: configuration validator panicked")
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
	for _, commit := range commits {
		if err := commit(); err != nil {
			return err
		}
	}
	r.current.Store(&next)
	return nil
}

// Clear makes accessors unavailable on shutdown without changing their slots.
func (r *Registry) Clear() { r.current.Store(nil) }

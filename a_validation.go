// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import "reflect"

// Validatable is the framework zero-dependency validation convention. A bound
// business parameter whose type (or whose pointer) implements Validate() error
// is checked immediately after binding and before the handler runs. Returning a
// non-nil error stops the request with a 400 whose body is the error text: the
// message is authored by the application developer, so echoing it respects
// their intent — whoever writes it owns what it discloses.
//
// Types that do not implement it are bound exactly as before, at no cost. A nil
// pointer is passed to the handler without calling Validate.
type Validatable interface {
	// Validate reports whether the bound business value is valid.
	Validate() error
}

// validatableTarget pairs a bound parameter index with its startup-time
// pointer mode so request validation cannot drift across parallel slices.
type validatableTarget struct {
	// index identifies the bound parameter in the handler input slice.
	index int
	// pointer selects the precomputed pointer-receiver validation mode.
	pointer bool
}

// validateBusiness runs Validate over the precomputed targets, returning the
// first failure. Pointer mode uses the addressable bound value so struct copies
// are not boxed into an interface on every request.
func validateBusiness(values []reflect.Value, targets []validatableTarget) error {
	for _, target := range targets {
		value, ok := asValidatableMode(values[target.index], target.pointer)
		if !ok {
			continue
		}
		if err := value.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// asValidatableMode converts a bound value according to the startup-time plan.
func asValidatableMode(v reflect.Value, pointer bool) (Validatable, bool) {
	if pointer {
		if !v.IsValid() || !v.CanAddr() {
			return nil, false
		}
		target, ok := v.Addr().Interface().(Validatable)
		if !ok {
			return nil, false
		}
		return target, true
	}
	return asValidatable(v)
}

// asValidatable reports whether a bound value satisfies Validatable, trying the
// value itself first and then its address so that a struct parameter bound by
// value still reaches a Validate method declared on the pointer receiver.
func asValidatable(v reflect.Value) (Validatable, bool) {
	if !v.IsValid() || !v.CanInterface() {
		return nil, false
	}
	if target, ok := v.Interface().(Validatable); ok {
		value := reflect.ValueOf(target)
		if value.Kind() == reflect.Pointer && value.IsNil() {
			return nil, false
		}
		return target, true
	}
	if v.CanAddr() {
		if target, ok := v.Addr().Interface().(Validatable); ok {
			return target, true
		}
	}
	return nil, false
}

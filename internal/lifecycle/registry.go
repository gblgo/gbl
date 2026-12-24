// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package lifecycle

import (
	"reflect"
	"sync"
)

// The engine needs only one coordinator. Component registration belongs to Boot.
var coordinator struct {
	sync.Mutex
	impl   Lifecycle
	frozen bool
}

// Register is called once by the Boot package during initialization.
func Register(impl Lifecycle) {
	coordinator.Lock()
	defer coordinator.Unlock()
	switch {
	case coordinator.frozen:
		panic("gbl: lifecycle registration after Run")
	case impl == nil || (reflect.ValueOf(impl).Kind() == reflect.Pointer && reflect.ValueOf(impl).IsNil()):
		panic("gbl: nil lifecycle")
	case coordinator.impl != nil:
		panic("gbl: lifecycle already registered")
	}
	coordinator.impl = impl
}

// Freeze takes the single startup snapshot, including the no-Boot case.
func Freeze() Lifecycle {
	coordinator.Lock()
	defer coordinator.Unlock()
	coordinator.frozen = true
	return coordinator.impl
}

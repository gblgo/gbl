// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/gblgo/gbl"
	"github.com/gblgo/gbl/internal/lifecycle"
)

// Component describes one enabled adapter. All callbacks are optional.
// Start acquires resources. Ready can publish the bound address once HTTP
// is serving. Stopping undoes Ready before HTTP drains. Close undoes Start.
// Both cleanup callbacks must tolerate partial success of their counterpart.
// Check may run concurrently with other checks and must honor cancellation.
type Component struct {
	// Authenticate establishes identity before authorization and application handlers.
	Authenticate gbl.HandlerFunc
	// Authorize evaluates the matched route after all authentication callbacks.
	Authorize gbl.HandlerFunc
	// Routes builds optional endpoints from a private copy of the CLI route table.
	Routes func([]gbl.Route) ([]gbl.Route, error)
	// RequestContext lets synchronous library calls on the serving goroutine
	// inherit request cancellation. It never enables header cloning.
	RequestContext bool
	// HTTP runs before an inbound handler or outbound client call. The
	// returned callback observes the final result, including panic handling.
	HTTP func(*HTTP) func()
	// Reload validates dynamic settings without mutating live state. The
	// returned commit runs only after all validators accept this version.
	// On failure Boot calls Reload with the previous configuration in reverse
	// commit order. Commits must support restoring that version. A nil
	// commit preserves the last configuration actually applied to this adapter.
	Reload   func(Config) (func() error, error)
	Start    func(context.Context) error           // Acquire resources in dependency order. Honor startup cancellation.
	Ready    func(context.Context, net.Addr) error // Publish the actual listener address after HTTP starts accepting requests.
	Stopping func(context.Context) error           // Withdraw registration before draining requests. May follow a partial Ready.
	Close    func(context.Context) error           // Release resources in reverse order, even after a partial Start.
	Check    func(context.Context) error           // Check readiness concurrently and stop promptly on cancellation.
}

// HTTP is valid until the component's completion callback returns.
type HTTP = lifecycle.HTTP

// Register declares a component in an adapter's init function. The name is
// its path under gbl, such as "cache.redis". Dependencies use the same names.
// Boot calls configure only for enabled components. It must validate options
// without acquiring resources. All configuration finishes before Start runs.
func Register(name string, configure func(Config) (Component, error), dependencies ...string) {
	defaultBoot.registry.add(name, definition{configure: configure, dependencies: slices.Clone(dependencies)})
}

// RegisterLogger reserves a component for the single application logger.
// Configure returns the sink and its lifecycle. Start runs after configuration
// sources load, before ordinary components. The engine owns Close thereafter.
func RegisterLogger(name string, configure func(Config) (gbl.Logger, Component, error)) {
	defaultBoot.registry.add(name, definition{logger: configure})
	lifecycle.Logging.Buffer()
}

type definition struct {
	logger       func(Config) (gbl.Logger, Component, error)
	configure    func(Config) (Component, error)
	dependencies []string
	open         func(context.Context, Config) (Source, error)
}

type registry struct {
	mu      sync.Mutex
	entries map[string]definition
	frozen  bool
}

func (r *registry) add(name string, d definition) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen {
		panic("boot: component registration after startup")
	}
	if !validPath(name) || (d.configure == nil && d.open == nil && d.logger == nil) {
		panic(fmt.Sprintf("boot: invalid component %q", name))
	}
	for _, dep := range d.dependencies {
		if !validPath(dep) {
			panic(fmt.Sprintf("boot: invalid dependency %q of %s", dep, name))
		}
	}
	if r.entries == nil {
		r.entries = make(map[string]definition)
	}
	if _, ok := r.entries[name]; ok {
		panic("boot: duplicate component " + name)
	}
	r.entries[name] = d
}

func (r *registry) freeze() map[string]definition {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = true
	return r.entries
}

func validPath(name string) bool {
	for part := range strings.SplitSeq(name, ".") {
		if part == "" || part[0] < 'a' || part[0] > 'z' || strings.HasSuffix(part, "-") {
			return false
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// Start independent roots in lexical order. Visit each dependency once,
// preserving declaration order and reporting the actual cycle on failure.
func order(entries map[string]definition, enabled map[string]bool) ([]string, error) {
	var names, stack []string
	done := make(map[string]bool)
	var visit func(string) error
	visit = func(name string) error {
		if complete, seen := done[name]; seen {
			if complete {
				return nil
			}
			i := slices.Index(stack, name)
			return fmt.Errorf("boot: dependency cycle: %s -> %s", strings.Join(stack[i:], " -> "), name)
		}
		d, ok := entries[name]
		if !ok {
			return fmt.Errorf("boot: gbl.%s.enabled requires component %q; check the adapter import path%s", name, name, importHint(name))
		}
		done[name] = false
		stack = append(stack, name)
		for _, dep := range d.dependencies {
			if _, ok := entries[dep]; !ok {
				return fmt.Errorf("boot: %s requires missing component %q (gbl.%s.enabled); check the adapter import path%s", name, dep, dep, importHint(dep))
			}
			if !enabled[dep] {
				return fmt.Errorf("boot: %s requires gbl.%s.enabled=true", name, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		done[name] = true
		names = append(names, name)
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(enabled)) {
		if enabled[name] {
			if err := visit(name); err != nil {
				return nil, err
			}
		}
	}
	return names, nil
}

// A missing adapter cannot provide metadata. Only suggest paths for known
// conventions, leaving custom components free to use any module path.
func importHint(name string) string {
	switch name {
	case "security.jwt", "security.casbin", "storage.oss", "storage.minio", "mq.rocketmq", "swagger":
		return " (github.com/gblgo/contrib/" + strings.ReplaceAll(name, ".", "/") + ")"
	case "logging":
		return " (github.com/gblgo/contrib/logging/zap)"
	case "cloud.client":
		return " (github.com/gblgo/cloud/client)"
	case "cloud.rocketmq":
		return " (legacy github.com/gblgo/cloud-alibaba/rocketmq). For github.com/gblgo/contrib/mq/rocketmq use gbl.mq.rocketmq"
	case "cloud.seata":
		return " (github.com/gblgo/cloud-alibaba/seata)"
	case "cloud.sentinel":
		return " (github.com/gblgo/cloud-alibaba/sentinel)"
	case "observability.otel", "observability.prometheus":
		return " (github.com/gblgo/contrib/" + strings.ReplaceAll(name, ".", "/") + ")"
	case "cloud.nacos.config", "cloud.nacos.discovery":
		return " (github.com/gblgo/cloud-alibaba/nacos)"
	case "cache.redis":
		return " (github.com/gblgo/contrib/cache/redis)"
	case "datasource":
		return " (github.com/gblgo/contrib/database)"
	case "orm.gorm":
		return " (github.com/gblgo/contrib/orm/gorm)"
	}
	return ""
}

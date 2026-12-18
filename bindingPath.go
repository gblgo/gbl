// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"reflect"
)

// pathCapabilityAdvice explains in a startup error why a route path parameter
// cannot fill the type it collides with.
const pathCapabilityAdvice = "a path segment is a single string, so only scalars, " +
	"pointers to scalars and byte slices can be bound from it"

// jsonPathOperation either assigns a captured segment or enters a nested field.
type jsonPathOperation struct {
	// field identifies the destination field assigned or entered by this operation.
	field *structField
	// end skips the complete child subtree in the flattened operation sequence.
	end int
	// A negative slot enters a struct; other slots index captured path values.
	slot int
}

// jsonPathPlan holds immutable overrides for a single argument or a deferred traversal error.
type jsonPathPlan struct {
	// ops lists the flattened field traversal and path assignment operations.
	ops []jsonPathOperation
	// err retains a traversal error to report when JSON path overrides are applied.
	err error
}

// prepareJSONPathPlans maps route variables to capture slots shared across JSON arguments.
func prepareJSONPathPlans(plan *bindPlan, segments []segmentMeta) []*jsonPathPlan {
	var slots map[string]int
	for _, segment := range segments {
		if segment.isVar {
			if slots == nil {
				slots = make(map[string]int)
			}
			slots[segment.paramName] = len(slots)
		}
	}
	if len(slots) == 0 {
		return nil
	}
	var plans []*jsonPathPlan
	for _, index := range plan.businessIndexes {
		compiled := compileJSONPathPlan(plan.types[index], slots)
		if compiled != nil {
			if plans == nil {
				plans = make([]*jsonPathPlan, len(plan.types))
			}
			plans[index] = compiled
		}
	}
	return plans
}

// compileJSONPathPlan returns nil when the type has no eligible path overrides.
func compileJSONPathPlan(t reflect.Type, slots map[string]int) *jsonPathPlan {
	terminal, ok := derefType(t)
	if len(slots) == 0 || !ok || terminal.Kind() != reflect.Struct || hasCustomJSONDecoder(terminal) {
		return nil
	}
	plan := &jsonPathPlan{}
	var active formBindState
	steps := 0
	plan.err = compileJSONPathFields(terminal, slots, &active, plan, &steps)
	if plan.err != nil {
		// Form requests can still work when the JSON path walk exceeds its limit.
		plan.ops = nil
		return plan
	}
	if len(plan.ops) == 0 {
		return nil
	}
	return plan
}

// compileJSONPathFields records only paths to matching leaves, bounding depth and total work.
// Custom decoders and upload fields retain ownership of their contents.
func compileJSONPathFields(t reflect.Type, slots map[string]int,
	active *formBindState, plan *jsonPathPlan, steps *int) error {
	if err := active.push(t); err != nil {
		return err
	}
	defer active.pop()
	fields := structFieldsOf(t)
	for i := range fields {
		*steps++
		if *steps > maxFormPointerExpansionSteps {
			return fmt.Errorf("JSON path traversal exceeds %d steps", maxFormPointerExpansionSteps)
		}
		field := &fields[i]
		if isFileHeaderType(field.typ) {
			continue
		}
		child, ok := derefType(field.typ)
		if !ok {
			continue
		}
		if child.Kind() == reflect.Struct {
			// A plan records branch-local back-edges, never type-wide reachability.
			if active.contains(child) || hasCustomJSONDecoder(child) {
				continue
			}
			start := len(plan.ops)
			plan.ops = append(plan.ops, jsonPathOperation{field: field, slot: -1})
			if err := compileJSONPathFields(child, slots, active, plan, steps); err != nil {
				return err
			}
			if len(plan.ops) == start+1 {
				plan.ops = plan.ops[:start]
			} else {
				plan.ops[start].end = len(plan.ops)
			}
			continue
		}
		if slot, found := slots[field.name]; found {
			plan.ops = append(plan.ops, jsonPathOperation{
				field: field, slot: slot, end: len(plan.ops) + 1,
			})
		}
	}
	return nil
}

// validatePathBinding reports the first bind name whose route path parameter
// cannot produce its type. It mirrors the binder exactly: a path value reaches a
// top-level parameter only when pathBindable holds, and a struct field only when
// the field is a path leaf and is not one of the multipart file-header shapes.
func (p *bindPlan) validatePathBinding(names []string, pathNames map[string]struct{}) error {
	for _, index := range p.businessIndexes {
		name := paramNameAt(names, index)
		if p.pathBindable[index] {
			if _, hit := pathNames[name]; hit && !pathValueCapable(p.types[index]) {
				return fmt.Errorf("path parameter %q cannot bind %s: %s", name, p.types[index],
					pathCapabilityAdvice)
			}
			continue
		}
		if err := validateStructPathBinding(p.types[index], pathNames, make(map[reflect.Type]bool)); err != nil {
			return err
		}
	}
	return nil
}

// validateStructPathBinding applies the path-capability rule to every leaf field
// a struct parameter binds, at the same nesting depths the binder reaches. Custom
// JSON decoders still require this check because form and path binding enter their
// fields even though JSON path overrides skip the subtree.
func validateStructPathBinding(t reflect.Type, pathNames map[string]struct{},
	visited map[reflect.Type]bool) error {
	t, ok := derefType(t)
	if !ok || t.Kind() != reflect.Struct || visited[t] {
		return nil
	}
	visited[t] = true
	for _, field := range structFieldsOf(t) {
		// Uploads bind as a unit. FileHeader.Header is not a path field.
		if isFileHeaderType(field.typ) {
			continue
		}
		if terminal, ok := derefType(field.typ); ok && terminal.Kind() == reflect.Struct {
			if err := validateStructPathBinding(terminal, pathNames, visited); err != nil {
				return err
			}
			continue
		}
		if _, hit := pathNames[field.name]; !hit {
			continue
		}
		if !pathValueCapable(field.typ) {
			return fmt.Errorf("path parameter %q cannot bind field %s: %s",
				field.name, field.typ, pathCapabilityAdvice)
		}
	}
	return nil
}

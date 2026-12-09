// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"reflect"
)

// This file holds binding plans, type classification, and request-key preparation.

type (
	// filesMap maps a multipart form field name to the headers of the files
	// uploaded under that name. It stays unexported on purpose: the binder
	// recognizes only the four multipart.FileHeader shapes as handler parameter
	// types, so this map is internal plumbing with no usable public role.
	filesMap map[string][]*multipart.FileHeader

	// paramClass is the precomputed binding strategy for one handler parameter,
	// decided once at route-generation time so the request path never re-runs
	// reflection-based type classification.
	paramClass uint8

	// requestKeySet is the immutable lookup form of handler bind names. It is
	// built during route generation so request parsing never scans a key slice.
	requestKeySet map[string]struct{}

	// structField is one settable (exported) field of a struct parameter,
	// cached so bindStruct can skip reflection-based field introspection per
	// request. name is the exact bind key: the non-empty JSON tag name when
	// present, else the Go field name with its first letter lowercased. Thus, a
	// lowercase request key binds to an exported PascalCase field without a tag.
	structField struct {
		// index is the field path through any promoted anonymous structs.
		index []int
		// name is the exact request key for this field
		name string
		// typ is the reflected field type
		typ reflect.Type
	}

	// bindPlan is an immutable handler binding blueprint, built in generateRoute
	// from the handler signature. It carries the per-parameter type and class, the
	// business-parameter indexes, cached top-level struct fields, and whether the
	// request body/query must be parsed at all, so serveHTTP can skip work for
	// handlers that bind nothing.
	bindPlan struct {
		// types is parallel to the handler parameter list
		types []reflect.Type
		// classes is parallel to types and records each injection strategy
		classes []paramClass
		// pathBindable is parallel to types and records whether a whole path value
		// can bind the parameter. Structs bind their fields instead of their outer name.
		pathBindable []bool
		// jsonExact records whether JSON decoding must enforce exact struct member
		// names, including inside top-level containers.
		jsonExact []bool
		// structFields is parallel to types and caches top-level struct fields
		structFields [][]structField
		// businessIndexes identifies parameters bound from request data
		businessIndexes []int
		// writerOK is parallel to types, non-nil only when a parameter is a writer
		// (classWriter): it records startup validation that the public writer view
		// satisfies that static parameter type. Request-time capability probing only
		// selects the concrete view; it does not repeat interface-satisfaction checks.
		writerOK []bool
		// writerNeeds records optional interfaces required by each writer parameter.
		writerNeeds []writerCapability
		// validatableTargets records business parameters that implement Validatable
		// and whether the addressable value must be used to avoid boxing.
		validatableTargets []validatableTarget
		// queryKeys is the set of exact query names consumed by this handler.
		queryKeys requestKeySet
		// jsonKeys lists the top-level members needed by multi-parameter JSON handlers.
		jsonKeys []string
		// jsonKeySet tracks accepted member names and their count.
		jsonKeySet requestKeySet
		// jsonKeyTable is the immutable map lookup built from jsonKeys for
		// large parameter lists; small lists retain the linear scan.
		jsonKeyTable map[string]int
		// needsParse records whether request data must be parsed
		needsParse bool
		// hasSSE is true when any parameter declares gbl.SSEWriter.
		hasSSE bool
		// needsNames is true when at least one business or file parameter must be
		// matched against the request by its handler parameter name. A lone struct
		// or pointer-to-struct is self-describing: its fields come from reflection,
		// so DWARF parameter-name recovery is unnecessary; handler identity may still need DWARF.
		needsNames bool
	}
)

// Parameter binding classes; the zero value classBind is the common case.
const (
	// resolved from path/query/body by name
	classBind paramClass = iota
	// http.ResponseWriter (or a satisfying interface)
	classWriter
	// one of the multipart.FileHeader shapes
	classFiles
	// *Context, injected directly
	classContext
	// gbl.SSEWriter, injected as the request event stream
	classSSE
)

var (
	// several handler parameters need one JSON object to share the body
	errMultipleRequire = errors.New("multiple handler parameters require a JSON object")
	// raw request type rejected at startup in favor of *Context accessors
	requestType = reflect.TypeFor[*http.Request]()
	// type whose custom JSON decoder owns its exact field-matching semantics
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	// parameter type recognized as the injected context
	contextType = reflect.TypeFor[*Context]()
	// interface a handler declares to own the response
	writerType = reflect.TypeFor[http.ResponseWriter]()
	// flusherType is the optional streaming interface recognized in handler parameters.
	flusherType = reflect.TypeFor[http.Flusher]()
	// flushErrorType is the error-returning streaming interface recognized in handlers.
	flushErrorType = reflect.TypeFor[interface {
		// FlushError commits the response and reports a streaming failure.
		FlushError() error
	}]()
	// hijackerType is the optional connection ownership interface recognized in handlers.
	hijackerType = reflect.TypeFor[http.Hijacker]()
	// pusherType is the optional HTTP/2 push interface recognized in handlers.
	pusherType = reflect.TypeFor[http.Pusher]()
	// interface a handler declares to stream server-sent events
	sseWriterType = reflect.TypeFor[SSEWriter]()
	// internal type for startup assignability checks; handlers receive capability-aware public writer views
	pooledWriterType = reflect.TypeFor[*pooledResponseWriter]()
	// uploaded file, by value
	fileHeaderType = reflect.TypeFor[multipart.FileHeader]()
	// uploaded file, by pointer
	fileHeaderPtr = reflect.TypeFor[*multipart.FileHeader]()
	// uploaded files, slice of pointers
	fileHeaderPs = reflect.TypeFor[[]*multipart.FileHeader]()
	// uploaded files, slice of values
	fileHeaderSlice = reflect.TypeFor[[]multipart.FileHeader]()
	// interface checked before a bound value is injected
	validatableType = reflect.TypeFor[Validatable]()
)

// maxTypePointerDepth bounds pointer walks and form type stacks, including named pointer cycles.
const maxTypePointerDepth = 64

// maxFormPointerExpansion bounds the nodes a non-recursive struct pointer tree
// can allocate for an empty form request.
const maxFormPointerExpansion = 4096

// maxFormPointerExpansionSteps bounds startup graph traversal independently of
// node count so cyclic or highly branching graphs cannot consume unbounded work.
const maxFormPointerExpansionSteps = maxFormPointerExpansion * 8

// pathCapabilityAdvice explains in a startup error why a route path parameter
// cannot fill the type it collides with.
const pathCapabilityAdvice = "a path segment is a single string, so only scalars, " +
	"pointers to scalars and byte slices can be bound from it"

type jsonPathOperation struct {
	field *structField
	// end skips the complete child subtree in the flattened operation sequence.
	end int
	// A negative slot enters a struct; other slots index captured path values.
	slot int
}

type jsonPathPlan struct {
	ops []jsonPathOperation
	err error
}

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

// formPointerExpansion returns a conservative startup node estimate,
// bounded by the given traversal step budget. The explicit budget lets startup
// validation enforce node and traversal limits independently. The memo reuses
// non-cyclic subtree counts across parameters while cycle detection and the
// traversal budget remain local to each root.
func formPointerExpansion(t reflect.Type, stepBudget int, memo map[reflect.Type]int) (int, error) {
	active := make(map[reflect.Type]bool)
	steps := 0
	var expansion func(reflect.Type) (int, bool)
	var base func(reflect.Type) (int, bool)

	expansion = func(current reflect.Type) (int, bool) {
		steps++
		if steps > stepBudget {
			return maxFormPointerExpansion + 1, true
		}
		pointers := 0
		for current.Kind() == reflect.Pointer {
			if pointers >= maxTypePointerDepth {
				return maxFormPointerExpansion + 1, true
			}
			pointers++
			current = current.Elem()
		}
		if current.Kind() != reflect.Struct {
			return 0, false
		}
		count, cyclic := base(current)
		return pointers + count, cyclic
	}

	base = func(current reflect.Type) (int, bool) {
		steps++
		if steps > stepBudget {
			return maxFormPointerExpansion + 1, true
		}
		if active[current] {
			return 0, true
		}
		if count, ok := memo[current]; ok {
			return count, false
		}
		active[current] = true
		fields := structFieldsOf(current)
		total := 1 + uniqueFormEmbeddedPointerAllocations(current, fields)
		cyclic := false
		for _, field := range fields {
			count, childCyclic := expansion(field.typ)
			cyclic = cyclic || childCyclic
			if count > maxFormPointerExpansion || total > maxFormPointerExpansion-count {
				total = maxFormPointerExpansion + 1
				break
			}
			total += count
		}
		delete(active, current)
		if !cyclic {
			memo[current] = total
		}
		return total, cyclic
	}

	count, _ := expansion(t)
	if count > maxFormPointerExpansion {
		return 0, fmt.Errorf("form pointer expansion for %s exceeds %d nodes", t, maxFormPointerExpansion)
	}
	return count, nil
}

// formEmbeddedPointerKeys identifies each nil anonymous pointer that fieldByIndex
// may allocate on one promoted-field path.
func formEmbeddedPointerKeys(root reflect.Type, index []int) []string {
	var keys []string
	current := root
	for i, position := range index[:len(index)-1] {
		field := current.Field(position)
		if field.Type.Kind() == reflect.Pointer {
			keys = append(keys, fmt.Sprint(index[:i+1]))
			current = field.Type.Elem()
		} else {
			current = field.Type
		}
	}
	return keys
}

// uniqueFormEmbeddedPointerAllocations counts shared anonymous pointers once.
func uniqueFormEmbeddedPointerAllocations(root reflect.Type, fields []structField) int {
	seen := make(map[string]struct{})
	for _, field := range fields {
		for _, key := range formEmbeddedPointerKeys(root, field.index) {
			seen[key] = struct{}{}
		}
	}
	return len(seen)
}

// derefType strips pointer chains and rejects chains deeper than the binding
// depth limit. Struct recursion is tracked separately by isRecursiveStruct.
func derefType(t reflect.Type) (reflect.Type, bool) {
	for depth := 0; t.Kind() == reflect.Pointer; depth++ {
		if depth >= maxTypePointerDepth {
			return nil, false
		}
		t = t.Elem()
	}
	return t, true
}

// selfDescribing reports whether a business parameter can be bound without its
// handler parameter name. A struct — or any pointer chain leading to one — names
// its values by field, which reflection supplies even when DWARF is unavailable
// at runtime; every other kind (scalar, slice, map, interface and
// pointer to those) is matched against the request by the parameter name.
func selfDescribing(t reflect.Type) bool {
	terminal, ok := derefType(t)
	return ok && terminal.Kind() == reflect.Struct
}

// pathValueCapable reports whether one path segment can fill t. A path segment
// is a single string, so only the kinds setTextValueDepth accepts from one text
// value qualify: scalars, pointers to scalars and byte slices. Every other shape
// needs several values or a key structure the path cannot supply, and would fail
// on every matching request.
func pathValueCapable(t reflect.Type) bool {
	terminal, ok := derefType(t)
	if !ok {
		return false
	}
	switch terminal.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	case reflect.Slice:
		return terminal.Elem().Kind() == reflect.Uint8
	default:
		return false
	}
}

func validateJSONPointerTypes(t reflect.Type, visited map[reflect.Type]bool) error {
	pending := []reflect.Type{t}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		terminal, ok := derefType(current)
		if !ok {
			return fmt.Errorf("%w: %s", errRecursivePointerType, current)
		}
		// Custom decoders own their storage; only automatically decoded fields need traversal.
		if visited[terminal] || hasCustomJSONDecoder(terminal) ||
			terminal.Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) ||
			reflect.PointerTo(terminal).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
			continue
		}
		visited[terminal] = true
		switch terminal.Kind() {
		case reflect.Struct:
			for _, field := range jsonStructFieldsOf(terminal) {
				pending = append(pending, field.typ)
			}
		case reflect.Array, reflect.Slice, reflect.Map:
			pending = append(pending, terminal.Elem())
		default:
			// Leaf kinds hold no nested JSON types to traverse.
		}
	}
	return nil
}

// jsonTypeNeedsExactFilter reports whether a JSON target contains a struct whose
// exact member names must be enforced. The result is computed once per bind plan.
func jsonTypeNeedsExactFilter(t reflect.Type) bool {
	return jsonTypeNeedsExactFilterSeen(t, make(map[reflect.Type]bool))
}

// jsonTypeNeedsExactFilterSeen walks container element types once while preserving custom decoders.
func jsonTypeNeedsExactFilterSeen(t reflect.Type, seen map[reflect.Type]bool) bool {
	terminal, ok := derefType(t)
	if !ok || seen[terminal] || hasCustomJSONDecoder(terminal) {
		return false
	}
	seen[terminal] = true
	switch terminal.Kind() {
	case reflect.Struct:
		return true
	case reflect.Array, reflect.Slice:
		if terminal.Elem().Kind() == reflect.Uint8 {
			return false
		}
		return jsonTypeNeedsExactFilterSeen(terminal.Elem(), seen)
	case reflect.Map:
		return jsonTypeNeedsExactFilterSeen(terminal.Elem(), seen)
	default:
		return false
	}
}

// classifyParam decides a parameter binding class once, at route-generation
// time, so the interface-satisfaction probe (t.Implements) runs only at startup.
func classifyParam(t reflect.Type) paramClass {
	if t == contextType {
		return classContext
	}
	if t == sseWriterType {
		return classSSE
	}
	if t == writerType || t.Implements(writerType) {
		return classWriter
	}
	switch t {
	case fileHeaderType, fileHeaderPtr, fileHeaderPs, fileHeaderSlice:
		return classFiles
	default:
		return classBind
	}
}

// requiredWriterCapabilities computes the minimum optional interfaces declared
// by a writer parameter.
func requiredWriterCapabilities(t reflect.Type) writerCapability {
	var capabilities writerCapability
	if t.Implements(flusherType) || t.Implements(flushErrorType) {
		capabilities |= writerCapabilityFlush
	}
	if t.Implements(hijackerType) {
		capabilities |= writerCapabilityHijack
	}
	if t.Implements(pusherType) {
		capabilities |= writerCapabilityPush
	}
	return capabilities
}

// buildBindPlan turns a handler signature into its binding blueprint. It records
// each parameter type and class, collects the business-parameter indexes,
// rejects ambiguous struct fields in every reachable business type, caches the
// struct field lookups, and flags whether request parsing is needed.
func buildBindPlan(rt reflect.Type) (bindPlan, error) {
	n := rt.NumIn()
	plan := bindPlan{
		types:        make([]reflect.Type, n),
		classes:      make([]paramClass, n),
		pathBindable: make([]bool, n),
		jsonExact:    make([]bool, n),
		structFields: make([][]structField, n),
	}
	visited := make(map[reflect.Type]bool)
	jsonVisited := make(map[reflect.Type]bool)
	expansionMemo := make(map[reflect.Type]int)
	totalFormExpansion := 0
	for i := range n {
		t := rt.In(i)
		plan.types[i] = t
		if t == requestType {
			return plan, fmt.Errorf(
				"handler parameter %d uses *http.Request; use *gbl.Context accessors instead", i,
			)
		}

		class := classifyParam(t)
		plan.classes[i] = class
		switch class {
		case classBind:
			terminal, ok := derefType(t)
			if !ok {
				return plan, fmt.Errorf("%w: %s", errRecursivePointerType, t)
			}
			plan.businessIndexes = append(plan.businessIndexes, i)
			plan.pathBindable[i] = !selfDescribing(t)
			plan.jsonExact[i] = jsonTypeNeedsExactFilter(t)
			plan.needsParse = true
			expansion, err := formPointerExpansion(t, maxFormPointerExpansionSteps, expansionMemo)
			if err != nil {
				return plan, err
			}
			if expansion > maxFormPointerExpansion-totalFormExpansion {
				return plan, fmt.Errorf(
					"combined form pointer expansion for %s exceeds %d nodes", rt, maxFormPointerExpansion,
				)
			}
			totalFormExpansion += expansion
			if err := prewarmNestedStructs(t, visited); err != nil {
				return plan, err
			}
			if err := validateJSONPointerTypes(t, jsonVisited); err != nil {
				return plan, err
			}
			if terminal.Kind() == reflect.Struct {
				plan.structFields[i] = structFieldsOf(terminal)
			}
			if !selfDescribing(t) {
				plan.needsNames = true
			}
			if t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(validatableType) {
				plan.validatableTargets = append(plan.validatableTargets, validatableTarget{
					index: i, pointer: true,
				})
			} else if t.Implements(validatableType) {
				plan.validatableTargets = append(plan.validatableTargets, validatableTarget{index: i})
			}
		case classFiles:
			plan.needsParse = true
			plan.needsNames = true
		case classWriter:
			if plan.writerOK == nil {
				plan.writerOK = make([]bool, n)
				plan.writerNeeds = make([]writerCapability, n)
			}
			plan.writerOK[i] = pooledWriterType.AssignableTo(t)
			plan.writerNeeds[i] = requiredWriterCapabilities(t)
		case classSSE:
			plan.hasSSE = true
		case classContext:
			// Injected directly, so the plan records nothing for it.
		}
	}
	if len(plan.businessIndexes) > 1 {
		plan.needsNames = true
	}
	return plan, nil
}

// missingParamName reports the first parameter that needs a request-data name
// but has none. Injected collaborators and a lone self-describing struct do not
// require DWARF names.
func (p *bindPlan) missingParamName(names []string) (int, bool) {
	multiple := len(p.businessIndexes) > 1
	for i, class := range p.classes {
		switch class {
		case classFiles:
			if name := paramNameAt(names, i); name == empty || name == blankIdentifier {
				return i, true
			}
		case classBind:
			name := paramNameAt(names, i)
			if (multiple || !selfDescribing(p.types[i])) &&
				(name == empty || name == blankIdentifier) {
				return i, true
			}
		case classWriter, classContext, classSSE:
			// Injected collaborators do not consume request-data names.
		}
	}
	return 0, false
}

// prepareKeys records the exact query and JSON names this handler can consume.
// It runs after parameter-name recovery and never changes during serving.
func (p *bindPlan) prepareKeys(names []string) {
	if p.needsParse && p.queryKeys == nil {
		p.queryKeys = make(requestKeySet)
	}
	clear(p.queryKeys)
	clear(p.jsonKeySet)
	p.jsonKeys = nil
	p.jsonKeyTable = nil

	visited := make(map[reflect.Type]bool)
	for _, index := range p.businessIndexes {
		name := paramNameAt(names, index)
		if selfDescribing(p.types[index]) {
			appendStructQueryKeys(p.queryKeys, p.types[index], visited)
		} else {
			p.queryKeys[name] = struct{}{}
		}
		if len(p.businessIndexes) > 1 {
			if _, exists := p.jsonKeySet[name]; !exists {
				p.jsonKeys = append(p.jsonKeys, name)
				if p.jsonKeySet == nil {
					p.jsonKeySet = make(requestKeySet)
				}
				p.jsonKeySet[name] = struct{}{}
			}
		}
	}
	p.jsonKeyTable = buildJSONKeyTable(p.jsonKeys)
}

// appendStructQueryKeys collects leaf field names because nested structs bind
// their own fields rather than a value for the outer struct field. The multipart
// file-header shapes are skipped: they bind from uploads, never from a query key.
func appendStructQueryKeys(keys requestKeySet, t reflect.Type, visited map[reflect.Type]bool) {
	t, ok := derefType(t)
	if !ok || t.Kind() != reflect.Struct || visited[t] {
		return
	}
	visited[t] = true
	for _, field := range structFieldsOf(t) {
		if isFileHeaderType(field.typ) {
			continue
		}
		fieldType, ok := derefType(field.typ)
		if !ok {
			continue
		}
		if fieldType.Kind() == reflect.Struct {
			appendStructQueryKeys(keys, fieldType, visited)
		} else {
			keys[field.name] = struct{}{}
		}
	}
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
		if terminal, ok := derefType(field.typ); ok && terminal.Kind() == reflect.Struct {
			if err := validateStructPathBinding(terminal, pathNames, visited); err != nil {
				return err
			}
			continue
		}
		if _, hit := pathNames[field.name]; !hit || isFileHeaderType(field.typ) {
			continue
		}
		if !pathValueCapable(field.typ) {
			return fmt.Errorf("path parameter %q cannot bind field %s: %s",
				field.name, field.typ, pathCapabilityAdvice)
		}
	}
	return nil
}

// textCapabilityAdvice explains in a startup error why a route without a body
// cannot fill the type it declares.
const textCapabilityAdvice = "a route without a body binds only path and query values, so " +
	"only scalars, pointers to scalars, byte slices, slices or arrays of scalars and structs " +
	"of those can be bound; register the handler on POST, PUT or PATCH to bind it from a body"

// textValueCapable reports whether repeated text values can fill t. It mirrors
// setTextValueDepth: one value fills a scalar, a pointer to a scalar or a byte
// slice, and a slice or array repeats that conversion per element.
func textValueCapable(t reflect.Type) bool {
	terminal, ok := derefType(t)
	if !ok {
		return false
	}
	switch terminal.Kind() {
	case reflect.Slice, reflect.Array:
		return pathValueCapable(terminal.Elem())
	default:
		return pathValueCapable(t)
	}
}

// validateTextBinding reports the first business parameter or struct leaf that a
// route without a body can never fill. Such a route answers 400 whenever a client
// sends that key, so the contradiction is reported at startup instead.
func (p *bindPlan) validateTextBinding(names []string, method httpMethod) error {
	if method.isBodyMethod() {
		return nil
	}
	for _, index := range p.businessIndexes {
		t := p.types[index]
		if selfDescribing(t) {
			if err := validateFormBindingDepth(t, &formBindState{}); err != nil {
				return err
			}
			if err := validateStructTextBinding(t, make(map[reflect.Type]bool)); err != nil {
				return err
			}
			continue
		}
		if !textValueCapable(t) {
			return fmt.Errorf("parameter %q of type %s cannot be bound: %s",
				paramNameAt(names, index), t, textCapabilityAdvice)
		}
	}
	return nil
}

func validateFormBindingDepth(t reflect.Type, state *formBindState) error {
	if isFileHeaderType(t) {
		return nil
	}
	terminal, ok := derefType(t)
	if !ok || terminal.Kind() != reflect.Struct {
		return nil
	}
	// Missing recursive pointers can remain nil, so their depth is input-dependent.
	if t.Kind() == reflect.Pointer && isRecursiveStruct(terminal) {
		return nil
	}
	if err := state.push(terminal); err != nil {
		return err
	}
	defer state.pop()
	for _, field := range structFieldsOf(terminal) {
		if err := validateFormBindingDepth(field.typ, state); err != nil {
			return err
		}
	}
	return nil
}

// validateStructTextBinding applies the text-capability rule to every leaf field
// a struct parameter binds, at the same nesting depths the binder reaches.
func validateStructTextBinding(t reflect.Type, visited map[reflect.Type]bool) error {
	t, ok := derefType(t)
	if !ok || t.Kind() != reflect.Struct || visited[t] {
		return nil
	}
	visited[t] = true
	for _, field := range structFieldsOf(t) {
		if isFileHeaderType(field.typ) {
			continue
		}
		if terminal, ok := derefType(field.typ); ok && terminal.Kind() == reflect.Struct {
			if err := validateStructTextBinding(terminal, visited); err != nil {
				return err
			}
			continue
		}
		if !textValueCapable(field.typ) {
			return fmt.Errorf("field %q of type %s cannot be bound: %s",
				field.name, field.typ, textCapabilityAdvice)
		}
	}
	return nil
}

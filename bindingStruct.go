// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// This file holds struct field caches, promoted-field validation, and bind-name conflict checks.

// bindFieldCandidate is one visible member in the promoted binding view of a struct.
type bindFieldCandidate struct {
	// name is the exact request key after applying the binding name rule.
	name string
	// path identifies the field from the validated struct root.
	path string
	// index is the reflected field path from the root struct.
	index []int
	// typ is the field type used by request-time binding.
	typ reflect.Type
	// depth counts field and anonymous-embedding edges from that root.
	depth int
	// tagged records whether an explicit JSON name supplied the bind key.
	tagged bool
}

// structBindPlan is the immutable validation and field-list result for one struct.
type structBindPlan struct {
	// fields is the effective field list when validation succeeds.
	fields []structField
	// err is the stable validation failure cached with fields.
	err error
}

// structBindCache stores startup plans by struct type. Keeping valid results too
// avoids rewalking shared request models across routes.
var structBindCache sync.Map

// prewarmNestedStructs validates every reachable struct and warms both field
// caches, including structs inside pointers, arrays, slices and maps. The visited
// set is local to one bind plan; validation results remain cached across plans.
func prewarmNestedStructs(t reflect.Type, visited map[reflect.Type]bool) error {
	pending := []reflect.Type{t}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		current, ok := derefType(current)
		if !ok || visited[current] {
			continue
		}
		visited[current] = true
		switch current.Kind() {
		case reflect.Struct:
			if err := validateStructBindNames(current); err != nil {
				return err
			}
			_ = isRecursiveStruct(current)
			_ = jsonStructFieldsOf(current)
			for field := range current.Fields() {
				if bindableStructField(field) {
					pending = append(pending, field.Type)
				}
			}
		case reflect.Array, reflect.Slice, reflect.Map:
			pending = append(pending, current.Elem())
		default:
			// Other kinds cannot contain statically known nested structs.
		}
	}
	return nil
}

// validateStructBindNames returns the cached ambiguity result for a struct type.
func validateStructBindNames(t reflect.Type) error {
	_, err := structBindPlanOf(t)
	return err
}

// structBindPlanOf computes validation and effective fields from one candidate walk.
func structBindPlanOf(t reflect.Type) ([]structField, error) {
	if cached, ok := structBindCache.Load(t); ok {
		plan := cached.(structBindPlan)
		return plan.fields, plan.err
	}
	fields, err := computeStructBindPlan(t)
	actual, _ := structBindCache.LoadOrStore(t, structBindPlan{fields: fields, err: err})
	plan := actual.(structBindPlan)
	return plan.fields, plan.err
}

// computeStructBindPlan validates direct and promoted names, then selects effective fields.
func computeStructBindPlan(t reflect.Type) ([]structField, error) {
	candidates, err := collectBindFieldCandidates(t)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bindFieldCandidate, t.NumField())
	for _, candidate := range candidates {
		if candidate.depth != 1 {
			continue
		}
		folded := foldBindName(candidate.name)
		if previous, exists := seen[folded]; exists {
			return nil, bindFieldConflictError(t, []bindFieldCandidate{previous, candidate})
		}
		seen[folded] = candidate
	}
	if err := resolvePromotedBindFields(t, candidates); err != nil {
		return nil, err
	}
	winners := make(map[string]bindFieldCandidate, len(candidates))
	for _, candidate := range candidates {
		key := foldBindName(candidate.name)
		previous, exists := winners[key]
		if !exists || candidate.depth < previous.depth ||
			(candidate.depth == previous.depth && candidate.tagged && !previous.tagged &&
				candidate.name == previous.name) {
			winners[key] = candidate
		}
	}
	fields := make([]structField, 0, len(winners))
	for _, candidate := range winners {
		fields = append(fields, structField{
			index: candidate.index,
			name:  candidate.name,
			typ:   candidate.typ,
		})
	}
	slices.SortFunc(fields, func(a, b structField) int {
		return slices.Compare(a.index, b.index)
	})
	return fields, nil
}

// maxStructBindCandidates bounds candidate storage for an embedding graph.
const maxStructBindCandidates = 4096

// collectBindFieldCandidates walks anonymous structs breadth-first. Repeated types
// at one depth are represented by a duplicate marker instead of every path, so a
// compact embedding DAG cannot expand into an exponential candidate list.
func collectBindFieldCandidates(t reflect.Type) ([]bindFieldCandidate, error) {
	type bindEmbeddedType struct {
		// typ is the embedded struct reached at this graph node.
		typ reflect.Type
		// path is one source path used in ambiguity diagnostics.
		path string
		// index is the reflection index path from the candidate root.
		index []int
		// depth counts anonymous-embedding edges from the candidate root.
		depth int
	}

	var current, next []bindEmbeddedType
	next = append(next, bindEmbeddedType{typ: t})
	visited := make(map[reflect.Type]bool)
	alternatePaths := make(map[reflect.Type]string)
	var count, nextCount map[reflect.Type]int
	var candidates []bindFieldCandidate

	for len(next) > 0 {
		current, next = next, current[:0]
		count, nextCount = nextCount, make(map[reflect.Type]int)
		for _, embedded := range current {
			if visited[embedded.typ] {
				continue
			}
			visited[embedded.typ] = true
			for i := range embedded.typ.NumField() {
				field := embedded.typ.Field(i)
				if !bindableStructField(field) {
					continue
				}
				fieldType := field.Type
				if field.Anonymous && fieldType.Kind() == reflect.Pointer {
					fieldType = fieldType.Elem()
				}
				// Reject unexported anonymous pointers at every depth when they cannot be
				// allocated. Request-time fieldByIndex must call Set on a nil embedded
				// pointer, but an unexported field is read-only and Set panics. Each
				// candidate traversal enforces this locally so deep embeddings cannot
				// bypass validation.
				if field.Anonymous && !field.IsExported() &&
					field.Type.Kind() == reflect.Pointer {
					if terminal, ok := derefType(field.Type); ok && terminal.Kind() == reflect.Struct {
						return nil, fmt.Errorf(
							"struct %s has an unexported anonymous pointer %s that cannot be allocated",
							t, field.Name,
						)
					}
				}
				name, tagged := structFieldBindName(field)
				path := field.Name
				if embedded.path != empty {
					path = embedded.path + "." + field.Name
				}
				index := append(slices.Clone(embedded.index), i)
				if field.Anonymous && !tagged && fieldType.Kind() == reflect.Struct {
					multiplicity := max(count[embedded.typ], 1)
					previous := nextCount[fieldType]
					if previous == 0 {
						next = append(next, bindEmbeddedType{
							typ:   fieldType,
							path:  path,
							index: index,
							depth: embedded.depth + 1,
						})
					}
					if previous < 2 && previous+multiplicity > 1 {
						alternate := path
						if multiplicity > 1 {
							alternate = alternatePaths[embedded.typ] + "." + field.Name
						}
						alternatePaths[fieldType] = alternate
					}
					nextCount[fieldType] = min(previous+multiplicity, 2)
					continue
				}
				candidate := bindFieldCandidate{
					name:   name,
					path:   path,
					index:  index,
					typ:    field.Type,
					depth:  embedded.depth + 1,
					tagged: tagged,
				}
				candidates = append(candidates, candidate)
				if count[embedded.typ] > 1 {
					duplicate := candidate
					duplicate.path = alternatePaths[embedded.typ] + "." + field.Name
					candidates = append(candidates, duplicate)
				}
				if len(candidates) > maxStructBindCandidates {
					return nil, fmt.Errorf(
						"struct %s exceeds %d embedded binding candidates", t, maxStructBindCandidates,
					)
				}
			}
		}
	}
	return candidates, nil
}

// resolvePromotedBindFields rejects folded-name collisions that remain after
// shallow-member dominance. At equal depth, one explicit JSON name may dominate
// untagged claims only when every contender has that same exact name.
func resolvePromotedBindFields(t reflect.Type, candidates []bindFieldCandidate) error {
	groups := make(map[string]int)
	grouped := make([][]bindFieldCandidate, 0)
	for _, candidate := range candidates {
		folded := foldBindName(candidate.name)
		index, exists := groups[folded]
		if !exists {
			index = len(grouped)
			groups[folded] = index
			grouped = append(grouped, nil)
		}
		grouped[index] = append(grouped[index], candidate)
	}
	for _, group := range grouped {
		shallowest := group[0].depth
		contenders := make([]bindFieldCandidate, 0, len(group))
		for _, candidate := range group {
			if candidate.depth == shallowest {
				contenders = append(contenders, candidate)
			}
		}
		if len(contenders) == 1 || uniqueTaggedBindName(contenders) {
			continue
		}
		return bindFieldConflictError(t, contenders)
	}
	return nil
}

// uniqueTaggedBindName reports whether equal-depth claims have one exact name
// and one explicitly tagged claimant, matching existing JSON tag dominance.
func uniqueTaggedBindName(candidates []bindFieldCandidate) bool {
	tagged := -1
	for i, candidate := range candidates {
		if candidate.name != candidates[0].name {
			return false
		}
		if candidate.tagged {
			if tagged >= 0 {
				return false
			}
			tagged = i
		}
	}
	return tagged >= 0
}

// bindFieldConflictError identifies the struct, bind keys and competing paths.
func bindFieldConflictError(t reflect.Type, candidates []bindFieldCandidate) error {
	detailCount := min(len(candidates), 2)
	details := make([]string, detailCount)
	for i, candidate := range candidates[:detailCount] {
		details[i] = fmt.Sprintf("%s (%q)", candidate.path, candidate.name)
	}
	duplicate := true
	for _, candidate := range candidates[1:] {
		if candidate.name != candidates[0].name {
			duplicate = false
			break
		}
	}
	if duplicate {
		return fmt.Errorf(
			"ambiguous bind name %q in struct %s: duplicate exact bind name on fields %s",
			candidates[0].name, t, strings.Join(details, ", "),
		)
	}
	return fmt.Errorf(
		"ambiguous bind names in struct %s: Unicode case-folding conflict between fields %s",
		t, strings.Join(details, ", "),
	)
}

// foldBindName returns a deterministic key for Unicode simple case folding.
// Each rune is represented by the smallest member of its complete fold cycle.
func foldBindName(name string) string {
	var buf [64]byte
	return string(appendFoldedName(buf[:0], name))
}

// appendFoldedName also supports stack-backed lookups for unknown JSON keys.
func appendFoldedName(folded []byte, name string) []byte {
	for _, r := range name {
		if r < utf8.RuneSelf {
			if 'a' <= r && r <= 'z' {
				r -= 'a' - 'A'
			}
			folded = append(folded, byte(r))
			continue
		}
		canonical := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < canonical {
				canonical = next
			}
		}
		folded = utf8.AppendRune(folded, canonical)
	}
	return folded
}

// recursiveStructCache records whether a struct type occurs in its own nested
// struct/pointer field graph. The answer is a property of the type, not of a
// particular request, and is therefore cached across requests.
var recursiveStructCache sync.Map

// isRecursiveStruct reports whether t can reach itself through nested struct
// fields and pointer chains. A struct that merely contains a different recursive
// type is not itself recursive and keeps the ordinary allocation rule.
func isRecursiveStruct(t reflect.Type) bool {
	t, ok := derefType(t)
	if !ok || t.Kind() != reflect.Struct {
		return false
	}
	if cached, ok := recursiveStructCache.Load(t); ok {
		return cached.(bool)
	}
	visited := make(map[reflect.Type]bool)
	var reachesSelf func(reflect.Type) bool
	reachesSelf = func(current reflect.Type) bool {
		for _, field := range structFieldsOf(current) {
			fieldType, ok := derefType(field.typ)
			if !ok || fieldType.Kind() != reflect.Struct {
				continue
			}
			if fieldType == t {
				return true
			}
			if !visited[fieldType] {
				visited[fieldType] = true
				if reachesSelf(fieldType) {
					return true
				}
			}
		}
		return false
	}
	recursive := reachesSelf(t)
	// LoadOrStore matches the other sync.Map caches: a concurrent writer's
	// identical answer wins and the redundant computation is simply dropped.
	recursiveStructCache.LoadOrStore(t, recursive)
	return recursive
}

// structFieldsOf returns the cached bindable-field list of a struct type.
func structFieldsOf(t reflect.Type) []structField {
	fields, _ := structBindPlanOf(t)
	return fields
}

// jsonStructFieldsCache stores exact JSON member names and their field types.
// encoding/json otherwise matches struct fields case-insensitively, so exact
// validation, exact filtering and the identity decoder look members up here. The
// optimized record decoder uses its own startup plan. The lookup follows JSON
// promotion and dominance rules rather than the flat form-binding field list.
var jsonStructFieldsCache sync.Map

// jsonFieldSet separates GBL's exact names from the names encoding/json
// would also accept through case folding.
type jsonFieldSet struct {
	exact        map[string]*jsonFieldCandidate
	folded       map[string]struct{}
	maxFoldedLen int
}

// matchesFolded only runs on exact misses. An input rune can take at most
// four bytes for every byte of its folded representation.
func (s *jsonFieldSet) matchesFolded(name string) bool {
	if len(name) > utf8.UTFMax*s.maxFoldedLen {
		return false
	}
	var buf [64]byte
	_, ok := s.folded[string(appendFoldedName(buf[:0], name))]
	return ok
}

// jsonStructFieldsOf returns the dominant exact members, including promoted fields.
func jsonStructFieldsOf(t reflect.Type) map[string]*jsonFieldCandidate {
	return jsonFieldSetOf(t).exact
}

// jsonFieldSetOf shares immutable member lookups across routes and requests.
func jsonFieldSetOf(t reflect.Type) *jsonFieldSet {
	if cached, ok := jsonStructFieldsCache.Load(t); ok {
		return cached.(*jsonFieldSet)
	}
	lookup := computeJSONStructFields(t)
	actual, _ := jsonStructFieldsCache.LoadOrStore(t, lookup)
	return actual.(*jsonFieldSet)
}

// jsonFieldCandidate is one possible exact member before dominance resolution.
type jsonFieldCandidate struct {
	// name is the exact request key after applying the binding name rule.
	name string
	// index identifies the promoted field path.
	index []int
	// typ is the value type used for recursive filtering.
	typ reflect.Type
	// jsonName is the standard-library JSON name used for canonical decoding.
	jsonName string
	// jsonKey is the escaped canonical name used when filtering object members.
	jsonKey []byte
	// tagged records whether name came from an explicit JSON tag.
	tagged bool
	// rewrite records whether filtering must replace the request key with jsonKey.
	rewrite bool
	// direct records whether identity decoding is required to select this field.
	direct bool
	// quoted records whether the string option requires quoted scalar input.
	quoted bool
}

// jsonTagInfo is the parsed JSON tag used by every exact-binding path.
type jsonTagInfo struct {
	// name is the validated request key or the field-name fallback.
	name string
	// tagged records whether an explicit valid JSON name supplied the key.
	tagged bool
	// ignored reports whether the complete JSON tag is a single hyphen.
	ignored bool
	// stringOption reports whether the tag contains the string option.
	stringOption bool
}

// parseJSONTag applies the shared field-name, ignore, and option rules.
func parseJSONTag(field reflect.StructField) jsonTagInfo {
	tag := field.Tag.Get("json")
	name, options, _ := strings.Cut(tag, ",")
	info := jsonTagInfo{name: name, ignored: tag == "-"}
	for option := range strings.SplitSeq(options, ",") {
		if option == "string" {
			info.stringOption = true
			break
		}
	}
	if !info.ignored && validJSONFieldName(name) {
		info.tagged = true
	} else {
		info.name = lowerFirst(field.Name)
	}
	return info
}

// bindableStructField reports whether a field participates in struct binding.
// Unexported anonymous structs may still promote their exported members.
func bindableStructField(field reflect.StructField) bool {
	return bindableTaggedStructField(field, parseJSONTag(field))
}

// bindableTaggedStructField applies field visibility to an already parsed tag.
func bindableTaggedStructField(field reflect.StructField, tag jsonTagInfo) bool {
	if tag.ignored {
		return false
	}
	fieldType := field.Type
	if field.Anonymous && fieldType.Kind() == reflect.Pointer {
		fieldType = fieldType.Elem()
	}
	if field.IsExported() {
		return true
	}
	return field.Anonymous && fieldType.Kind() == reflect.Struct
}

// computeJSONStructFields mirrors encoding/json breadth-first field
// promotion, then applies exact bind names. Shallower members dominate deeper
// ones; equal-depth members conflict unless one name came from a JSON tag.
func computeJSONStructFields(t reflect.Type) *jsonFieldSet {
	// jsonEmbeddedType is one anonymous struct queued for the next breadth level.
	type jsonEmbeddedType struct {
		// typ is the embedded struct type to scan.
		typ reflect.Type
		// index is the field path from the root to typ.
		index []int
	}

	var current []jsonEmbeddedType
	next := []jsonEmbeddedType{{typ: t}}
	var count, nextCount map[reflect.Type]int
	visited := make(map[reflect.Type]bool)
	var candidates []jsonFieldCandidate

	for len(next) > 0 {
		current, next = next, current[:0]
		count, nextCount = nextCount, make(map[reflect.Type]int)
		for _, embedded := range current {
			if visited[embedded.typ] {
				continue
			}
			visited[embedded.typ] = true
			for i := range embedded.typ.NumField() {
				field := embedded.typ.Field(i)
				tag := parseJSONTag(field)
				if !bindableTaggedStructField(field, tag) {
					continue
				}
				fieldType := field.Type
				if field.Anonymous && fieldType.Kind() == reflect.Pointer {
					fieldType = fieldType.Elem()
				}

				name, tagged := tag.name, tag.tagged
				index := make([]int, len(embedded.index)+1)
				copy(index, embedded.index)
				index[len(embedded.index)] = i

				if field.Anonymous && !tagged && fieldType.Kind() == reflect.Struct {
					nextCount[fieldType]++
					if nextCount[fieldType] == 1 {
						next = append(next, jsonEmbeddedType{typ: fieldType, index: index})
					}
					continue
				}
				candidate := jsonFieldCandidate{
					name: name, index: index, typ: field.Type, tagged: tagged,
					jsonName: name,
				}
				if !tagged {
					candidate.jsonName = field.Name
				}
				quotedType := field.Type
				if quotedType.Name() == "" && quotedType.Kind() == reflect.Pointer {
					quotedType = quotedType.Elem()
				}
				if tag.stringOption {
					switch quotedType.Kind() {
					case reflect.Bool, reflect.String,
						reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
						reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
						reflect.Float32, reflect.Float64:
						candidate.quoted = true
					default:
						// Other kinds do not support the string option.
					}
				}
				candidates = append(candidates, candidate)
				if count[embedded.typ] > 1 {
					// Repeated embedding paths make this name ambiguous even when
					// the shared embedded type itself was queued only once.
					candidates = append(candidates, candidate)
				}
			}
		}
	}

	standardCandidates := slices.Clone(candidates)
	for i := range standardCandidates {
		standardCandidates[i].name = standardCandidates[i].jsonName
	}
	standard := selectJSONFields(standardCandidates)
	ordered := make([]*jsonFieldCandidate, 0, len(standard))
	for _, field := range standard {
		ordered = append(ordered, field)
	}
	slices.SortFunc(ordered, func(a, b *jsonFieldCandidate) int {
		return slices.Compare(a.index, b.index)
	})
	folded := make(map[string]*jsonFieldCandidate, len(standard))
	for _, field := range ordered {
		key := foldBindName(field.name)
		if folded[key] == nil {
			folded[key] = field
		}
	}
	lookup := selectJSONFields(candidates)
	for name, field := range lookup {
		selected := standard[name]
		if selected == nil {
			selected = folded[foldBindName(name)]
		}
		field.rewrite = selected == nil || !slices.Equal(selected.index, field.index)
		if field.rewrite {
			selected = standard[field.jsonName]
			field.direct = selected == nil || !slices.Equal(selected.index, field.index)
			field.jsonKey, _ = json.Marshal(field.jsonName)
		}
	}
	set := &jsonFieldSet{exact: lookup, folded: make(map[string]struct{}, len(folded))}
	for name := range folded {
		set.folded[name] = struct{}{}
		set.maxFoldedLen = max(set.maxFoldedLen, len(name))
	}
	return set
}

// selectJSONFields selects the shallowest dominant candidate by exact name.
// A tagged field wins a depth tie. Equally ranked candidates cancel each other.
func selectJSONFields(candidates []jsonFieldCandidate) map[string]*jsonFieldCandidate {
	slices.SortFunc(candidates, compareJSONFieldCandidates)
	lookup := make(map[string]*jsonFieldCandidate, len(candidates))
	for start := 0; start < len(candidates); {
		end := start + 1
		for end < len(candidates) && candidates[end].name == candidates[start].name {
			end++
		}
		first := &candidates[start]
		if end-start == 1 || len(first.index) != len(candidates[start+1].index) ||
			first.tagged != candidates[start+1].tagged {
			lookup[first.name] = first
		}
		start = end
	}
	return lookup
}

// compareJSONFieldCandidates orders members by name, depth, tag priority and
// field index so the first candidate in each name group wins dominance resolution.
func compareJSONFieldCandidates(a, b jsonFieldCandidate) int {
	if order := strings.Compare(a.name, b.name); order != 0 {
		return order
	}
	if len(a.index) != len(b.index) {
		if len(a.index) < len(b.index) {
			return -1
		}
		return 1
	}
	if a.tagged != b.tagged {
		if a.tagged {
			return -1
		}
		return 1
	}
	return slices.Compare(a.index, b.index)
}

// validJSONFieldName reports whether encoding/json accepts name as an explicit
// tag. Empty and invalid names fall back to the normal Go field name.
func validJSONFieldName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			continue
		}
		if !strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", r) {
			return false
		}
	}
	return true
}

// lowerFirst lowercases the first rune of s, leaving the rest verbatim. It
// bridges an exported struct field PascalCase name (Name) to the lowercase
// key clients usually send (name), so no JSON tag is needed. Request keys are
// matched exactly and never transformed.
func lowerFirst(s string) string {
	if s == empty {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	if lr := unicode.ToLower(r); lr != r {
		return string(lr) + s[size:]
	}
	return s
}

// structFieldBindName returns the form/path bind key for a direct field. It
// applies the same tag rules as parseJSONTag, so one field binds under one key
// whether its value arrives from a form, a path segment or JSON: a tag name
// encoding/json rejects falls back to the lowercased Go field name everywhere.
func structFieldBindName(field reflect.StructField) (string, bool) {
	info := parseJSONTag(field)
	return info.name, info.tagged
}

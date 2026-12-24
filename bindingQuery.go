// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"net/url"
	"reflect"
)

// maxDirectQueryFields bounds the stack scratch and the linear key search.
const maxDirectQueryFields = 8

// queryField identifies a direct scalar or byte slice. A negative slot selects the
// first query value. Nonnegative slots refer to the route's path captures.
type queryField struct {
	// name is the binding name matched against query keys and path parameters.
	name string
	// index identifies the direct destination field in the argument struct.
	index int
	// slot selects a path capture or is negative to use the first query value.
	slot int
}

// planQueryFields selects single value structs whose fields need no recursion,
// repeated values or embedded pointer allocation. Other shapes use the form binder.
func planQueryFields(p *bindPlan, segments []segmentMeta) []queryField {
	if len(p.types) != 1 || p.types[0].Kind() != reflect.Struct {
		return nil
	}
	if len(p.structFields[0]) == 0 || len(p.structFields[0]) > maxDirectQueryFields {
		return nil
	}
	fields := make([]queryField, len(p.structFields[0]))
	for i, f := range p.structFields[0] {
		if len(f.index) != 1 || f.typ.Kind() == reflect.Pointer || !pathValueCapable(f.typ) {
			return nil
		}
		field := queryField{name: f.name, index: f.index[0], slot: -1}
		slot := 0
		for _, seg := range segments {
			if seg.isVar {
				if seg.paramName == f.name {
					field.slot = slot
					break
				}
				slot++
			}
		}
		fields[i] = field
	}
	return fields
}

// bindQueryStruct validates every pair before converting fields in declaration
// order. Even ignored or shadowed keys must pass strict syntax checks. The
// addressable result belongs to the request and may escape through Validate.
func (c *Context) bindQueryStruct() (reflect.Value, error) {
	plan := &c.rh.plan
	fields := plan.queryFields
	var values [maxDirectQueryFields]string
	var seen uint8
	it := queryIterator{raw: c.request.URL.RawQuery}
	// The bounded field scan selects the destination directly. A separate
	// queryKeys lookup would repeat the same selection for every pair.
	for it.offset < len(it.raw) {
		key, value, plain, ok, err := it.nextStrictKey()
		if err != nil {
			writeRequestError(&requestClientError{err: err}, c.logger)
		}
		if !ok {
			break
		}
		for i, f := range fields {
			if f.name != key {
				continue
			}
			if f.slot >= 0 || seen&(1<<i) != 0 {
				break
			}
			if !plain {
				value, err = url.QueryUnescape(value)
				if err != nil {
					writeRequestError(&requestClientError{err: err}, c.logger)
				}
			}
			values[i] = value
			seen |= 1 << i
			break
		}
	}
	dst := reflect.New(plan.types[0]).Elem()
	for i, f := range fields {
		value := values[i]
		if f.slot >= 0 {
			value = c.pathValues.values[f.slot]
		} else if seen&(1<<i) == 0 {
			continue
		}
		if err := setTextValue(dst.Field(f.index), []string{value}); err != nil {
			if f.slot >= 0 {
				return reflect.Value{}, fmt.Errorf("path field %q: %w", f.name, err)
			}
			return reflect.Value{}, fmt.Errorf("field %q: %w", f.name, err)
		}
	}
	return dst, nil
}

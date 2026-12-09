// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

// This file holds allocation-free whitespace and value skipping over validated JSON.

// skipJSONSpace returns the first non-whitespace position at or after index.
func skipJSONSpace(body []byte, index int) int {
	for index < len(body) {
		switch body[index] {
		case ' ', '\t', '\r', '\n':
			index++
		default:
			return index
		}
	}
	return index
}

// scanJSONStringEnd requires body[index] to open a validated string, so it omits bounds checks.
func scanJSONStringEnd(body []byte, index int) int {
	index++
	for body[index] != '"' {
		if body[index] == '\\' {
			index++
		}
		index++
	}
	return index + 1
}

// skipJSONValueEnd returns the end of one already validated JSON value.
func skipJSONValueEnd(body []byte, index int) int {
	switch body[index] {
	case '"':
		return scanJSONStringEnd(body, index)
	case '{', '[':
		depth := 0
		for index < len(body) {
			switch body[index] {
			case '"':
				index = scanJSONStringEnd(body, index)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return index + 1
				}
			}
			index++
		}
		return index
	default:
		for index < len(body) {
			switch body[index] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return index
			}
			index++
		}
		return index
	}
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package config provides typed, reloadable application settings.
// Importing it enables Boot, including for standalone local configuration.
package config

import (
	_ "github.com/gblgo/gbl/boot"
	"github.com/gblgo/gbl/boot/internal/snapshot"
)

// Bind declares a package-level configuration reader for a path below gbl.
// Read it after startup. Validation runs before publishing the entire snapshot.
// A nil validator checks only decoding. Validators must be pure and their
// errors should be safe to log. Bind related fields as one struct to read a
// consistent version across fields.
func Bind[T any](path string, validate func(T) error) func() T {
	return snapshot.Bind(&snapshot.Default, path, validate)
}

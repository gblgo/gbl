// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build !windows

package main

import (
	"os"
	"path/filepath"
)

// addUserPath configures the current Unix shell to include the user's GBL launcher directory.
func addUserPath(home, _ string) error {
	return configureShell(home, filepath.Base(os.Getenv("SHELL")))
}

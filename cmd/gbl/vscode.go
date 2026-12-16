// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

// adapterPath is outside PATH. Only a workspace that opts in via
// go.alternateTools runs the launcher in its Delve forwarding mode.
func adapterPath(home string) string {
	name := "gbl-dlv"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(home, ".gbl", "vscode", "bin", name)
}

// Use a separate executable name so tooling launched by Delve still finds
// the original go on PATH. Neither adapter is installed as go or dlv.
func goAdapterPath(adapter string) string {
	return filepath.Join(filepath.Dir(adapter), "gbl-go"+filepath.Ext(adapter))
}

// planVSCode enables the Go extension's test actions without rewriting
// test selectors or appending a static overlay to shared test flags.
// Existing JSONC may contain comments and trailing commas. Keep it intact.
func planVSCode(adapter string) ([]ideFile, string, error) {
	enable := map[string]string{"GBL_DEBUG_ROUTES": "1"}
	previous := map[string]any{
		"go.alternateTools": map[string]string{"dlv": filepath.ToSlash(adapter)},
		"go.testEnvVars":    enable,
	}
	settings := map[string]any{
		"go.alternateTools": map[string]string{
			"dlv": filepath.ToSlash(adapter),
			"go":  filepath.ToSlash(goAdapterPath(adapter)),
		},
		"go.testEnvVars": map[string]string{
			"GBL_DEBUG_ROUTES": "1",
			"GBL_TEST_ROOT":    "${workspaceFolder}",
		},
	}
	launch := func(folder string) map[string]any {
		return map[string]any{
			"version": "0.2.0",
			"configurations": []map[string]any{
				{"name": "GBL", "type": "go", "request": "launch", "mode": "debug", "program": folder, "env": enable},
				{"name": "GBL Test", "type": "go", "request": "launch", "mode": "test", "program": folder, "env": enable},
			},
		}
	}
	config := func(obj map[string]any) string {
		// All keys and leaf values are strings.
		data, _ := json.MarshalIndent(obj, "", "  ")
		return string(data) + "\n"
	}
	files, err := planIDEFiles(".vscode", []ideFile{
		{name: "settings.json", content: config(settings), previous: config(previous)},
		{name: "launch.json", content: config(launch("${workspaceFolder}"))},
	})
	if !errors.Is(err, errIDEConflict) {
		return files, "VS Code: open this folder and use Run Test, Debug Test or F5 (GBL).", err
	}
	workspace := func(options map[string]any) string {
		return config(map[string]any{
			"folders":  []map[string]string{{"name": "GBL App", "path": ".."}},
			"settings": options,
			"launch":   launch("${workspaceFolder:GBL App}"),
		})
	}
	files, err = planIDEFiles(".vscode", []ideFile{
		{name: "GBL.code-workspace", content: workspace(settings), previous: workspace(previous)},
	})
	return files, "VS Code: existing files preserved. Open .vscode/GBL.code-workspace to enable Run Test and Debug Test.", err
}

// Delve accepts a dynamic manifest path. A concurrent launch with different
// build tags must not change it before Go opens the file.
func debugManifest(src []byte) (string, error) {
	return refreshOverlay(src, fmt.Sprintf("debug/%x", sha256.Sum256(src)), false)
}

// printDebugFlags is called by the VS Code launcher before starting Delve.
// Quote the whole flag (Go's GOFLAGS syntax) to preserve spaces in home paths.
// An empty result tells the launcher to leave its environment unchanged.
func printDebugFlags(src []byte, defaults string) error {
	if len(src) == 0 {
		return nil
	}
	path, err := debugManifest(src)
	if err != nil {
		return err
	}
	flags, err := debugFlags(defaults, path)
	if err != nil {
		return err
	}
	fmt.Println(flags)
	return nil
}

func debugFlags(defaults, overlay string) (string, error) {
	flag := "-overlay=" + filepath.ToSlash(overlay)
	if strings.ContainsAny(flag, "\r\n") {
		return "", errors.New("line break in overlay path")
	}
	if strings.ContainsAny(flag, " \t") {
		switch {
		case !strings.Contains(flag, "\""):
			flag = "\"" + flag + "\""
		case !strings.Contains(flag, "'"):
			flag = "'" + flag + "'"
		default:
			return "", errors.New("cannot quote overlay path for GOFLAGS")
		}
	}
	return strings.TrimSpace(defaults + " " + flag), nil
}

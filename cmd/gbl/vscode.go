// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

const (
	vsCodeDir       = ".vscode"
	workspaceFolder = "${workspaceFolder}"
	alternateTools  = "go.alternateTools"
	testEnvVars     = "go.testEnvVars"
)

// Check for configuration conflicts before installing any tools.
func initializeVSCode(home string, persistPath func(home, bin string) error) error {
	adapter := adapterPath(home)
	files, message, err := planVSCode(adapter)
	if err != nil {
		return err
	}
	if err := initializeLauncher(home, []string{adapter, goAdapterPath(adapter)}, persistPath); err != nil {
		return err
	}
	if err := writeIDEFiles(vsCodeDir, files); err != nil {
		return err
	}
	fmt.Println(message)
	return nil
}

// adapterPath is outside PATH. Only a workspace that opts in via
// go.alternateTools runs the launcher in its Delve forwarding mode.
func adapterPath(home string) string {
	return filepath.Join(home, launcherHome, "vscode", "bin", executableName(cli.DelveAdapter))
}

// goAdapterPath selects the test adapter without shadowing the original Go executable.
func goAdapterPath(adapter string) string {
	return filepath.Join(filepath.Dir(adapter), cli.GoAdapter+filepath.Ext(adapter))
}

// planVSCode enables the Go extension's test actions without rewriting
// test selectors or appending a static overlay to shared test flags.
// Existing JSONC may contain comments and trailing commas. Keep it intact.
func planVSCode(adapter string) ([]ideFile, string, error) {
	enable := map[string]string{cli.DebugRoutesEnv: cli.DebugRoutesEnabled}
	previous := map[string]any{
		alternateTools: map[string]string{cli.Delve: filepath.ToSlash(adapter)},
		testEnvVars:    enable,
	}
	settings := map[string]any{
		alternateTools: map[string]string{
			cli.Delve:  filepath.ToSlash(adapter),
			cli.GoTool: filepath.ToSlash(goAdapterPath(adapter)),
		},
		testEnvVars: map[string]string{
			cli.DebugRoutesEnv: cli.DebugRoutesEnabled,
			cli.TestRootEnv:    workspaceFolder,
		},
	}
	launch := func(folder string) map[string]any {
		configuration := func(name, mode string) map[string]any {
			return map[string]any{
				"name": name, "type": "go", "request": "launch",
				"mode": mode, "program": folder, "env": enable,
			}
		}
		return map[string]any{
			"version": "0.2.0",
			"configurations": []map[string]any{
				configuration("GBL", "debug"),
				configuration("GBL Test", "test"),
			},
		}
	}
	config := func(obj map[string]any) string {
		// All keys and leaf values are strings.
		data, _ := json.MarshalIndent(obj, "", "  ")
		return string(data) + "\n"
	}
	files, err := planIDEFiles(vsCodeDir, []ideFile{
		{name: "settings.json", content: config(settings), previous: config(previous)},
		{name: "launch.json", content: config(launch(workspaceFolder))},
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
	files, err = planIDEFiles(vsCodeDir, []ideFile{
		{name: "GBL.code-workspace", content: workspace(settings), previous: workspace(previous)},
	})
	return files, "VS Code: existing files preserved. Open .vscode/GBL.code-workspace to enable Run Test and Debug Test.", err
}

// debugManifest publishes a content-isolated overlay for Delve builds.
func debugManifest(src []byte) (string, error) {
	return refreshOverlay(src, fmt.Sprintf("debug/%x", sha256.Sum256(src)), false)
}

// printDebugFlags prepares the overlay for a DAP launch's selected build inputs.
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

// debugFlags appends an overlay option to GOFLAGS and quotes paths containing whitespace.
func debugFlags(defaults, overlay string) (string, error) {
	flag, err := quoteGoFlag("-" + cli.OverlayFlag + "=" + filepath.ToSlash(overlay))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(defaults + " " + flag), nil
}

// quoteGoFlag keeps one option together in GOFLAGS. Go accepts either
// quote delimiter but cannot escape a matching quote within the word.
func quoteGoFlag(flag string) (string, error) {
	if strings.ContainsAny(flag, "\r\n") {
		return "", errors.New("line break in GOFLAGS option")
	}
	if strings.ContainsAny(flag, " \t") {
		switch {
		case !strings.Contains(flag, "\""):
			return "\"" + flag + "\"", nil
		case !strings.Contains(flag, "'"):
			return "'" + flag + "'", nil
		default:
			return "", errors.New("cannot quote option for GOFLAGS")
		}
	}
	return flag, nil
}

// prepareDebugDirectory resolves relative -modfile paths before changing
// the CLI process's working directory. It also updates flags and GOFLAGS.
func prepareDebugDirectory(dir string, flags []string, defaults []byte) ([]byte, error) {
	words, err := goWords(string(defaults))
	if err != nil {
		return nil, err
	}
	for _, args := range [][]string{flags, words} {
		for i := 0; i < len(args); i++ {
			name, value, assigned := cli.SplitFlag(args[i])
			if name != cli.ModFileFlag {
				continue
			}
			if !assigned {
				i++
				if i == len(args) {
					return nil, errors.New("missing value for -modfile")
				}
				value = args[i]
			}
			if value == "" {
				continue
			}
			path, err := filepath.Abs(value)
			if err != nil {
				return nil, err
			}
			if assigned {
				args[i] = "-" + cli.ModFileFlag + "=" + path
			} else {
				args[i] = path
			}
		}
	}
	for i, word := range words {
		words[i], err = quoteGoFlag(word)
		if err != nil {
			return nil, err
		}
	}
	normalized := strings.Join(words, " ")
	if err := os.Setenv(cli.GoFlagsEnv, normalized); err != nil {
		return nil, err
	}
	if err := os.Chdir(dir); err != nil {
		return nil, err
	}
	return []byte(normalized), nil
}

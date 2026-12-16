// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package overlay

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Coverage retains an existing -toolexec command and the index immediately
// following it in argv. A wrapper inherited via GOFLAGS has index zero.
type Coverage struct {
	Wrapper []string
	After   int
}

// For run/build with coverage, cmd/go sends the virtual filename straight
// to the cover tool. Use the current CLI as a per-build -toolexec shim.
// This keeps the main package in coverage without editing the application.
func (c *Coverage) flag(manifest string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	// Go's -toolexec accepts whole quoted words, without backslash escapes.
	words := append([]string{exe, "cover-tool", manifest, strconv.Itoa(len(c.Wrapper))}, c.Wrapper...)
	for i, word := range words {
		switch {
		case !strings.Contains(word, `"`):
			words[i] = `"` + word + `"`
		case !strings.Contains(word, "'"):
			words[i] = "'" + word + "'"
		case !strings.ContainsAny(word, " \t\n\r") && word[0] != '"' && word[0] != '\'':
			// Quotes embedded in an unquoted word are ordinary characters.
		default:
			return "", fmt.Errorf("cannot quote coverage tool argument %q", word)
		}
	}
	return "-toolexec=" + strings.Join(words, " "), nil
}

// CoverTool forwards compiler, linker and version probes unchanged. Only
// the exact input path in this invocation's overlay needs translation.
func CoverTool(args []string) error {
	if len(args) < 3 {
		return errors.New("cover-tool requires a manifest, a wrapper length and a Go tool")
	}
	n, err := strconv.Atoi(args[1])
	if err != nil || n < 0 || n >= len(args)-2 {
		return errors.New("invalid cover-tool wrapper length")
	}
	manifest, command := args[0], args[2:]
	tool, params := command[n], command[n+1:]
	if strings.TrimSuffix(filepath.Base(tool), ".exe") == "cover" {
		data, err := os.ReadFile(manifest)
		if err != nil {
			return err
		}
		var files struct{ Replace map[string]string }
		if err := json.Unmarshal(data, &files); err != nil {
			return err
		}
		for i, arg := range params {
			if actual := files.Replace[arg]; actual != "" {
				params[i] = actual
			}
		}
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

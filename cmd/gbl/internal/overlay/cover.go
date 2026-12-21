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

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

const (
	fullVersionFlag = "-V=full"
	outputListFlag  = "outfilelist"
)

// Coverage retains an existing -toolexec command and the index immediately
// following it in argv. A wrapper inherited via GOFLAGS has index zero.
type Coverage struct {
	// Wrapper contains the existing tool-execution command and its arguments.
	Wrapper []string
	// After is the argv index after the wrapper option or zero when inherited from GOFLAGS.
	After int
}

// flag composes a per-build shim that excludes generated registration from
// coverage while preserving the application's instrumentation and wrapper.
func (c *Coverage) flag(manifest string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	// Go's -toolexec accepts whole quoted words, without backslash escapes.
	words := append([]string{exe, cli.CoverTool, manifest, strconv.Itoa(len(c.Wrapper))}, c.Wrapper...)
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
	return "-" + cli.ToolExecFlag + "=" + strings.Join(words, " "), nil
}

// CoverTool forwards tools through the existing wrapper and supplies generated
// compiler inputs without adding them to the package's coverage metadata.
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
	isCover := strings.TrimSuffix(filepath.Base(tool), ".exe") == "cover"
	if isCover {
		filtered, list, err := coverInputs(manifest, params)
		if err != nil {
			return err
		}
		if list != "" {
			defer func() { _ = os.Remove(list) }()
		}
		command = append(command[:n+1:n+1], filtered...)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if isCover && len(params) == 1 && params[0] == fullVersionFlag {
		// Extend the wrapper's tool identity so cached instrumentation cannot
		// retain generated coverage. The suffix also preserves devel build IDs.
		var version strings.Builder
		cmd.Stdout = &version
		if err := cmd.Run(); err != nil {
			_, outputErr := fmt.Fprint(os.Stdout, version.String())
			return errors.Join(err, outputErr)
		}
		_, err := fmt.Fprintln(os.Stdout,
			strings.TrimRight(version.String(), "\r\n")+"-gbl-uncovered-routes-v1")
		return err
	}
	return cmd.Run()
}

// coverInputs pairs package inputs with their compiler outputs and removes
// generated registration from both lists, retaining the covervars output.
func coverInputs(manifest string, params []string) ([]string, string, error) {
	if len(params) == 1 && (params[0] == "-V" || params[0] == fullVersionFlag) {
		return params, "", nil
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		return nil, "", err
	}
	var files struct{ Replace map[string]string }
	if err := json.Unmarshal(data, &files); err != nil {
		return nil, "", err
	}
	matched := false
	for _, arg := range params {
		matched = matched || files.Replace[arg] != ""
	}
	if !matched {
		return params, "", nil
	}

	// Package instrumentation uses value flags followed by source inputs.
	var pkgcfg, list string
	var listAssigned bool
	listArg, first := 0, 0
	for first < len(params) && strings.HasPrefix(params[first], "-") {
		arg := params[first]
		first++
		if arg == "--" {
			break
		}
		name, value, assigned := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !assigned {
			if first == len(params) {
				return nil, "", fmt.Errorf("missing cover flag value: %s", arg)
			}
			value = params[first]
			first++
		}
		switch name {
		case "pkgcfg":
			pkgcfg = value
		case outputListFlag:
			list, listArg, listAssigned = value, first-1, assigned
		}
	}
	if pkgcfg == "" || list == "" {
		return nil, "", errors.New("generated coverage inputs require -pkgcfg and -outfilelist")
	}
	data, err = os.ReadFile(list)
	if err != nil {
		return nil, "", err
	}
	// Preserve spaces in filenames and accept lists written with CRLF.
	lines := strings.ReplaceAll(string(data), "\r\n", "\n")
	outputs := strings.Split(strings.TrimSuffix(lines, "\n"), "\n")
	if len(outputs) != len(params)-first+1 {
		return nil, "", errors.New("cover output list does not match source inputs")
	}
	inputs := make([]string, 0, len(params)-first)
	kept := []string{outputs[0]}
	for i, input := range params[first:] {
		if actual := files.Replace[input]; actual != "" {
			src, err := os.ReadFile(actual)
			if err != nil {
				return nil, "", err
			}
			// cmd/go still compiles this output at its original list position.
			if err := os.WriteFile(outputs[i+1], src, 0666); err != nil {
				return nil, "", err
			}
			continue
		}
		inputs = append(inputs, input)
		kept = append(kept, outputs[i+1])
	}
	if len(inputs) == 0 {
		return nil, "", errors.New("coverage requires a non-generated source input")
	}
	f, err := os.CreateTemp(filepath.Dir(manifest), "cover-outfiles-*")
	if err != nil {
		return nil, "", err
	}
	_, err = f.WriteString(strings.Join(kept, "\n") + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, "", errors.Join(err, os.Remove(f.Name()))
	}
	filtered := append([]string{}, params[:first]...)
	filtered[listArg] = f.Name()
	if listAssigned {
		filtered[listArg] = "-" + outputListFlag + "=" + f.Name()
	}
	filtered = append(filtered, inputs...)
	return filtered, f.Name(), nil
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

// Decode just the launch fields used by the generator. A null environment
// value removes an inherited variable from the child process.
type debugLaunch struct {
	Mode       string             `json:"mode"`
	Program    string             `json:"program"`
	DlvCwd     string             `json:"dlvCwd"`
	BuildFlags json.RawMessage    `json:"buildFlags"`
	Env        map[string]*string `json:"env"`
}

// prepareDebugLaunch leaves unrelated messages and editor-specific fields intact.
func prepareDebugLaunch(ctx context.Context, body []byte) ([]byte, error) {
	var message struct {
		Type      string          `json:"type"`
		Command   string          `json:"command"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return nil, err
	}
	if message.Type != "request" || message.Command != dapLaunch {
		return body, nil
	}
	var launch debugLaunch
	if err := json.Unmarshal(message.Arguments, &launch); err != nil {
		return nil, err
	}
	if launch.Mode != "" && launch.Mode != "debug" && launch.Mode != "test" {
		return body, nil
	}
	generated, err := launch.generateFlags(ctx)
	if err != nil {
		return nil, err
	}
	if generated == "" {
		return body, nil
	}
	return launch.withGoFlags(body, generated)
}

func (launch *debugLaunch) directories() (buildDir, program string, err error) {
	if launch.Program == "" {
		return "", "", errors.New("missing debug program directory")
	}
	buildDir, err = filepath.Abs(launch.DlvCwd)
	if err != nil {
		return "", "", err
	}
	program = launch.Program
	if !filepath.IsAbs(program) {
		program = filepath.Join(buildDir, program)
	}
	info, err := os.Stat(program)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		return "", "", errors.New("debug routes require a package directory, not a named file")
	}
	return buildDir, program, nil
}

func (launch *debugLaunch) environment() []string {
	if isWindows {
		normalized := make(map[string]*string, len(launch.Env))
		for name, value := range launch.Env {
			normalized[strings.ToUpper(name)] = value
		}
		launch.Env = normalized
	}
	inherited := os.Environ()
	env := make([]string, 0, len(inherited)+len(launch.Env))
	for _, entry := range inherited {
		name, _, _ := strings.Cut(entry, "=")
		if isWindows {
			name = strings.ToUpper(name)
		}
		if _, overridden := launch.Env[name]; !overridden {
			env = append(env, entry)
		}
	}
	for name, value := range launch.Env {
		if value != nil {
			env = append(env, name+"="+*value)
		}
	}
	return env
}

func (launch *debugLaunch) generateFlags(ctx context.Context) (string, error) {
	flags, err := debugBuildFlags(launch.BuildFlags)
	if err != nil {
		return "", err
	}
	buildDir, program, err := launch.directories()
	if err != nil {
		return "", err
	}
	modules, err := debugModuleFlags(flags)
	if err != nil {
		return "", err
	}
	args := append([]string{cli.Run}, modules...)
	args = append(args, cliPackage, cli.DebugFlags)
	args = append(args, flags...)
	args = append(args, "--", program)
	cmd := exec.CommandContext(ctx, cli.GoTool, args...)
	cancelDebugGenerator(cmd)
	cmd.WaitDelay = debugWaitDelay
	cmd.Dir, cmd.Env = buildDir, launch.environment()
	out, err := frameworkOutput(cmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (launch *debugLaunch) withGoFlags(body []byte, generated string) ([]byte, error) {
	var fields, arguments map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(fields["arguments"], &arguments); err != nil {
		return nil, err
	}
	if launch.Env == nil {
		launch.Env = make(map[string]*string)
	}
	launch.Env[cli.GoFlagsEnv] = &generated
	env, err := json.Marshal(launch.Env)
	if err != nil {
		return nil, err
	}
	arguments["env"] = env
	fields["arguments"], err = json.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// Skip other flags' values even when they resemble module options.
func debugModuleFlags(flags []string) ([]string, error) {
	var modules []string
	for i := 0; i < len(flags); i++ {
		start := i
		name, _, assigned := cli.SplitFlag(flags[i])
		if !assigned && cli.GoFlag(name, true).TakesValue {
			i++
			if i == len(flags) {
				return nil, fmt.Errorf("missing value for %s", name)
			}
		}
		switch name {
		case cli.ModFlag, cli.ModFileFlag, cli.ModCacheRWFlag:
			modules = append(modules, flags[start:i+1]...)
		}
	}
	return modules, nil
}

// debugBuildFlags accepts an argument array or a single-quoted flag string.
// Reject incomplete words before using the flags to select application sources.
func debugBuildFlags(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var flags []string
	if raw[0] == '[' {
		err := json.Unmarshal(raw, &flags)
		return flags, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, err
	}
	var word strings.Builder
	inField, quoted, escaped := false, false, false
	for _, ch := range text {
		switch {
		case escaped:
			word.WriteRune(ch)
			escaped = false
		case quoted && ch == '\\':
			escaped = true
		case ch == '\'':
			quoted = !quoted
			inField = !quoted
		case !quoted && unicode.IsSpace(ch):
			if inField {
				flags = append(flags, word.String())
				word.Reset()
				inField = false
			}
		default:
			word.WriteRune(ch)
			inField = true
		}
	}
	if quoted {
		return nil, errors.New("unterminated single quote in debug buildFlags")
	}
	if inField || word.Len() != 0 {
		flags = append(flags, word.String())
	}
	return flags, nil
}

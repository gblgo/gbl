// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
	"github.com/gblgo/gbl/cmd/gbl/internal/overlay"
)

const (
	goLandDir      = ".run"
	ignoreFile     = ".gitignore"
	testOverlayDir = "test"
)

// The GoLand pre-launch task runs the project's Go command directly. The
// debugger then launches the application itself with the refreshed overlay.
const runConfig = `<component name="ProjectRunConfigurationManager">
  <configuration default="false" name="%s" type="%s" factoryName="%s">
    <module name="%s" />
    <working_directory value="$PROJECT_DIR$" />
    <go_parameters value="-overlay &quot;$USER_HOME$/%s/` + overlay.ManifestName + `&quot;" />
    <kind value="DIRECTORY" />
    <directory value="$PROJECT_DIR$" />
    <method v="2">
      <option name="GoBeforeRunTask" enabled="true" command="run ` + cli.Package + ` %s" />
    </method>
  </configuration>
</component>
`

// cachePath separates different checkouts of the same module. Store only a
// home-relative path in the IDE configuration, even if the home has spaces.
func cachePath(project string) string {
	project = filepath.Clean(project)
	if isWindows {
		project = strings.ToLower(project)
	}
	hash := sha256.Sum256([]byte(project))
	return fmt.Sprintf(launcherHome+"/overlays/%x", hash[:12])
}

// moduleName uses an existing single-module project name where available.
// New GoLand projects default to the directory name.
func moduleName(project string) (string, error) {
	data, err := os.ReadFile(filepath.Join(project, ".idea", "modules.xml"))
	if errors.Is(err, os.ErrNotExist) {
		return filepath.Base(project), nil
	}
	if err != nil {
		return "", err
	}
	var modules struct {
		Entries []struct {
			File string `xml:"filepath,attr"`
		} `xml:"component>modules>module"`
	}
	if err := xml.Unmarshal(data, &modules); err != nil {
		return "", fmt.Errorf("reading GoLand modules.xml: %w", err)
	}
	if len(modules.Entries) == 1 && modules.Entries[0].File != "" {
		return strings.TrimSuffix(filepath.Base(modules.Entries[0].File), ".iml"), nil
	}
	return filepath.Base(project), nil
}

// ideFile describes an editor configuration to create or safely upgrade.
type ideFile struct {
	// name is the configuration filename relative to the editor directory.
	name string
	// content holds the complete configuration text to write.
	content string
	// Only an exact match with an unmodified generated file may be upgraded.
	previous string
}

// GoLand's before-launch tasks call go run directly, so no global tools are needed.
func initializeGoLand() error {
	files, err := planIDE()
	if err != nil {
		return err
	}
	if err := installIDE(files); err != nil {
		return err
	}
	fmt.Println("GoLand: GBL (Run/Debug) and GBL Test in", goLandDir)
	return nil
}

// planIDE checks all conflicts before creating files. GoLand or the developer
// may have customized a configuration since init last ran.
func planIDE() ([]ideFile, error) {
	project, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	module, err := moduleName(project)
	if err != nil {
		return nil, err
	}
	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(module)); err != nil {
		return nil, err
	}
	dir := cachePath(project)
	// Each GoLand configuration uses a fixed manifest. Give Run and Test
	// separate paths and request one active launch per configuration. Only
	// upgrade exact copies generated before the split.
	config := func(file, name, kind, factory, suffix, action string) ideFile {
		render := func(dir, command string) string {
			return fmt.Sprintf(runConfig, name, kind, factory, escaped.String(), dir, command)
		}
		return ideFile{
			name:     file,
			content:  strings.Replace(render(dir+suffix, action), "<configuration ", `<configuration singleton="true" `, 1),
			previous: render(dir, cli.Prepare),
		}
	}
	files := []ideFile{
		config("GBL.run.xml", "GBL", "GoApplicationRunConfiguration", "Go Application", "", cli.Prepare),
		config("GBL_Test.run.xml", "GBL Test", "GoTestRunConfiguration", "Go Test", "/"+testOverlayDir, cli.PrepareTest),
	}
	return planIDEFiles(goLandDir, files)
}

// A conflicting file is never overwritten. VS Code can put its settings
// in a standalone workspace when the project already has a configuration.
var errIDEConflict = errors.New("existing IDE configuration")

// planIDEFiles selects missing or safely upgradeable configurations after checking every conflict.
func planIDEFiles(dir string, files []ideFile) ([]ideFile, error) {
	info, err := os.Lstat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && !info.IsDir() {
		return nil, fmt.Errorf("expected %s to be a project directory", dir)
	}
	var missing []ideFile
	upgrade := false
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			file.previous = ""
			missing = append(missing, file)
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			current := strings.ReplaceAll(string(data), "\r\n", "\n")
			if current == file.content {
				continue
			}
			if file.previous != "" && current == file.previous {
				file.previous = string(data)
				missing = append(missing, file)
				upgrade = true
				continue
			}
		}
		return nil, fmt.Errorf("refusing to overwrite %w %s", errIDEConflict, path)
	}
	// Scope ignore rules to new configuration files. Never alter an existing
	// .gitignore or hide configurations that predate this initialization.
	if !upgrade && len(missing) == len(files) {
		if _, err := os.Lstat(filepath.Join(dir, ignoreFile)); errors.Is(err, os.ErrNotExist) {
			var ignore strings.Builder
			ignore.WriteString("/" + ignoreFile + "\n")
			for _, file := range files {
				ignore.WriteString("/")
				ignore.WriteString(file.name)
				ignore.WriteString("\n")
			}
			missing = append([]ideFile{{name: ignoreFile, content: ignore.String()}}, missing...)
		} else if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// installIDE writes the planned GoLand configurations to the project's run directory.
func installIDE(files []ideFile) error {
	return writeIDEFiles(goLandDir, files)
}

// writeIDEFiles creates planned configurations or replaces only unchanged prior generated versions.
func writeIDEFiles(dir string, files []ideFile) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		if file.previous != "" {
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("%w changed during setup: %s", errIDEConflict, path)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != file.previous {
				return fmt.Errorf("%w changed during setup: %s", errIDEConflict, path)
			}
			if err := overlay.ReplaceFile(path, []byte(file.content)); err != nil {
				return err
			}
			continue
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		_, err = f.WriteString(file.content)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// prepareIDE is the before-launch task. It only refreshes build inputs and
// never installs tools or modifies user settings.
func prepareIDE(src []byte, test bool) error {
	subdivide := ""
	if test {
		subdivide = testOverlayDir
	}
	_, err := refreshOverlay(src, subdivide, test)
	return err
}

// refreshOverlay publishes build inputs in the project's selected per-user overlay cache.
func refreshOverlay(src []byte, subdivide string, test bool) (string, error) {
	project, err := os.Getwd()
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, cachePath(project), subdivide)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return overlay.Write(dir, src, test)
}

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build !windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// configureShell appends a guarded PATH entry. Use $HOME at shell startup
// instead of embedding a user-controlled directory in executable shell text.
func configureShell(home, shell string) error {
	entry := `case ":$PATH:" in
  *":$HOME/` + launcherBinDir + `:"*) ;;
  *) export PATH="$PATH:$HOME/` + launcherBinDir + `" ;;
esac`
	var profiles []string
	switch shell {
	case "bash":
		// Login Bash reads the first available file. Never create a new
		// .bash_profile that would hide an existing .profile.
		login := filepath.Join(home, ".profile")
		for _, name := range []string{".bash_profile", ".bash_login"} {
			path := filepath.Join(home, name)
			if _, err := os.Lstat(path); err == nil {
				login = path
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		profiles = []string{filepath.Join(home, ".bashrc"), login}
	case "zsh":
		dir := os.Getenv("ZDOTDIR")
		if dir == "" {
			dir = home
		}
		profiles = []string{filepath.Join(dir, ".zshrc")}
	case "fish":
		dir := os.Getenv("XDG_CONFIG_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".config")
		}
		profiles = []string{filepath.Join(dir, "fish", "conf.d", "gbl.fish")}
		entry = `contains -- "$HOME/` + launcherBinDir + `" $PATH; or set -gx PATH $PATH "$HOME/` + launcherBinDir + `"`
	case "sh", "dash", "ksh", ".":
		profiles = []string{filepath.Join(home, ".profile")}
	default:
		return fmt.Errorf("automatic PATH setup is unavailable for shell %q", shell)
	}

	for _, path := range profiles {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("invalid shell profile path %q", path)
		}
		if err := appendProfile(path, entry); err != nil {
			return err
		}
	}
	return nil
}

// appendProfile adds a missing launcher entry without replacing existing shell profile content.
func appendProfile(path, entry string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to edit non-regular shell profile %s", path)
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(src, []byte(entry)) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "\n# GBL command launcher\n%s\n", entry)
	return errors.Join(err, f.Close())
}

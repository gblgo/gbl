// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const activeProfile = "profiles.active"

type inputs struct {
	local   section
	env     []string
	flags   map[string]string
	entries map[string]definition
}

func load(files fs.FS, env, args []string, entries map[string]definition) (*inputs, error) {
	base, err := readFile(files, "application.yaml")
	if err != nil {
		return nil, err
	}
	flags := make(map[string]string)
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if key, ok := strings.CutPrefix(arg, "--gbl."); ok {
			path, value, found := strings.Cut(key, "=")
			if !found || !validPath(path) {
				return nil, fmt.Errorf("boot: expected --gbl.<path>=<value> for %q", path)
			}
			flags[path] = value
		}
	}
	var profiles struct{ Active string }
	if err := decode("profiles", base["profiles"], &profiles); err != nil {
		return nil, err
	}
	profile := profiles.Active
	for _, item := range env {
		if key, value, ok := strings.Cut(item, "="); ok && (key == "GBL_PROFILES_ACTIVE" || key == "GBL_PROFILES__ACTIVE") {
			profile = value
		}
	}
	if value, ok := flags[activeProfile]; ok {
		profile = value
	}
	if profile != "" {
		if !validProfile(profile) {
			return nil, fmt.Errorf("boot: invalid gbl.profiles.active %q", profile)
		}
		name := "application-" + profile + ".yaml"
		overlay, err := readFile(files, name)
		if err != nil {
			return nil, err
		}
		if overlay["profiles"] != nil {
			return nil, fmt.Errorf("boot: %s cannot select gbl.profiles.active", name)
		}
		base.merge(overlay)
	}
	return &inputs{base, env, flags, entries}, nil
}

// Rebuild from the unchanged local files each time. A deleted remote key
// falls back to the local value instead of leaking from a previous version.
func (s section) clone() section {
	out := maps.Clone(s)
	for k, v := range out {
		if child, ok := v.(section); ok {
			out[k] = child.clone()
		}
	}
	return out
}

func (in *inputs) resolve(remote section) (section, error) {
	base := in.local.clone()
	base.merge(remote)
	if err := base.apply(environment(base, in.entries, in.env)); err != nil {
		return nil, err
	}
	if err := base.apply(in.flags); err != nil {
		return nil, err
	}
	var profiles struct{ Active string }
	if err := decode("profiles", base["profiles"], &profiles); err != nil {
		return nil, err
	}
	return base, nil
}

func validProfile(profile string) bool {
	for _, r := range profile {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func envKey(path string) string {
	path = strings.ReplaceAll(path, ".", "_")
	return "GBL_" + strings.ToUpper(strings.ReplaceAll(path, "-", "_"))
}

// Match the longest known section first. For example, SERVER_READ_TIMEOUT
// means server.read-timeout. Double underscores explicitly separate levels.
func environment(base section, entries map[string]definition, env []string) map[string]string {
	sections := map[string]string{}
	add := func(path string) {
		for path != "" {
			sections[envKey(path)] = path
			end := strings.LastIndexByte(path, '.')
			if end < 0 {
				break
			}
			path = path[:end]
		}
	}
	for _, path := range []string{"application", "profiles", "server", "shutdown"} {
		add(path)
	}
	for _, path := range slices.Sorted(maps.Keys(entries)) {
		add(path)
	}
	var collect func(section, string)
	collect = func(m section, prefix string) {
		for _, key := range slices.Sorted(maps.Keys(m)) {
			if child, ok := m[key].(section); ok {
				add(prefix + key)
				collect(child, prefix+key+".")
			}
		}
	}
	collect(base, "")

	overrides := make(map[string]string)
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if !ok || !strings.HasPrefix(key, "GBL_") {
			continue
		}
		var path string
		if strings.Contains(key, "__") {
			explicit := strings.ReplaceAll(strings.ToLower(key[4:]), "__", ".")
			path = strings.ReplaceAll(explicit, "_", "-")
		} else if parent, ok := strings.CutSuffix(key, "_ENABLED"); ok && sections[parent] == "" {
			// Even without a registered adapter, keep its switch visible.
			path = strings.ReplaceAll(strings.ToLower(key[4:]), "_", ".")
		} else {
			for i := strings.LastIndexByte(key, '_'); i > 3; i = strings.LastIndexByte(key[:i], '_') {
				if parent, ok := sections[key[:i]]; ok {
					path = parent + "." + strings.ReplaceAll(strings.ToLower(key[i+1:]), "_", "-")
					break
				}
			}
		}
		if validPath(path) {
			overrides[path] = value
		}
	}
	return overrides
}

func (s section) apply(overrides map[string]string) error {
	for _, path := range slices.Sorted(maps.Keys(overrides)) {
		parent := s
		parts := strings.Split(path, ".")
		for _, key := range parts[:len(parts)-1] {
			if _, ok := parent[key]; !ok {
				parent[key] = section{}
			}
			next, ok := parent[key].(section)
			if !ok {
				return fmt.Errorf("boot: gbl.%s conflicts with a scalar value", path)
			}
			parent = next
		}
		value := overrides[path]
		node := &yaml.Node{Kind: yaml.ScalarNode, Value: value}
		if node.ShortTag() == "!!null" {
			node.Tag = "!!str"
		}
		parent[parts[len(parts)-1]] = node
	}
	return nil
}

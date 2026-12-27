// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
	"go.yaml.in/yaml/v3"
)

// Config gives an adapter read access to the merged startup configuration.
type Config struct {
	root section
	name string
}

// Bind decodes into a pointer using YAML field tags. An empty path selects
// this component's options, excluding enabled. Other paths are relative to
// gbl, e.g. "application.name". Absent fields retain the caller's defaults.
func (c Config) Bind(path string, dst any) error {
	if v := reflect.ValueOf(dst); v.Kind() != reflect.Pointer || v.IsNil() {
		return fmt.Errorf("boot: %s requires a non-nil binding destination pointer", c.name)
	}
	if path == "" {
		group, ok := c.root.lookup(c.name).(section)
		if !ok {
			return fmt.Errorf("boot: missing component configuration for %q", c.name)
		}
		options := maps.Clone(group)
		delete(options, "enabled")
		return decode(c.name, options, dst)
	}
	return decode(path, c.root.lookup(path), dst)
}

// Keep leaf nodes intact until binding. This preserves the spelling of a
// numeric-looking string and lets the destination type drive conversion.
type section map[string]any

func (s section) lookup(path string) any {
	var v any = s
	for key := range strings.SplitSeq(path, ".") {
		parent, _ := v.(section)
		v = parent[key]
	}
	return v
}

func (s section) merge(overlay section) {
	for key, value := range overlay {
		current, ok := s[key].(section)
		children, nested := value.(section)
		if ok && nested {
			current.merge(children)
		} else {
			s[key] = value
		}
	}
}

func readFile(files fs.FS, name string) (cfg section, err error) {
	file, err := files.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return section{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			cfg = nil
			err = errors.Join(err, fmt.Errorf("boot: close %s: %w", name, closeErr))
		}
	}()
	return parse(file, name)
}

func parse(file io.Reader, name string) (section, error) {
	decoder := yaml.NewDecoder(file)
	var doc map[string]yaml.Node
	if err := decoder.Decode(&doc); err == io.EOF {
		return section{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("boot: %s: %w", name, err)
	}
	if err := decoder.Decode(new(yaml.Node)); err != io.EOF {
		return nil, fmt.Errorf("boot: %s must contain one YAML document", name)
	}
	root, ok := doc["gbl"]
	if !ok {
		return section{}, nil
	}
	return mapping(root, name+": gbl")
}

func mapping(node yaml.Node, path string) (section, error) {
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("boot: %s must be a mapping", path)
	}
	out := make(section, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Value == "" || strings.Contains(key.Value, ".") {
			return nil, fmt.Errorf("boot: %s: invalid key on line %d", path, key.Line)
		}
		if _, ok := out[key.Value]; ok {
			return nil, fmt.Errorf("boot: %s.%s is duplicated", path, key.Value)
		}
		switch value.Kind {
		case yaml.MappingNode:
			child, err := mapping(*value, path+"."+key.Value)
			if err != nil {
				return nil, err
			}
			out[key.Value] = child
		case yaml.ScalarNode, yaml.SequenceNode:
			out[key.Value] = value
		default:
			return nil, fmt.Errorf("boot: %s.%s: unsupported YAML alias", path, key.Value)
		}
	}
	return out, nil
}

func decode(path string, value, dst any) error {
	if value == nil {
		return nil
	}
	data, err := yaml.Marshal(value)
	if err != nil {
		return fmt.Errorf("boot: gbl.%s: %w", path, err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(dst); err != nil {
		// Type errors can include a literal from a password or token field.
		if mismatch, ok := errors.AsType[*yaml.TypeError](err); ok {
			for _, detail := range mismatch.Errors {
				if strings.Contains(detail, "cannot unmarshal") {
					return fmt.Errorf("boot: gbl.%s contains a value incompatible with %T", path, dst)
				}
			}
		}
		return fmt.Errorf("boot: gbl.%s: %w", path, err)
	}
	return nil
}

func (s section) settings() (*lifecycle.Settings, error) {
	var settings lifecycle.Settings
	fields := map[string]any{
		"server.port":                &settings.Port,
		"server.cert-file":           &settings.CertFile,
		"server.key-file":            &settings.KeyFile,
		"server.read-timeout":        &settings.ReadTimeout,
		"server.read-header-timeout": &settings.ReadHeaderTimeout,
		"server.write-timeout":       &settings.WriteTimeout,
		"server.idle-timeout":        &settings.IdleTimeout,
		"shutdown.timeout":           &settings.ShutdownTimeout,
	}
	for _, group := range []string{"server", "shutdown"} {
		if s[group] == nil {
			continue
		}
		values, ok := s[group].(section)
		if !ok {
			return nil, fmt.Errorf("boot: gbl.%s must be a mapping", group)
		}
		for _, key := range slices.Sorted(maps.Keys(values)) {
			path := group + "." + key
			node, ok := values[key].(*yaml.Node)
			if !ok || node.Kind != yaml.ScalarNode || node.ShortTag() == "!!null" {
				return nil, fmt.Errorf("boot: gbl.%s requires a scalar value", path)
			}
			switch dst := fields[path].(type) {
			case **string:
				*dst = new(node.Value)
			case **time.Duration:
				value, err := time.ParseDuration(node.Value)
				if err != nil {
					return nil, fmt.Errorf("boot: gbl.%s requires a duration", path)
				}
				*dst = &value
			default:
				return nil, fmt.Errorf("boot: unknown key gbl.%s", path)
			}
		}
	}
	return &settings, nil
}

// An adapter owns its nested options (e.g. tls.enabled). Outside a registered
// component an enabled switch can also reveal a missing adapter import.
func (s section) switches(entries map[string]definition) (map[string]bool, error) {
	enabled := make(map[string]bool)
	var walk func(section, string, bool) error
	walk = func(m section, name string, inside bool) error {
		if name == "business" {
			inside = true
		}
		_, registered := entries[name]
		if value, exists := m["enabled"]; exists && (registered || !inside) {
			node, ok := value.(*yaml.Node)
			if !ok || node.Kind != yaml.ScalarNode || name == "" {
				return fmt.Errorf("boot: invalid component switch at gbl.%s", name)
			}
			switch strings.ToLower(node.Value) {
			case "true":
				enabled[name] = true
			case "false":
				enabled[name] = false
			default:
				return fmt.Errorf("boot: gbl.%s.enabled must be true or false", name)
			}
			inside = true
		}
		if name != "" {
			name += "."
		}
		for _, key := range slices.Sorted(maps.Keys(m)) {
			if child, ok := m[key].(section); ok {
				if err := walk(child, name+key, inside || registered); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return enabled, walk(s, "", false)
}

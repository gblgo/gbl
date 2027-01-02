// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

// Config is the engine runtime configuration. Applications
// construct their own Config and pass it to SetConfig, which replaces the whole
// snapshot rather than overlaying selected fields. The kernel reads no
// configuration file: file-based configuration (YAML, environment, profiles,
// config centers) belongs to an integration layer that resolves its sources.
// Explicit SetConfig takes precedence over integration-provided server settings.
//
// useTLS is derived, not set directly: CertFile and KeyFile must both be set
// or both be empty.
type Config struct {
	// listen port as 1-5 ASCII digits in 0..65535, without a leading colon
	// (0 asks the operating system for a free port)
	Port string
	// TLS certificate file path
	CertFile string
	// TLS private key file path
	KeyFile string
	// maximum request read duration, including the body; zero disables this timeout
	ReadTimeout time.Duration
	// maximum header read duration; zero inherits ReadTimeout
	ReadHeaderTimeout time.Duration
	// server response write timeout; SSE renews it per frame and uses its own default when zero
	WriteTimeout time.Duration
	// maximum wait for the next keep-alive request; zero inherits ReadTimeout
	IdleTimeout time.Duration
	// StandardJSONBinding opts into encoding/json field matching on input,
	// including case-insensitive matches. The default uses exact GBL keys.
	// Path precedence and multi-argument body envelopes are unchanged.
	StandardJSONBinding bool
	// derived: true when both CertFile and KeyFile are set
	useTLS bool
}

// defaultConfig returns port 9801 with GBL's default timeouts, not net/http's zero-value defaults.
func defaultConfig() *Config {
	return &Config{
		Port:              "9801",
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
		useTLS:            false,
	}
}

// SetConfig replaces the default engine runtime configuration in code. It may
// be called only once; the single-use slot is claimed before validation, so an
// invalid first call still prevents a later replacement. Passing nil, leaving
// Port empty or not 1-5 ASCII digits representing 0..65535, setting
// a negative timeout, or providing only one of CertFile and KeyFile aborts
// startup. Port 0 asks the operating system for a free port. Zero ReadTimeout and WriteTimeout disable their respective server timeouts.
// Zero ReadHeaderTimeout and IdleTimeout inherit ReadTimeout; SSE applies its own per-frame write deadline.
//
// The engine keeps a private copy, so later edits to the configuration argument
// cannot change the running server. useTLS is derived from the copied certificate and
// key paths. Like every assembling API, SetConfig panics once Run is claimed.
func SetConfig(cfg *Config) { defaultEngine.setConfig(cfg) }

// setConfig claims the single configuration slot, validates a full replacement,
// and publishes a private copy on this engine.
func (e *engine) setConfig(cfg *Config) {
	unlock := e.assertAssembling("SetConfig")
	if !e.configSet.CompareAndSwap(false, true) {
		e.rejectConfigStartup(unlock, "gbl: SetConfig may only be called once")
		return
	}
	if cfg == nil {
		e.rejectConfigStartup(unlock, "gbl: SetConfig requires a non-nil Config")
		return
	}
	if reason := e.applyConfig(*cfg); reason != "" {
		e.rejectConfigStartup(unlock, reason)
		return
	}
	unlock()
}

// applyConfig is shared by SetConfig (under assemblyMu) and the startup
// owner after assembly freezes. Only publish a validated private copy.
func (e *engine) applyConfig(next Config) string {
	if next.Port == empty {
		return "gbl: SetConfig requires a non-empty Port"
	}
	if !validListenPort(next.Port) {
		return "gbl: SetConfig Port must be a decimal number between 0 and 65535"
	}
	if next.ReadTimeout < 0 {
		return "gbl: SetConfig ReadTimeout must not be negative"
	}
	if next.ReadHeaderTimeout < 0 {
		return "gbl: SetConfig ReadHeaderTimeout must not be negative"
	}
	if next.WriteTimeout < 0 {
		return "gbl: SetConfig WriteTimeout must not be negative"
	}
	if next.IdleTimeout < 0 {
		return "gbl: SetConfig IdleTimeout must not be negative"
	}
	if (next.CertFile == empty) != (next.KeyFile == empty) {
		return "gbl: CertFile and KeyFile must both be set or both be empty"
	}
	next.useTLS = next.CertFile != empty && next.KeyFile != empty
	e.cfg = &next
	return ""
}

// prepareConfig leaves an explicit SetConfig snapshot intact. A zero timeout
// supplied in code must not inherit a nonzero value from a config file.
func (e *engine) prepareConfig(s *lifecycle.Settings) {
	if s == nil || e.configSet.Load() {
		return
	}
	cfg := *e.cfg
	if s.Port != nil {
		cfg.Port = *s.Port
	}
	if s.CertFile != nil {
		cfg.CertFile = *s.CertFile
	}
	if s.KeyFile != nil {
		cfg.KeyFile = *s.KeyFile
	}
	if s.ReadTimeout != nil {
		cfg.ReadTimeout = *s.ReadTimeout
	}
	if s.ReadHeaderTimeout != nil {
		cfg.ReadHeaderTimeout = *s.ReadHeaderTimeout
	}
	if s.WriteTimeout != nil {
		cfg.WriteTimeout = *s.WriteTimeout
	}
	if s.IdleTimeout != nil {
		cfg.IdleTimeout = *s.IdleTimeout
	}
	if reason := e.applyConfig(cfg); reason != "" {
		e.failStartup(reason)
	}
}

// rejectConfigStartup releases the assembling lock before failing, so a custom
// Logger or a panicking hook cannot deadlock by re-entering an assembling API
// while the lock is held.
func (e *engine) rejectConfigStartup(unlock func(), reason string) {
	unlock()
	e.failStartup(reason)
}

// validListenPort reports whether port is a decimal number in 0..65535. Port 0
// asks the operating system for a free port. Service names are rejected so a
// typo fails at assembly time instead of surfacing later as a platform-specific
// listen error when Run starts.
func validListenPort(port string) bool {
	if port == empty || len(port) > 5 {
		return false
	}
	value := 0
	for i := range len(port) {
		digit := port[i]
		if digit < '0' || digit > '9' {
			return false
		}
		value = value*10 + int(digit-'0')
	}
	return value <= 65535
}

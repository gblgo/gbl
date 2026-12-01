// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import "time"

// Config is the engine runtime configuration, set entirely in code. Applications
// construct their own Config and pass it to SetConfig, which replaces the whole
// snapshot rather than overlaying selected fields. The kernel reads no
// configuration file: file-based configuration (YAML, environment, profiles,
// config centers) belongs to an integration layer that resolves its sources and
// calls SetConfig like any other caller.
//
// useTLS is derived, not set directly: CertFile and KeyFile must both be set
// or both be empty.
type Config struct {
	// listen port, without the leading colon
	Port string
	// TLS certificate file path
	CertFile string
	// TLS private key file path
	KeyFile string
	// max duration to read an entire request
	ReadTimeout time.Duration
	// max duration to read request headers
	ReadHeaderTimeout time.Duration
	// max duration to write an entire response
	WriteTimeout time.Duration
	// max idle wait before a keep-alive connection closes
	IdleTimeout time.Duration
	// derived: true when both CertFile and KeyFile are set
	useTLS bool
}

// defaultConfig returns the baseline every engine starts from: port 9801 with
// the standard server timeouts.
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
// Port empty, setting a negative timeout, or providing only one of CertFile and
// KeyFile aborts startup. Zero timeouts are valid and disable the corresponding
// server deadline.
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
		unlock()
		e.failStartup("gbl.SetConfig may only be called once")
		return
	}
	if cfg == nil {
		unlock()
		e.failStartup("gbl: SetConfig requires a non-nil Config")
		return
	}
	next := *cfg
	if next.Port == empty {
		unlock()
		e.failStartup("gbl: SetConfig requires a non-empty Port")
		return
	}
	if next.ReadTimeout < 0 {
		unlock()
		e.failStartup("gbl: SetConfig ReadTimeout must not be negative")
		return
	}
	if next.ReadHeaderTimeout < 0 {
		unlock()
		e.failStartup("gbl: SetConfig ReadHeaderTimeout must not be negative")
		return
	}
	if next.WriteTimeout < 0 {
		unlock()
		e.failStartup("gbl: SetConfig WriteTimeout must not be negative")
		return
	}
	if next.IdleTimeout < 0 {
		unlock()
		e.failStartup("gbl: SetConfig IdleTimeout must not be negative")
		return
	}
	if (next.CertFile == empty) != (next.KeyFile == empty) {
		unlock()
		e.failStartup("gbl: CertFile and KeyFile must both be set or both be empty")
		return
	}
	next.useTLS = next.CertFile != empty && next.KeyFile != empty
	e.cfg = &next
	unlock()
}

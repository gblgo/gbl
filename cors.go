// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Constants used only by this file: the CORS response headers the spec names
// literally, and the fixed preflight rejection reasons.
const (
	// the only value credentials headers understand
	headerTrue = "true"
	// request header naming the cross-origin caller
	headerOrigin = "Origin"
	// preflight: method the real call will use
	accessControlRequestMethod = "Access-Control-Request-Method"
	// response: origin the browser may read from
	accessControlAllowOrigin = "Access-Control-Allow-Origin"
	// response: cookies and auth may accompany the call
	accessControlAllowCredentials = "Access-Control-Allow-Credentials"
	// response: extra headers the client may read
	accessControlExposeHeaders = "Access-Control-Expose-Headers"
	// preflight: headers the real call will send
	accessControlRequestHeaders = "Access-Control-Request-Headers"
	// response: methods permitted cross-origin
	accessControlAllowMethods = "Access-Control-Allow-Methods"
	// response: headers accepted cross-origin
	accessControlAllowHeaders = "Access-Control-Allow-Headers"
	// response: preflight cache lifetime, in seconds
	accessControlMaxAge = "Access-Control-Max-Age"
	// rejection reason: origin outside AllowedOrigins
	corsOriginNotAllowed = "CORS origin not allowed"
	// rejection reason: method outside AllowedMethods
	corsMethodNotAllowed = "CORS method not allowed"
	// rejection reason: header outside AllowedHeaders
	corsHeaderNotAllowed = "CORS header not allowed"
	// lists larger than this size use precomputed maps for lookup
	corsLinearScanLimit = 4
	// maximum accepted Access-Control-Request-Headers tokens per preflight
	corsMaxPreflightHeaders = 128
)

// CorsConfig describes the cross-origin policy applied by the CORS layer.
// All fields are exported: build one with a struct literal and install it
// with SetCorsConfig (nil disables CORS).
type CorsConfig struct {
	// origins accepted via Access-Control-Allow-Origin, or an unrestricted wildcard
	AllowedOrigins []string
	// methods permitted for cross-origin requests
	AllowedMethods []string
	// request headers accepted in a preflight
	AllowedHeaders []string
	// response headers readable by the cross-origin client
	ExposedHeaders []string
	// whether cookies/auth may accompany cross-origin calls
	AllowCredentials bool
	// how long a client may cache the preflight result
	MaxAge time.Duration
}

// validate enforces the CORS security policy at wiring time. The CORS
// specification forbids Access-Control-Allow-Credentials: true together with
// a wildcard Access-Control-Allow-Origin value: browsers reject such a response
// instead of making it readable. Wildcard Access-Control-Allow-Methods and
// Access-Control-Allow-Headers values carry the same restriction, and a
// credentialed preflight matcher cannot honor either one, so both would reject
// every preflight that names a real method or header. All three combinations are
// therefore a startup error rather than a runtime condition or a silently
// downgraded policy. Without credentials a wildcard stays valid and is honored
// by the matcher itself.
func (cc *CorsConfig) validate() error {
	// A negative MaxAge has no representable CORS meaning. Reject it as a
	// configuration error during startup rather than omitting the header and
	// implying that caching is enabled.
	if cc.MaxAge < 0 {
		return errors.New("gbl: CORS MaxAge must not be negative")
	}
	if cc.AllowCredentials {
		for _, origin := range cc.AllowedOrigins {
			if strings.EqualFold(strings.TrimSpace(origin), asterisk) {
				return errors.New("gbl: invalid CORS config: AllowCredentials cannot be " +
					"true while AllowedOrigins contains \"*\"; list the explicit origins " +
					"allowed to send credentials instead")
			}
		}
		for _, method := range cc.AllowedMethods {
			if strings.EqualFold(strings.TrimSpace(method), asterisk) {
				return errors.New("gbl: invalid CORS config: AllowCredentials cannot be " +
					"true while AllowedMethods contains \"*\"; list the explicit methods " +
					"allowed to be called with credentials instead")
			}
		}
		for _, header := range cc.AllowedHeaders {
			if strings.EqualFold(strings.TrimSpace(header), asterisk) {
				return errors.New("gbl: invalid CORS config: AllowCredentials cannot be " +
					"true while AllowedHeaders contains \"*\"; list the explicit headers " +
					"allowed to be sent with credentials instead")
			}
		}
	}
	for i, origin := range cc.AllowedOrigins {
		if !validCORSOrigin(origin) {
			return fmt.Errorf("gbl: invalid CORS config: AllowedOrigins[%d] is not a valid origin", i)
		}
	}
	if err := validateCORSTokenList("AllowedMethods", cc.AllowedMethods); err != nil {
		return err
	}
	if err := validateCORSTokenList("AllowedHeaders", cc.AllowedHeaders); err != nil {
		return err
	}
	return validateCORSTokenList("ExposedHeaders", cc.ExposedHeaders)
}

// validCORSOrigin rejects empty values and characters that cannot occur in an
// Origin field without imposing URL parsing or changing exact-match semantics.
func validCORSOrigin(origin string) bool {
	if origin == empty {
		return false
	}
	for i := range len(origin) {
		if origin[i] <= ' ' || origin[i] == 0x7f || origin[i] == ',' {
			return false
		}
	}
	return true
}

// validateCORSTokenList applies the HTTP token grammar shared by methods and
// header field names. The wildcard remains valid for header lists.
func validateCORSTokenList(field string, values []string) error {
	for i, value := range values {
		if !validHTTPToken(value) {
			return fmt.Errorf("gbl: invalid CORS config: %s[%d] is not a valid HTTP token", field, i)
		}
	}
	return nil
}

// validHTTPToken reports whether value contains only RFC 9110 token characters.
func validHTTPToken(value string) bool {
	if value == empty {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

// SetCorsConfig installs the CORS configuration on the default engine; Run
// then wraps the handler chain with it. A nil configuration disables CORS.
// It may be called only once; a second call panics. The engine keeps a private
// deep copy, so later edits to the caller struct can neither race the serving
// goroutines nor switch policy mid-flight. A configuration rejected by this
// security policy (see validate) aborts startup here, before Run. Like every
// assembling API it panics once Run is claimed: the handler chain is no longer
// editable.
//
// CORS is engine-level, not middleware: buildHandler installs it as the
// outermost wrapper around the routing engine so it can answer preflight
// requests before routing and enforce policy headers at the response commit
// boundary. There is therefore exactly one CORS policy per engine (process-wide
// for the default engine), and it cannot be scoped to a route group or stacked.
// It is intentionally not a HandlerFunc: group middleware runs only after
// routing, too late for preflight, and a per-group policy would break the single
// outermost policy boundary. Compression, by contrast, is configured once
// through SetCompress and also applies engine-wide.
// Write response headers with Header.Set/Add/Del; direct map keys must use
// http.CanonicalHeaderKey casing for policy enforcement.
func SetCorsConfig(cc *CorsConfig) {
	defaultEngine.useCors(cc)
}

// useCors installs the CORS configuration on this engine.
func (e *engine) useCors(cc *CorsConfig) {
	unlock := e.assertAssembling("SetCorsConfig")
	if !e.corsSet.CompareAndSwap(false, true) {
		unlock()
		e.failStartup("gbl: SetCorsConfig may only be called once")
		return
	}
	if cc != nil {
		owned := *cc
		owned.AllowedOrigins = slices.Clone(cc.AllowedOrigins)
		for i := range owned.AllowedOrigins {
			owned.AllowedOrigins[i] = strings.TrimSpace(owned.AllowedOrigins[i])
		}
		owned.AllowedMethods = slices.Clone(cc.AllowedMethods)
		for i := range owned.AllowedMethods {
			owned.AllowedMethods[i] = strings.ToUpper(strings.TrimSpace(owned.AllowedMethods[i]))
		}
		owned.AllowedHeaders = slices.Clone(cc.AllowedHeaders)
		for i := range owned.AllowedHeaders {
			owned.AllowedHeaders[i] = strings.TrimSpace(owned.AllowedHeaders[i])
		}
		owned.ExposedHeaders = slices.Clone(cc.ExposedHeaders)
		for i := range owned.ExposedHeaders {
			owned.ExposedHeaders[i] = strings.TrimSpace(owned.ExposedHeaders[i])
		}
		if err := owned.validate(); err != nil {
			unlock()
			e.failStartup(err)
			return
		}
		cc = &owned
	}
	e.cors = cc
	unlock()
	// The warning runs a custom Logger method, so it must stay outside the
	// assembly lock: a Logger that re-enters an assembling API would deadlock.
	if cc != nil {
		warnExposedWildcardWithCredentials(e.logger, cc)
	}
}

// warnExposedWildcardWithCredentials reports a policy that starts and serves
// normally but has no effect on credentialed requests. Browsers do not expand a
// wildcard Access-Control-Expose-Headers value when the request credentials mode
// is set to the literal value "include", so a client that sends cookies reads
// only response headers included in the browser's default CORS-safe set.
// Configuration alone does not reveal whether a client sends credentials, so this
// warns instead of failing startup.
func warnExposedWildcardWithCredentials(logger Logger, cc *CorsConfig) {
	if !cc.AllowCredentials {
		return
	}
	if slices.Contains(cc.ExposedHeaders, asterisk) {
		logger.Warn("gbl: CORS ExposedHeaders contains \"*\" while AllowCredentials is " +
			"true; browsers do not expand that wildcard for a request that sends " +
			"credentials, so such a client reads only response headers included in the " +
			"browser's default CORS-safe set; list the explicit response headers to expose instead")
	}
}

// isPreflightRequest reports whether r is a CORS preflight request.
func isPreflightRequest(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get(accessControlRequestMethod) != empty
}

// corsHandler is the http.Handler inserted outside the engine when a CorsConfig
// is present; it decides CORS headers and preflight handling, then delegates the
// actual request to the wrapped engine.
type corsHandler struct {
	// engine receives requests that are not answered as preflights
	engine *engine
	// config is the immutable-installed policy
	config *CorsConfig
	// allowMethods is the preflight Access-Control-Allow-Methods value
	allowMethods string
	// allowHeaders is the preflight Access-Control-Allow-Headers value
	allowHeaders string
	// exposeHeaders is the Access-Control-Expose-Headers value
	exposeHeaders string
	// maxAge is the preflight cache lifetime in seconds
	maxAge string
	// wildcard records whether any allowed origin is unrestricted
	wildcard bool
	// methodsWildcard records whether every method is permitted; credentials forbid it
	methodsWildcard bool
	// headersWildcard records whether every request header is permitted; credentials forbid it
	headersWildcard bool
	// expose records whether response headers should be exposed
	expose bool
	// originVary holds immutable cache dimensions for actual responses.
	originVary []string
	// preflightVary holds immutable cache dimensions for preflight responses.
	preflightVary []string
	// allowedOriginsMap holds lowercased origins for large lists
	allowedOriginsMap map[string]struct{}
	// allowedMethodsMap holds lowercased methods for large lists
	allowedMethodsMap map[string]struct{}
	// allowedHeadersMap holds lowercased headers for large lists
	allowedHeadersMap map[string]struct{}
}

// corsResponseWriter restores policy-owned headers at the commit boundary,
// after application middleware had a chance to replace the header map. Each
// request borrows one from corsResponseWriterPool and returns it after every
// serving path; release clears all request-owned references and policy state.
type corsResponseWriter struct {
	// ResponseWriter is the wrapped response destination.
	http.ResponseWriter
	// varyFields contains the policy-owned cache dimensions for this request.
	varyFields []string
	// allowOrigin is the computed origin value for this response.
	allowOrigin string
	// exposeHeaders is the computed response-header exposure list.
	exposeHeaders string
	// allowCredentials records whether credentials may be exposed to the origin.
	allowCredentials bool
	// policySet records whether an allowed-origin policy must be written.
	policySet bool
	// clearPolicy requires removal of application-supplied CORS policy headers.
	clearPolicy bool
	// ensured prevents repeated policy work at later commit boundaries.
	ensured bool
}

// corsResponseWriterPool recycles per-request CORS writer wrappers.
var corsResponseWriterPool = sync.Pool{
	New: func() any { return new(corsResponseWriter) },
}

// acquireCorsResponseWriter obtains a cleared CORS wrapper around w.
func acquireCorsResponseWriter(w http.ResponseWriter) *corsResponseWriter {
	writer := corsResponseWriterPool.Get().(*corsResponseWriter)
	writer.ResponseWriter = w
	return writer
}

// reset releases every request and policy reference held by the wrapper.
func (w *corsResponseWriter) reset() {
	*w = corsResponseWriter{}
}

// releaseCorsResponseWriter resets and returns a CORS wrapper to its pool.
func releaseCorsResponseWriter(w *corsResponseWriter) {
	w.reset()
	corsResponseWriterPool.Put(w)
}

// clearCorsPolicyHeaders removes every application-supplied CORS policy field.
func clearCorsPolicyHeaders(header http.Header) {
	for _, field := range [...]string{
		accessControlAllowOrigin,
		accessControlAllowCredentials,
		accessControlExposeHeaders,
		accessControlAllowMethods,
		accessControlAllowHeaders,
		accessControlMaxAge,
	} {
		header.Del(field)
	}
}

// ensurePolicy applies the computed policy once at the response commit boundary.
func (w *corsResponseWriter) ensurePolicy() {
	if w.ensured {
		return
	}
	for _, field := range w.varyFields {
		ensureVaryHeader(w.Header(), field)
	}
	if w.clearPolicy {
		clearCorsPolicyHeaders(w.Header())
	}
	if w.policySet {
		header := w.Header()
		// A single unchanged canonical value needs no rewrite; duplicates and wrong values do.
		setCorsPolicyHeader(header, accessControlAllowOrigin, w.allowOrigin)
		if w.allowCredentials {
			setCorsPolicyHeader(header, accessControlAllowCredentials, headerTrue)
		} else {
			header.Del(accessControlAllowCredentials)
		}
		if w.exposeHeaders != empty {
			setCorsPolicyHeader(header, accessControlExposeHeaders, w.exposeHeaders)
		} else {
			header.Del(accessControlExposeHeaders)
		}
	}
	w.ensured = true
}

// setCorsPolicyHeader writes value unless the canonical key already holds it once.
func setCorsPolicyHeader(header http.Header, key, value string) {
	if current := header[key]; len(current) == 1 && current[0] == value {
		return
	}
	header.Set(key, value)
}

// WriteHeader applies policy before final and switching-protocol responses.
func (w *corsResponseWriter) WriteHeader(code int) {
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		w.ensurePolicy()
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write applies policy before forwarding a response body write.
func (w *corsResponseWriter) Write(data []byte) (int, error) {
	w.ensurePolicy()
	return w.ResponseWriter.Write(data)
}

// WriteString applies policy before forwarding a string response write.
func (w *corsResponseWriter) WriteString(data string) (int, error) {
	w.ensurePolicy()
	return io.WriteString(w.ResponseWriter, data)
}

// supportsFlush delegates streaming capability discovery to the wrapped writer.
func (w *corsResponseWriter) supportsFlush() bool {
	return supportsFlush(w.ResponseWriter)
}

// FlushError applies policy before flushing the wrapped writer.
func (w *corsResponseWriter) FlushError() error {
	w.ensurePolicy()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap exposes the wrapped writer to http.ResponseController.
func (w *corsResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// newCorsHandler wires the CORS layer over e, precomputing the header values and
// allow-list maps that stay constant for the lifetime of the configuration.
func newCorsHandler(e *engine, cc *CorsConfig) *corsHandler {
	var maxAge string
	if cc.MaxAge > 0 {
		// Round up to whole seconds. Truncating a positive sub-second value would
		// write zero and silently disable browser preflight caching, contrary to the
		// configuration intent. Whole-second values keep the same output.
		maxAge = strconv.FormatInt(int64(math.Ceil(cc.MaxAge.Seconds())), 10)
	}
	var wildcard bool
	var originsMap map[string]struct{}
	if len(cc.AllowedOrigins) > corsLinearScanLimit {
		originsMap = make(map[string]struct{}, len(cc.AllowedOrigins))
	}
	for _, origin := range cc.AllowedOrigins {
		lower := strings.ToLower(origin)
		if originsMap != nil {
			originsMap[lower] = struct{}{}
		}
		if lower == asterisk {
			wildcard = true
		}
	}
	var methodsMap map[string]struct{}
	if len(cc.AllowedMethods) > corsLinearScanLimit {
		methodsMap = make(map[string]struct{}, len(cc.AllowedMethods))
		for _, method := range cc.AllowedMethods {
			methodsMap[strings.ToLower(method)] = struct{}{}
		}
	}
	var headersMap map[string]struct{}
	if len(cc.AllowedHeaders) > corsLinearScanLimit {
		headersMap = make(map[string]struct{}, len(cc.AllowedHeaders))
		for _, header := range cc.AllowedHeaders {
			headersMap[strings.ToLower(header)] = struct{}{}
		}
	}
	// Even wildcard policies omit CORS permission when Origin is absent.
	originVary := []string{headerOrigin}
	preflightVary := []string{headerOrigin, accessControlRequestMethod, accessControlRequestHeaders}
	return &corsHandler{
		engine:            e,
		config:            cc,
		allowMethods:      strings.Join(cc.AllowedMethods, headerComma),
		allowHeaders:      strings.Join(cc.AllowedHeaders, headerComma),
		exposeHeaders:     strings.Join(cc.ExposedHeaders, headerComma),
		maxAge:            maxAge,
		wildcard:          wildcard,
		methodsWildcard:   !cc.AllowCredentials && slices.Contains(cc.AllowedMethods, asterisk),
		headersWildcard:   !cc.AllowCredentials && slices.Contains(cc.AllowedHeaders, asterisk),
		expose:            len(cc.ExposedHeaders) > 0,
		originVary:        originVary,
		preflightVary:     preflightVary,
		allowedOriginsMap: originsMap,
		allowedMethodsMap: methodsMap,
		allowedHeadersMap: headersMap,
	}
}

// containsFold reports whether target matches a small allow-list value,
// case-insensitively, without allocating a lowercased lookup key.
func containsFold(values []string, target string) bool {
	for _, allowed := range values {
		if strings.EqualFold(allowed, target) {
			return true
		}
	}
	return false
}

// containsInMap reports whether target matches a large precomputed allow-list
// map. Already-normalized keys need no copy; short ASCII keys are lowered in a
// small stack buffer, while longer or non-ASCII keys use Unicode-aware lowering.
func containsInMap(m map[string]struct{}, target string) bool {
	if _, ok := m[target]; ok {
		return true
	}

	var lowered [64]byte
	if len(target) > len(lowered) {
		_, ok := m[strings.ToLower(target)]
		return ok
	}
	for i := range len(target) {
		c := target[i]
		if c >= 0x80 {
			_, ok := m[strings.ToLower(target)]
			return ok
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		lowered[i] = c
	}
	_, ok := m[string(lowered[:len(target)])]
	return ok
}

// matchOrigin resolves the Access-Control-Allow-Origin value for an origin and
// reports whether it is permitted. A wildcard yields the same literal value; an
// allow-listed origin is echoed back verbatim. Credentials never coexist with a
// wildcard origin, because validate rejects that combination at startup.
func (ch *corsHandler) matchOrigin(origin string) (string, bool) {
	if ch.wildcard {
		return asterisk, true
	}
	var allowed bool
	if len(ch.config.AllowedOrigins) <= corsLinearScanLimit {
		allowed = containsFold(ch.config.AllowedOrigins, origin)
	} else {
		allowed = containsInMap(ch.allowedOriginsMap, origin)
	}
	if allowed {
		return origin, true
	}
	return empty, false
}

// allowsMethod applies the same configured method policy to preflight and simple
// requests. A credential-free wildcard permits every method; credentials forbid
// that combination at startup, so the matcher never has to narrow it.
func (ch *corsHandler) allowsMethod(method string) bool {
	if ch.methodsWildcard {
		return true
	}
	if len(ch.config.AllowedMethods) <= corsLinearScanLimit {
		return containsFold(ch.config.AllowedMethods, method)
	}
	return containsInMap(ch.allowedMethodsMap, method)
}

// handlePreflight answers a CORS preflight request. ServeHTTP has already added
// the request-method and request-header Vary fields before any rejection branch.
func (ch *corsHandler) handlePreflight(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	requestMethod := r.Header.Get(accessControlRequestMethod)

	if !ch.allowsMethod(requestMethod) {
		http.Error(w, corsMethodNotAllowed, http.StatusForbidden)
		return
	}

	requestHeaders := r.Header.Values(accessControlRequestHeaders)
	count := 0
	for _, line := range requestHeaders {
		for h := range strings.SplitSeq(line, comma) {
			count++
			if count > corsMaxPreflightHeaders {
				http.Error(w, corsHeaderNotAllowed, http.StatusForbidden)
				return
			}
			h = strings.TrimSpace(h)
			if h == empty {
				continue
			}
			if ch.headersWildcard && !strings.EqualFold(h, "Authorization") && validHTTPToken(h) {
				continue
			}
			var headerAllowed bool
			if len(ch.config.AllowedHeaders) <= corsLinearScanLimit {
				headerAllowed = containsFold(ch.config.AllowedHeaders, h)
			} else {
				headerAllowed = containsInMap(ch.allowedHeadersMap, h)
			}
			if !headerAllowed {
				http.Error(w, corsHeaderNotAllowed, http.StatusForbidden)
				return
			}
		}
	}

	header.Set(accessControlAllowMethods, ch.allowMethods)
	// An empty allow-list stays absent: an empty field would still claim a header policy.
	if ch.allowHeaders != empty {
		header.Set(accessControlAllowHeaders, ch.allowHeaders)
	}
	if ch.maxAge != empty {
		header.Set(accessControlMaxAge, ch.maxAge)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ServeHTTP handles CORS preflights directly; actual requests still reach the engine, and denied responses must clear policy headers.
func (ch *corsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get(headerOrigin))
	header := w.Header()
	varyFields := ch.originVary

	// Mark every preflight response before any origin, method or header check
	// can reject it, so caches never reuse a denial for different inputs.
	preflight := isPreflightRequest(r)
	if preflight {
		varyFields = ch.preflightVary
	}
	// Both vary sets are non-empty, so every request borrows a policy writer that
	// restores or clears the policy headers at the commit boundary.
	for _, field := range varyFields {
		ensureVaryHeader(header, field)
	}
	corsWriter := acquireCorsResponseWriter(w)
	corsWriter.varyFields = varyFields
	defer releaseCorsResponseWriter(corsWriter)
	w = corsWriter

	// Without Origin there is no CORS permission request to evaluate.
	if origin == empty {
		ch.engine.serveHTTP(w, r)
		return
	}

	// Match Origin
	allowOrigin, allowed := ch.matchOrigin(origin)

	// Not allowed origin
	if !allowed {
		corsWriter.clearPolicy = true
		if preflight {
			http.Error(w, corsOriginNotAllowed, http.StatusForbidden)
			return
		}
		ch.engine.serveHTTP(w, r)
		return
	}

	// Simple cross-origin requests do not preflight, so enforce methods here too.
	if !preflight && !ch.allowsMethod(r.Method) {
		corsWriter.clearPolicy = true
		ch.engine.serveHTTP(w, r)
		return
	}

	// Set general cross-origin response headers
	header.Set(accessControlAllowOrigin, allowOrigin)

	if ch.config.AllowCredentials {
		header.Set(accessControlAllowCredentials, headerTrue)
	}

	if ch.expose {
		header.Set(accessControlExposeHeaders, ch.exposeHeaders)
	}

	corsWriter.policySet = true
	corsWriter.allowOrigin = allowOrigin
	corsWriter.allowCredentials = ch.config.AllowCredentials
	corsWriter.exposeHeaders = ch.exposeHeaders

	// Handle preflight request
	if preflight {
		ch.handlePreflight(w, r)
		return
	}

	ch.engine.serveHTTP(w, r)
}

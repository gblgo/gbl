// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Compression levels for SetCompress. These mirror the constants
// of compress/gzip but are re-exported so callers do not need to import that
// package directly.
const (
	// NoCompression store-only: framing bytes, no deflate work
	NoCompression = gzip.NoCompression
	// BestSpeed level 1: favors compression speed over compression ratio
	BestSpeed = gzip.BestSpeed
	// BestCompression level 9: slowest, best ratio
	BestCompression = gzip.BestCompression
	// DefaultCompression the balanced default of gzip (level 6)
	DefaultCompression = gzip.DefaultCompression
	// HuffmanOnly entropy coding only: slight reduction, near-zero cost
	HuffmanOnly = gzip.HuffmanOnly
)

// minCompressSize is the threshold below which compression is skipped. Small
// responses gain little from compression and the CPU cost is not worth it. The
// related constants name the wire headers and encoding tokens used to negotiate
// compression with clients.
const (
	// smallest body worth deflating, in bytes
	minCompressSize = 1024
	// request header listing encodings the client supports
	acceptEncoding = "Accept-Encoding"
	// response header declaring the encoding applied
	contentEncoding = "Content-Encoding"
	// the one encoding token this middleware speaks
	encodingGzip = "gzip"
	// legacy spelling of gzip some old clients still send
	encodingXGzip = "x-gzip"
	// unencoded representation used when compression is optional
	encodingIdentity = "identity"
)

// SetCompress installs gzip compression as ordinary middleware on the default
// engine's global route chain, not an outer wrapper like CORS. It is a single
// engine-wide policy, with no group-scoped API or stacking. A second policy would
// only repeat the same negotiation and response rewrite, so SetCompress may be
// called once and before Run. Requests bypassing the chain bypass compression
// and its Vary header.
//
// When identity is acceptable, compression uses these eligibility checks:
//
//  1. Accept-Encoding allows gzip/x-gzip or a positive wildcard fallback;
//     an explicit zero or malformed gzip/x-gzip weight refuses compression
//  2. The response Content-Type is compressible (text, JSON, XML, etc.)
//  3. The response body is at least minCompressSize bytes
//  4. The response is not a 206 Partial Content representation
//
// Compression happens after the handler has produced its result. When identity
// is acceptable, it replaces the body only when the compressed data is smaller
// and sets Content-Encoding: gzip. If identity is refused, an acceptable gzip
// representation bypasses size, MIME and benefit checks; otherwise an empty 406
// replaces the automatic response. Already encoded, committed, hijacked, streaming,
// partial and body-forbidden responses remain under their existing ownership.
// A successful gzip replacement removes length, digest and range metadata tied
// to the plaintext bytes (preserving existing Content-Range for 416) and weakens
// a strong Etag. NoCompression explicitly requests store-only gzip and keeps that
// behavior. Every response passing through also gains Vary: Accept-Encoding:
// whether a cached representation fits depends on the client encoding, so
// caches must key on it.
//
// Usage:
//
//	gbl.SetCompress(gbl.DefaultCompression)
//
// SetCompress panics on a level outside the range from HuffmanOnly to
// BestCompression, on a second call, and once Run is claimed.
func SetCompress(level int) {
	defaultEngine.setCompress(level)
}

// setCompress is the instance-level counterpart of SetCompress and follows the
// same single-use rule as the other engine-wide setters.
func (e *engine) setCompress(level int) {
	unlock := e.assertAssembling("SetCompress")
	if !e.compressSet.CompareAndSwap(false, true) {
		unlock()
		e.failStartup("gbl: SetCompress may only be called once")
		return
	}
	if level < gzip.HuffmanOnly || level > gzip.BestCompression {
		unlock()
		e.failStartup("gbl: compression level must be between HuffmanOnly and BestCompression")
		return
	}
	e.middlewares = append(e.middlewares, compress(level))
	unlock()
}

// compress stays unexported to preserve SetCompress's single engine-wide policy.
func compress(level int) HandlerFunc {
	// gzip.Writers are heavy (a deflate window each), so one middleware
	// instance recycles its own across requests; Reset rebinds a writer to
	// the current response buffer.
	writerPool := sync.Pool{
		New: func() any {
			gw, _ := gzip.NewWriterLevel(io.Discard, level)
			return gw
		},
	}

	return func(c *Context) {
		rw := c.writer.(*pooledResponseWriter)
		rw.varyAcceptEncoding = true
		ensureVaryAcceptEncoding(rw.Header())

		c.Next()

		values := c.request.Header[acceptEncoding]
		small := len(c.bytes) < minCompressSize
		// Plain gzip and absent headers cannot exclude identity, so small bodies need no further checks.
		if small && (len(values) == 0 || len(values) == 1 && values[0] == encodingGzip) {
			return
		}

		// Only replace an automatic response whose bytes and connection are still owned here.
		status := rw.status()
		if c.chainStopped() || !c.handled || c.skipWriteback || rw.written() || rw.flushed() ||
			rw.hijacked() || status == http.StatusPartialContent || !bodyAllowedForStatus(status) {
			return
		}

		// Small responses avoid token and MIME parsing unless identity might be excluded.
		if small && !mayExcludeIdentity(values) {
			return
		}

		// Small responses parse only identity; large responses decide both encodings in one pass.
		var acceptance gzipAcceptance
		for _, value := range values {
			acceptance.scan(value, small)
		}
		identityAllowed := acceptance.identityAllowed()
		if small && identityAllowed {
			return
		}

		// Any existing encoding, including one on a repeated field line, belongs to the handler.
		header := rw.Header()
		for _, value := range header[contentEncoding] {
			if value != empty {
				return
			}
		}
		if small {
			// Gzip weights matter for small responses only after identity has been refused.
			for _, value := range values {
				acceptance.add(value)
			}
		}
		gzipAllowed := acceptance.result()
		if identityAllowed {
			// Optional compression retains the size, negotiated gzip and MIME policies.
			if !gzipAllowed || !isCompressible(header.Get(contentType)) {
				return
			}
		} else if !gzipAllowed {
			rejectUnacceptableResponse(c)
			return
		}

		// Compress the response body into a pooled buffer
		buf := responseBufferPool.Get().(*bytes.Buffer)
		buf.Reset()
		gw := writerPool.Get().(*gzip.Writer)
		gw.Reset(buf)

		writeErr, closeErr := writeGzipAndClose(gw, c.bytes)
		// Drop the output reference before pooling so the writer cannot pin a
		// response buffer that the response pool has already released or dropped.
		gw.Reset(io.Discard)
		writerPool.Put(gw)
		if writeErr != nil || closeErr != nil {
			releaseResponseBuffer(buf)
			if !identityAllowed {
				rejectUnacceptableResponse(c)
			}
			return
		}

		compressed := buf.Bytes()
		if identityAllowed && level != NoCompression && len(compressed) >= len(c.bytes) {
			releaseResponseBuffer(buf)
			return
		}

		// The compressed buffer takes over the pooled slot, so Context recycle
		// releases it once the response is written; the staged body is done.
		if c.responseBuf != nil {
			releaseResponseBuffer(c.responseBuf)
		}
		c.bytes = buf.Bytes()
		c.responseBuf = buf
		prepareCompressedResponseHeaders(header, status)
	}
}

// rejectUnacceptableResponse stages an empty 406 without default response headers or body.
func rejectUnacceptableResponse(c *Context) {
	if c.responseBuf != nil {
		releaseResponseBuffer(c.responseBuf)
		c.responseBuf = nil
	}
	c.bytes = nil
	c.skipWriteback = true
	header := c.writer.Header()
	resetRepresentationHeaders(header)
	header.Del(contentType)
	header.Del("Content-Disposition")
	header.Del("Content-Language")
	header.Del("Content-Location")
	header.Del("Last-Modified")
	header.Del("Accept-Ranges")
	header.Del("Trailer")
	for key := range header {
		if strings.HasPrefix(key, http.TrailerPrefix) {
			delete(header, key)
		}
	}
	c.writer.replaceStatus(http.StatusNotAcceptable)
}

// mayExcludeIdentity detects whether a field can contain identity or a wildcard without parsing it.
func mayExcludeIdentity(values []string) bool {
	for _, value := range values {
		// Every case-insensitive identity token ends in y; gzip and deflate do not contain it.
		if strings.IndexByte(value, '*') >= 0 || strings.IndexByte(value, 'y') >= 0 ||
			strings.IndexByte(value, 'Y') >= 0 {
			return true
		}
	}
	return false
}

// prepareCompressedResponseHeaders advertises gzip and invalidates metadata
// bound to the replaced plaintext bytes. Strong ETags must become weak because
// their validator no longer identifies the representation sent on the wire.
func prepareCompressedResponseHeaders(header http.Header, status int) {
	contentRange := header.Get("Content-Range")
	clearBodyMetadata(header)
	if status == http.StatusRequestedRangeNotSatisfiable && contentRange != empty {
		header.Set("Content-Range", contentRange)
	}
	header.Set(contentEncoding, encodingGzip)
	if etag := header.Get("Etag"); strings.HasPrefix(etag, `"`) {
		header.Set("Etag", "W/"+etag)
	}
}

// writeGzipAndClose always closes gw, even when Write fails, and returns both
// errors independently so callers preserve the original failure semantics.
func writeGzipAndClose(gw io.WriteCloser, data []byte) (error, error) {
	_, writeErr := gw.Write(data)
	closeErr := gw.Close()
	return writeErr, closeErr
}

// ensureVaryHeader adds a cache-key field once, recognizing combined and repeated values.
func ensureVaryHeader(header http.Header, token string) {
	for _, value := range header[vary] {
		if value == token {
			return
		}
		for existing := range strings.SplitSeq(value, comma) {
			if strings.EqualFold(strings.TrimSpace(existing), token) {
				return
			}
		}
	}
	header[vary] = append(header[vary], token)
}

// ensureVaryAcceptEncoding adds the gzip cache-key field.
func ensureVaryAcceptEncoding(header http.Header) {
	ensureVaryHeader(header, acceptEncoding)
}

// gzipAcceptance accumulates encoding decisions across repeated header lines.
type gzipAcceptance struct {
	// explicit records whether a gzip or x-gzip entry was present.
	explicit bool
	// allowed records an explicit gzip entry with a valid positive weight.
	allowed bool
	// refused records an explicit gzip entry with a zero or malformed weight.
	refused bool
	// wildcard records a wildcard entry with a valid positive weight.
	wildcard bool
	// wildcardRefused records a wildcard entry with a zero or malformed weight.
	wildcardRefused bool
	// identityExplicit records an identity entry overriding the wildcard default.
	identityExplicit bool
	// identityRefused records an identity entry with a zero or malformed weight.
	identityRefused bool
}

// add scans both encodings in one Accept-Encoding field line.
func (a *gzipAcceptance) add(header string) {
	a.scan(header, false)
}

// scan can defer gzip quality parsing when only the small-response identity policy matters.
func (a *gzipAcceptance) scan(header string, identityOnly bool) {
	for part := range strings.SplitSeq(header, comma) {
		token, params, _ := strings.Cut(part, ";")
		token = strings.TrimSpace(token)
		gzip := !identityOnly && (strings.EqualFold(token, encodingGzip) ||
			strings.EqualFold(token, encodingXGzip))
		identity := strings.EqualFold(token, encodingIdentity)
		if !gzip && !identity && token != asterisk {
			continue
		}
		allowed := true
		if params != empty {
			weight, valid := parseEncodingQuality(params)
			allowed = valid && weight > 0
		}
		switch {
		case gzip:
			a.explicit = true
			if allowed {
				a.allowed = true
			} else {
				a.refused = true
			}
		case identity:
			a.identityExplicit = true
			if !allowed {
				a.identityRefused = true
			}
		default:
			if allowed {
				a.wildcard = true
			} else {
				a.wildcardRefused = true
			}
		}
	}
}

// result applies explicit gzip entries before the wildcard. Any explicit
// refusal or malformed weight conservatively disables gzip.
func (a *gzipAcceptance) result() bool {
	if a.explicit {
		return a.allowed && !a.refused
	}
	return a.wildcard && !a.wildcardRefused
}

// identityAllowed preserves the implicit identity default unless an applicable entry refuses it.
func (a *gzipAcceptance) identityAllowed() bool {
	if a.identityExplicit {
		return !a.identityRefused
	}
	return !a.wildcardRefused
}

// acceptsGzipValues scans repeated header lines without joining them.
func acceptsGzipValues(values []string) bool {
	var acceptance gzipAcceptance
	for _, value := range values {
		acceptance.add(value)
	}
	return acceptance.result()
}

// parseEncodingQuality validates the RFC quality value grammar without accepting NaN,
// infinity, negative values, values above one, or more than three decimals.
func parseEncodingQuality(params string) (float64, bool) {
	seen := false
	weight := 1.0
	for param := range strings.SplitSeq(params, ";") {
		key, value, ok := strings.Cut(param, "=")
		if !ok {
			if strings.EqualFold(strings.TrimSpace(param), "q") {
				return 0, false
			}
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		if seen {
			return 0, false
		}
		seen = true
		value = strings.TrimSpace(value)
		if !validEncodingQValue(value) {
			return 0, false
		}
		// The grammar is already validated, so compute the bounded decimal directly.
		if value == "0" {
			weight = 0
		} else if value[0] == '0' {
			parsed := 0.0
			scale := 1.0
			for i := 2; i < len(value); i++ {
				parsed = parsed*10 + float64(value[i]-'0')
				scale *= 10
			}
			weight = parsed / scale
		} else {
			weight = 1
		}
	}
	return weight, true
}

// validEncodingQValue accepts only zero or one with at most three fractional digits.
func validEncodingQValue(value string) bool {
	if value == empty || (value[0] != '0' && value[0] != '1') {
		return false
	}
	if len(value) == 1 {
		return true
	}
	if value[1] != '.' {
		return false
	}
	digits := value[2:]
	if len(digits) > 3 {
		return false
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
		if value[0] == '1' && digits[i] != '0' {
			return false
		}
	}
	return true
}

// isCompressible reports whether the given Content-Type benefits from
// compression. Text-based formats (JSON, HTML, XML, plain text, CSS, JS) are
// compressible; binary formats (images, video, audio, already-compressed files)
// are not.
func isCompressible(contentType string) bool {
	if contentType == empty {
		return false
	}

	// Extract the MIME type without parameters; for example, application/json;
	// charset=utf-8 becomes application/json.
	mimeType, _, _ := strings.Cut(contentType, ";")
	mime := strings.ToLower(strings.TrimSpace(mimeType))

	// Compressible MIME types
	switch mime {
	case applicationJson,
		"application/xml",
		"text/html",
		"text/plain",
		"text/xml",
		"text/css",
		"text/javascript",
		"application/javascript",
		"application/x-javascript",
		"application/xhtml+xml",
		"application/rss+xml",
		"application/atom+xml",
		"application/svg+xml",
		"image/svg+xml":
		return true
	}

	// Compress any text/* type not explicitly listed
	if strings.HasPrefix(mime, "text/") {
		return true
	}

	// Do not compress binary types (images, video, audio, PDF, etc.)
	return false
}

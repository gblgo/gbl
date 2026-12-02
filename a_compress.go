// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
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
)

// SetCompress installs gzip compression for the default engine. Compression is
// a single engine-wide policy: it is not middleware, cannot be scoped to a
// route group, and cannot be stacked. A second policy would only repeat the
// same negotiation and response rewrite, so SetCompress may be called once and
// before Run.
//
// Compression applies to the response body when beneficial. It checks:
//
//  1. The client sent Accept-Encoding: gzip (a q=0 refusal is honored)
//  2. The response Content-Type is compressible (text, JSON, XML, etc.)
//  3. The response body is at least minCompressSize bytes
//  4. The response is not a 206 Partial Content representation
//
// Compression happens after the handler has produced its result. It replaces
// the body only when the compressed data is smaller and sets Content-Encoding:
// gzip. A successful replacement also removes length, digest and range metadata
// tied to the plaintext bytes and weakens a strong Etag. NoCompression
// explicitly requests store-only gzip and keeps that behavior. Every response
// passing through also gains Vary: Accept-Encoding, whether compressed or not:
// whether a cached representation fits depends on the client encoding, so
// caches must key on it.
//
// Usage:
//
//	gbl.SetCompress(gbl.DefaultCompression)
//
// SetCompress panics on a level outside HuffmanOnly..BestCompression, on a
// second call, and once Run is claimed.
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
	e.middlewares = append(e.middlewares, compress(level, e.gzipWriteAndClose))
	unlock()
}

// compress builds the compression middleware installed by SetCompress. It
// stays unexported so compression cannot be injected with Use or GroupUse:
// making it a normal middleware argument would permit stacking and per-group
// policies that the engine-wide contract excludes. writeAndClose is the
// engine-owned gzip fault-injection seam captured when the middleware is built.
func compress(level int, writeAndClose func(io.WriteCloser, []byte) (error, error)) HandlerFunc {
	// Validate the level once here rather than per request, and let the pool
	// below create writers at the same known-valid level. These bounds match
	// gzip.NewWriterLevel, so the pool constructor can ignore its error.
	if level < gzip.HuffmanOnly || level > gzip.BestCompression {
		return func(c *Context) { c.Next() }
	}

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
		// Mark direct writes too, then restore the marker after middleware or the
		// handler has had a chance to replace the Vary field.
		ensureVaryAcceptEncoding(c.writer.Header())

		c.Next()

		ensureVaryAcceptEncoding(c.writer.Header())

		// Only compress if the handler produced a result and nothing wrote yet
		if c.chainStopped() || !c.handled || c.writer.written() || c.writer.flushed() ||
			c.writer.status() == http.StatusPartialContent || !bodyAllowedForStatus(c.writer.status()) {
			return
		}

		// Small responses cannot benefit from compression, so skip header and MIME
		// parsing entirely for the common case.
		if len(c.bytes) < minCompressSize {
			return
		}

		// Read repeated field lines directly because negotiation never mutates them.
		if !acceptsGzipValues(c.request.Header.Values(acceptEncoding)) {
			return
		}

		// The handler may have replaced the provisional Content-Type, so the
		// response header rather than Context.contentType decides eligibility.
		if !isCompressible(c.writer.Header().Get(contentType)) {
			return
		}

		// A stacked Compress must not repeat deflate work after an inner attempt,
		// whether that attempt succeeded, failed or produced a larger body.
		if c.writer.Header().Get(contentEncoding) != empty || c.compressTried {
			return
		}
		c.compressTried = true

		// Compress the response body into a pooled buffer
		buf := responseBufferPool.Get().(*bytes.Buffer)
		buf.Reset()
		gw := writerPool.Get().(*gzip.Writer)
		gw.Reset(buf)

		writeErr, closeErr := writeAndClose(gw, c.bytes)
		// Drop the output reference before pooling so the writer cannot pin a
		// response buffer that the response pool has already released or dropped.
		gw.Reset(io.Discard)
		writerPool.Put(gw)
		if writeErr != nil || closeErr != nil {
			releaseResponseBuffer(buf)
			return
		}

		compressed := buf.Bytes()
		if level != NoCompression && len(compressed) >= len(c.bytes) {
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
		prepareCompressedResponseHeaders(c.writer.Header(), c.writer.status())
	}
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

// ensureVaryHeader adds one cache-key field once, preserving other Vary tokens
// and recognizing combined or repeated field lines.
func ensureVaryHeader(header http.Header, token string) {
	for _, value := range header.Values(vary) {
		for existing := range strings.SplitSeq(value, comma) {
			if strings.EqualFold(strings.TrimSpace(existing), token) {
				return
			}
		}
	}
	header.Add(vary, token)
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
}

// add scans one Accept-Encoding field line.
func (a *gzipAcceptance) add(header string) {
	for part := range strings.SplitSeq(header, comma) {
		token, params, _ := strings.Cut(part, ";")
		weight, valid := parseEncodingQuality(params)
		allowed := valid && weight > 0
		switch strings.ToLower(strings.TrimSpace(token)) {
		case encodingGzip, encodingXGzip:
			a.explicit = true
			if allowed {
				a.allowed = true
			} else {
				a.refused = true
			}
		case asterisk:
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

// acceptsGzip reports whether one Accept-Encoding header permits gzip.
func acceptsGzip(header string) bool {
	var acceptance gzipAcceptance
	acceptance.add(header)
	return acceptance.result()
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
		parsed, _ := strconv.ParseFloat(value, 64)
		weight = parsed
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

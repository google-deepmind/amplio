// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		// BestSpeed gives ~65-75% compression on JSON/HTML/JS with minimal CPU.
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer // nil when not encoding (e.g. HEAD or client didn't accept gzip)
	wroteHeader bool
	bypass      bool
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	h := g.Header()
	compressible := code >= http.StatusOK &&
		code != http.StatusNoContent &&
		code != http.StatusPartialContent &&
		code != http.StatusNotModified &&
		h.Get("Content-Encoding") == "" &&
		isCompressibleContentType(h.Get("Content-Type"))
	if compressible {
		// Vary belongs on every compressible response — including uncompressed
		// ones for clients that didn't ask for gzip — so caches keep variants
		// separate.
		addVaryAcceptEncoding(h)
	}
	if !compressible || g.gz == nil {
		g.bypass = true
		g.ResponseWriter.WriteHeader(code)
		return
	}
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	h.Set("Content-Encoding", "gzip")
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		h := g.Header()
		if h.Get("Content-Type") == "" {
			// Sniff the uncompressed payload before wrapping so net/http
			// doesn't detect application/x-gzip.
			h.Set("Content-Type", http.DetectContentType(p))
		}
		g.WriteHeader(http.StatusOK)
	}
	if g.bypass {
		return g.ResponseWriter.Write(p)
	}
	return g.gz.Write(p)
}

// Flush flushes buffered compressed bytes through gzip.Writer before flushing
// the underlying ResponseWriter, so streaming handlers using
// http.NewResponseController(w).Flush() or w.(http.Flusher) never stall behind
// buffered gzip state.
func (g *gzipResponseWriter) Flush() {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if !g.bypass && g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the raw ResponseWriter only when compression is bypassed,
// preventing http.ResponseController from bypassing an active gzip.Writer.
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	if g.bypass || g.gz == nil {
		return g.ResponseWriter
	}
	return nil
}

// isCompressibleContentType allowlists text and structured formats that benefit
// from gzip while leaving SSE and binary formats uncompressed even on routes
// not explicitly listed in skipGzipRoute.
func isCompressibleContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mt, _, _ := strings.Cut(strings.ToLower(ct), ";")
	mt = strings.TrimSpace(mt)
	if mt == "text/event-stream" {
		return false
	}
	if strings.HasPrefix(mt, "text/") ||
		strings.HasSuffix(mt, "+json") ||
		strings.HasSuffix(mt, "+xml") {
		return true
	}
	switch mt {
	case "application/json",
		"application/javascript",
		"application/x-javascript",
		"application/xml",
		"image/svg+xml":
		return true
	}
	return false
}

// acceptsGzip checks Accept-Encoding per RFC 9110: case-insensitive coding names
// across all header lines, honoring explicit q=0 rejections.
func acceptsGzip(h http.Header) bool {
	for _, line := range h.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			parts := strings.Split(item, ";")
			coding := strings.ToLower(strings.TrimSpace(parts[0]))
			if coding != "gzip" && coding != "x-gzip" {
				continue
			}
			q := 1.0
			valid := true
			for _, param := range parts[1:] {
				k, v, ok := strings.Cut(param, "=")
				if !ok {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(k), "q") {
					parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
					if err != nil || parsed < 0 || parsed > 1 {
						valid = false
						break
					}
					q = parsed
				}
			}
			if !valid {
				continue
			}
			return q > 0
		}
	}
	return false
}

func addVaryAcceptEncoding(h http.Header) {
	for _, line := range h.Values("Vary") {
		for tok := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func skipGzipRoute(r *http.Request) bool {
	if r.Header.Get("Range") != "" || r.Header.Get("Upgrade") != "" {
		return true
	}
	// Never wrap SSE streams (flushing + per-write deadlines need raw writer)
	// or raw binary / Range-served artifact & blob endpoints.
	if strings.HasSuffix(r.URL.Path, "/stream") ||
		strings.HasSuffix(r.URL.Path, "/voice/speak") ||
		strings.Contains(r.URL.Path, "/blobs/") ||
		strings.HasSuffix(r.URL.Path, "/artifacts/raw") ||
		strings.Contains(r.URL.Path, "/artifacts/file/") ||
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return true
	}
	return false
}

// withGzip transparently gzip-compresses allowlisted text/JSON/asset responses
// when the client negotiates gzip, sets Vary: Accept-Encoding on compressible
// responses regardless of negotiation, and bypasses SSE and raw binary routes.
func withGzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skipGzipRoute(r) {
			next.ServeHTTP(w, r)
			return
		}
		var gz *gzip.Writer
		if r.Method != http.MethodHead && acceptsGzip(r.Header) {
			gz = gzipWriterPool.Get().(*gzip.Writer)
			gz.Reset(w)
		}
		grw := &gzipResponseWriter{ResponseWriter: w, gz: gz, bypass: gz == nil}
		defer func() {
			if gz != nil {
				if grw.wroteHeader && !grw.bypass {
					_ = gz.Close()
				}
				gz.Reset(io.Discard)
				gzipWriterPool.Put(gz)
			}
		}()
		next.ServeHTTP(grw, r)
	})
}

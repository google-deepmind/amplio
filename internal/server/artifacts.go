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
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"amplio/internal/config"
)

// artifactEntry is one item in a run's artifact directory listing.
type artifactEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
	MTime string `json:"mtime"` // RFC3339
}

// artifactListing is the JSON for a directory under a run's artifact dir.
type artifactListing struct {
	Root    string          `json:"root"` // absolute artifact dir (for "copy path")
	Path    string          `json:"path"` // subpath relative to the root ("" = root)
	Entries []artifactEntry `json:"entries"`
}

// artifactFile is one file in a recursive (flat) artifact listing: its full
// subpath relative to the artifact root, plus size/mtime.
// artifactAllListing is the recursive file listing (handleArtifactsAll). Both
// the populated and the missing-dir answers use it, so the shape cannot drift.
type artifactAllListing struct {
	Root  string         `json:"root"`  // absolute artifact dir
	Files []artifactFile `json:"files"` // every file, sorted by path; [] (never null) when none
}

type artifactFile struct {
	Path  string `json:"path"` // subpath relative to root, forward-slashed
	Size  int64  `json:"size"`
	MTime string `json:"mtime"` // RFC3339
}

// maxArtifactWalk caps the recursive listing so a pathological artifact tree
// can't produce an unbounded response (the client uses it for filename search).
const maxArtifactWalk = 20000

// handleArtifacts lists a directory under a run's artifact dir
// (<data-dir>/artifacts/<run-id>). The subpath comes from ?path= and is opened
// through os.Root, which confines access to the artifact dir (rejecting ".."
// and symlink escapes).
func (s *Server) handleArtifacts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRunID(id) {
		writeErr(w, http.StatusBadRequest, "invalid run id")
		return
	}
	sub := cleanArtifactSub(r.URL.Query().Get("path"))

	base := config.ArtifactDir(id)
	root, err := os.OpenRoot(base)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSON(w, http.StatusOK, artifactListing{Path: sub, Entries: []artifactEntry{}})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open artifact dir: "+err.Error())
		return
	}
	defer root.Close() //nolint:errcheck

	name := sub
	if name == "" {
		name = "."
	}
	f, err := root.Open(name)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	defer f.Close() //nolint:errcheck
	fi, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !fi.IsDir() {
		writeErr(w, http.StatusBadRequest, "not a directory (use the raw endpoint for files)")
		return
	}
	des, err := f.ReadDir(-1)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	entries := make([]artifactEntry, 0, len(des))
	for _, de := range des {
		info, err := de.Info()
		if err != nil {
			continue // skip unstattable entries (broken symlink, perms)
		}
		entries = append(entries, artifactEntry{
			Name:  de.Name(),
			IsDir: de.IsDir(),
			Size:  info.Size(),
			MTime: info.ModTime().UTC().Format(time.RFC3339),
		})
	}
	// Directories first, then files; each name-sorted.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return entries[i].Name < entries[j].Name
	})
	writeJSON(w, http.StatusOK, artifactListing{Root: base, Path: sub, Entries: entries})
}

// handleArtifactsAll returns a flat, recursive listing of every FILE under a
// run's artifact dir (subpaths relative to the root). It backs the browser's
// filename fuzzy-search; directories are omitted. Confined to the artifact dir
// via os.Root, and capped at maxArtifactWalk entries.
func (s *Server) handleArtifactsAll(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRunID(id) {
		writeErr(w, http.StatusBadRequest, "invalid run id")
		return
	}
	base := config.ArtifactDir(id)
	root, err := os.OpenRoot(base)
	if errors.Is(err, fs.ErrNotExist) {
		// No artifact dir yet (nothing written): an empty listing, same shape.
		writeJSON(w, http.StatusOK, artifactAllListing{Root: base, Files: []artifactFile{}})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open artifact dir: "+err.Error())
		return
	}
	defer root.Close() //nolint:errcheck

	files := make([]artifactFile, 0, 64)
	fsys := root.FS()
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable subtrees rather than failing the whole walk
		}
		if p == "." || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // skip unstattable entries (broken symlink, perms)
		}
		files = append(files, artifactFile{
			Path:  p, // io/fs always uses forward slashes
			Size:  info.Size(),
			MTime: info.ModTime().UTC().Format(time.RFC3339),
		})
		if len(files) >= maxArtifactWalk {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	writeJSON(w, http.StatusOK, artifactAllListing{Root: base, Files: files})
}

// handleArtifactRaw serves a single file from a run's artifact dir, named by the
// ?path= query (see serveArtifactFile).
func (s *Server) handleArtifactRaw(w http.ResponseWriter, r *http.Request) {
	s.serveArtifactFile(w, r, r.PathValue("id"), cleanArtifactSub(r.URL.Query().Get("path")))
}

// handleArtifactFile serves the same files as handleArtifactRaw, named by the
// URL path instead of a query: /api/runs/{id}/artifacts/file/report/index.html.
// An HTML report previewed from here resolves its relative URLs (img/plot.png,
// style.css, page2.html) against its own folder, back into this route, so no
// rewriting is needed. A root-relative URL (/style.css) still resolves to the
// dashboard's root and does not load.
func (s *Server) handleArtifactFile(w http.ResponseWriter, r *http.Request) {
	s.serveArtifactFile(w, r, r.PathValue("id"), cleanArtifactSub(r.PathValue("path")))
}

// serveArtifactFile serves file sub of run id's artifact dir, confined to that
// dir by os.Root (no "..", absolute paths or symlink escapes). The file is
// sandboxed (CSP + nosniff) so agent-written HTML/SVG can't execute JS in the
// dashboard origin; non-displayable types are sent as a download.
func (s *Server) serveArtifactFile(w http.ResponseWriter, r *http.Request, id, sub string) {
	if !validRunID(id) {
		writeErr(w, http.StatusBadRequest, "invalid run id")
		return
	}
	if sub == "" {
		writeErr(w, http.StatusBadRequest, "path is required")
		return
	}
	root, err := os.OpenRoot(config.ArtifactDir(id))
	if errors.Is(err, fs.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open artifact dir: "+err.Error())
		return
	}
	defer root.Close() //nolint:errcheck
	f, err := root.Open(sub)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	defer f.Close() //nolint:errcheck
	fi, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if fi.IsDir() {
		writeErr(w, http.StatusBadRequest, "is a directory")
		return
	}

	// Content-type detection: prefer the file extension, fall back to byte
	// sniffing. http.DetectContentType implements the WhatWG MIME-sniff spec,
	// which has signatures for PNG/GIF/JPEG/WebP/etc. but NOT for SVG —
	// an SVG file would otherwise be detected as text/xml (XML prologue) or
	// text/html (naked <svg>), and the browser would render the markup tree
	// instead of the image. The extension path uses Go's built-in mime table
	// (.svg → image/svg+xml, .json → application/json, .css → text/css; …)
	// which is correct for the common cases; sniffing covers the long tail
	// (extensionless files, generic binary blobs).
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	if _, err := f.Seek(0, 0); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ct := mime.TypeByExtension(filepath.Ext(sub))
	if ct == "" {
		ct = http.DetectContentType(buf[:n])
	}
	// The base type (no ";charset=…") decides how the file is delivered: which
	// sandbox it gets, and whether it displays or downloads. A malformed type is
	// neither PDF nor inline-safe, so it downloads.
	mt, _, _ := mime.ParseMediaType(ct)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", artifactCSP(mt))
	// A report that navigates itself (or is clicked away) to another site must
	// not hand that site the dashboard URL and run id.
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Either way the real filename rides along, so a Save lands on "paper.pdf"
	// and not on the endpoint's name ("raw").
	w.Header().Set("Content-Disposition", contentDisposition(inlineType(mt), fi.Name()))
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

// pdfType is the one binary type the viewer embeds instead of downloading.
const pdfType = "application/pdf"

// htmlType and xhtmlType are the report types the viewer previews in a frame.
const (
	htmlType  = "text/html"
	xhtmlType = "application/xhtml+xml"
)

// htmlCSP is the policy an HTML artifact is served under (see artifactCSP).
// 'unsafe-eval' is there for inline-bundled report libraries that need it (e.g.
// plotly's WebGL traces); inside an opaque origin with no outside network it
// adds no reach.
const htmlCSP = "sandbox allow-scripts; default-src 'self' data: blob:; " +
	"script-src 'self' 'unsafe-inline' 'unsafe-eval' data: blob:; style-src 'self' 'unsafe-inline' data:; " +
	"img-src 'self' data: blob:; font-src 'self' data:; media-src 'self' data: blob:; " +
	"connect-src 'none'; object-src 'none'; form-action 'none'; base-uri 'self'"

// inlineType reports whether the browser may display media type mt in place
// rather than download it: text and images, plus PDF, which every current
// browser renders with a built-in viewer the artifact browser embeds in a frame,
// and XHTML, which the viewer previews like HTML (an attachment in a frame
// would download instead of rendering).
func inlineType(mt string) bool {
	return mt == pdfType || mt == xhtmlType || strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "text/")
}

// artifactCSP is the sandbox an artifact is served under, so agent-written
// HTML/SVG can't execute JS in the dashboard origin.
//
// A PDF gets two extra tokens, for the browsers that implement their viewer as
// an ordinary scripted document (Firefox's is pdf.js): allow-scripts lets the
// viewer run and allow-downloads keeps its Save button working. Neither weakens
// the isolation that matters here — the sandbox still forces an opaque origin,
// with no reach into the dashboard's DOM, cookies or storage — and Chrome needs
// neither: it ignores CSP sandbox on a PDF response (crbug.com/40754148).
//
// HTML (the artifact viewer previews reports) runs its scripts, still in an
// opaque origin, but loads nothing from outside amplio: its own inline code and
// styles, and same-server subresources, which through /artifacts/file/ are the
// report's relative assets. connect-src 'none' keeps scripts from fetching (the
// responses carry no CORS headers, and must not: artifact reads need no login,
// so CORS would let any website read them). form-action 'none' stops form posts
// to other sites. What CSP cannot stop is a script navigating its own frame
// away; that needs scripts off (drop allow-scripts from htmlCSP).
func artifactCSP(mt string) string {
	if mt == htmlType || mt == xhtmlType {
		return htmlCSP
	}
	if mt == pdfType {
		return "sandbox allow-scripts allow-downloads; default-src 'none'"
	}
	return "sandbox; default-src 'none'"
}

// contentDisposition builds a Content-Disposition value that carries the file's
// real name (RFC 2231-encoded when it isn't plain ASCII).
func contentDisposition(inline bool, name string) string {
	kind := "attachment"
	if inline {
		kind = "inline"
	}
	if v := mime.FormatMediaType(kind, map[string]string{"filename": name}); v != "" {
		return v
	}
	return kind // unencodable name; the disposition still applies
}

// cleanArtifactSub trims a leading slash so callers may pass "/foo" or "foo";
// os.Root rejects any escape regardless.
func cleanArtifactSub(p string) string {
	return strings.TrimPrefix(p, "/")
}

// validRunID reports whether id is one plain path segment: net/http unescapes
// a path value, so an encoded "%2F.." arrives as a separator or parent
// reference that would step out of the run's directory under the data dir.
func validRunID(id string) bool {
	return id != "" && !strings.ContainsAny(id, `/\`) && !strings.Contains(id, "..")
}

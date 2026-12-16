// Package playground serves the browser playground from the tupl binary:
// the standalone build of the site's playground page, its engine compiled
// to WebAssembly, and its assets. The files are embedded only in a build
// with the playground tag (make tupl), after make playground has put them
// in dist; other builds have none and say so.
package playground

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// CSP is the content security policy of every page of the site, and of
// everything this package serves: nothing but its own files, no inline
// script or style, and WebAssembly for the engine.
const CSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'"

// ErrNotBuilt is what a tupl built without the playground says when asked
// to serve it.
var ErrNotBuilt = errors.New("this tupl was built without the playground; build it with make tupl")

// Engines are the engine's files, which the bundle holds gzipped, as
// name+".gz": the one a page loads first, without CEL, and the one it loads
// when a schema has a caveat.
var Engines = []string{"tupl.wasm", "tupl-cel.wasm"}

// Handler serves the playground at the root of the paths it is given; mount
// it under a prefix with http.StripPrefix. It fails with ErrNotBuilt in a
// build without the playground.
func Handler() (http.Handler, error) {
	if !Built {
		return nil, ErrNotBuilt
	}
	files, err := fs.Sub(dist, "dist")
	if err != nil {
		return nil, err
	}
	return Serve(files), nil
}

var types = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".svg":  "image/svg+xml",
	".wasm": "application/wasm",
	// Go's license for wasm_exec.js, as wasm_exec.js.LICENSE.
	".LICENSE": "text/plain; charset=utf-8",
}

// Serve serves the playground's files from files: GET and HEAD only, the
// page at /, and the engine gzipped to a browser that accepts gzip and
// inflated for one that doesn't. Every reply carries CSP, and a strong ETag
// for its representation, so that a browser revalidates instead of fetching
// the engine again: If-None-Match that matches gets 304.
func Serve(files fs.FS) http.Handler {
	var tags sync.Map // stored name -> hash of its bytes
	tagOf := func(stored string, b []byte) string {
		if t, ok := tags.Load(stored); ok {
			return t.(string)
		}
		sum := sha256.Sum256(b)
		t := hex.EncodeToString(sum[:16])
		tags.Store(stored, t)
		return t
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-cache")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "the playground only serves files", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}
		typ, ok := types[path.Ext(name)]
		if !ok || !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}
		stored, gzipped := name, false
		if slices.Contains(Engines, name) {
			stored, gzipped = name+".gz", true
		}
		body, err := fs.ReadFile(files, stored)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h.Set("Content-Type", typ)
		// The gzipped and the inflated engine are two representations,
		// so they have two tags.
		etag := tagOf(stored, body)
		encode := false
		if gzipped {
			h.Add("Vary", "Accept-Encoding")
			if encode = acceptsGzip(r); encode {
				etag += "-gzip"
			}
		}
		etag = `"` + etag + `"`
		h.Set("ETag", etag)
		if matches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		switch {
		case encode:
			h.Set("Content-Encoding", "gzip")
		case gzipped:
			if body, err = gunzip(body); err != nil {
				h.Del("ETag")
				http.Error(w, "the playground's engine is damaged", http.StatusInternalServerError)
				return
			}
		}
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	})
}

// matches reports whether an If-None-Match header names etag, comparing
// weakly as RFC 9110 says it must, or is *.
func matches(header, etag string) bool {
	for t := range strings.SplitSeq(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == "*" || t == etag {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether the request's Accept-Encoding takes gzip: it
// names gzip with a quality above 0 (q=0, q=0.0 and q=0.000 all refuse it,
// as does a quality that doesn't parse).
func acceptsGzip(r *http.Request) bool {
	for part := range strings.SplitSeq(r.Header.Get("Accept-Encoding"), ",") {
		enc, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		q := 1.0
		for param := range strings.SplitSeq(params, ";") {
			k, v, _ := strings.Cut(param, "=")
			if strings.EqualFold(strings.TrimSpace(k), "q") {
				var err error
				if q, err = strconv.ParseFloat(strings.TrimSpace(v), 64); err != nil {
					q = 0
				}
			}
		}
		if q > 0 {
			return true
		}
	}
	return false
}

func gunzip(b []byte) ([]byte, error) {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(z)
}

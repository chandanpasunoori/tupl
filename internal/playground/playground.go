// Package playground serves the browser playground from the zbar binary:
// the standalone build of the site's playground page, its engine compiled
// to WebAssembly, and its assets. The files are embedded only in a build
// with the playground tag (make zbar), after make playground has put them
// in dist; other builds have none and say so.
package playground

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// CSP is the content security policy of every page of the site, and of
// everything this package serves: nothing but its own files, no inline
// script or style, and WebAssembly for the engine.
const CSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'"

// ErrNotBuilt is what a zbar built without the playground says when asked
// to serve it.
var ErrNotBuilt = errors.New("this zbar was built without the playground; build it with make zbar")

// Engine is the engine's file, which the bundle holds gzipped as Engine+".gz".
const Engine = "zbar.wasm"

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
}

// Serve serves the playground's files from files: GET and HEAD only, the
// page at /, and the engine gzipped to a browser that accepts gzip and
// inflated for one that doesn't. Every reply carries CSP.
func Serve(files fs.FS) http.Handler {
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
		if name == Engine {
			stored, gzipped = Engine+".gz", true
		}
		body, err := fs.ReadFile(files, stored)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h.Set("Content-Type", typ)
		if gzipped {
			h.Add("Vary", "Accept-Encoding")
			if acceptsGzip(r) {
				h.Set("Content-Encoding", "gzip")
			} else if body, err = gunzip(body); err != nil {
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

func acceptsGzip(r *http.Request) bool {
	for part := range strings.SplitSeq(r.Header.Get("Accept-Encoding"), ",") {
		enc, q, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") && strings.TrimSpace(q) != "q=0" {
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

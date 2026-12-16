package playground

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestServe(t *testing.T) {
	engine := bytes.Repeat([]byte("\x00asm engine "), 1000)
	packed := gz(t, engine)
	h := Serve(fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html><title>Playground</title>")},
		"assets/site.css":      {Data: []byte("body{}")},
		"assets/js/a.js":       {Data: []byte("export {}")},
		"tupl.wasm.gz":         {Data: packed},
		"notes.txt":            {Data: []byte("not served")},
		"wasm_exec.js.LICENSE": {Data: []byte("Copyright 2009 The Go Authors.")},
	})
	get := func(method, path, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if accept != "" {
			r.Header.Set("Accept-Encoding", accept)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		method, path, accept string
		code                 int
		typ, encoding        string
		body                 []byte
	}{
		{"GET", "/", "", 200, "text/html; charset=utf-8", "", []byte("<!doctype html><title>Playground</title>")},
		{"GET", "/assets/site.css", "", 200, "text/css; charset=utf-8", "", []byte("body{}")},
		{"GET", "/assets/js/a.js", "", 200, "text/javascript; charset=utf-8", "", []byte("export {}")},
		{"GET", "/tupl.wasm", "gzip, deflate, br", 200, "application/wasm", "gzip", packed},
		{"GET", "/tupl.wasm", "", 200, "application/wasm", "", engine},
		{"GET", "/tupl.wasm", "br, gzip;q=0", 200, "application/wasm", "", engine},
		{"GET", "/tupl.wasm", "gzip;q=0.0", 200, "application/wasm", "", engine},
		{"GET", "/tupl.wasm", "gzip;q=0.000", 200, "application/wasm", "", engine},
		{"GET", "/tupl.wasm", "gzip; q=0", 200, "application/wasm", "", engine},
		{"GET", "/tupl.wasm", "gzip;q=bogus", 200, "application/wasm", "", engine},
		{"GET", "/tupl.wasm", "GZIP;Q=0.5", 200, "application/wasm", "gzip", packed},
		{"HEAD", "/tupl.wasm", "gzip", 200, "application/wasm", "gzip", nil},
		{"GET", "/wasm_exec.js.LICENSE", "", 200, "text/plain; charset=utf-8", "", []byte("Copyright 2009 The Go Authors.")},
		{"GET", "/tupl.wasm.gz", "", 404, "", "", nil},
		{"GET", "/notes.txt", "", 404, "", "", nil},
		{"GET", "/missing.js", "", 404, "", "", nil},
		{"GET", "/../../etc/passwd.js", "", 404, "", "", nil},
		{"POST", "/", "", 405, "", "", nil},
	} {
		w := get(c.method, c.path, c.accept)
		name := c.method + " " + c.path + " (" + c.accept + ")"
		if w.Code != c.code {
			t.Errorf("%s: status %d, want %d", name, w.Code, c.code)
			continue
		}
		if w.Header().Get("Content-Security-Policy") != CSP || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", name, w.Header())
		}
		if c.code != 200 {
			if c.code == 405 && w.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s: Allow %q", name, w.Header().Get("Allow"))
			}
			continue
		}
		if got := w.Header().Get("Content-Type"); got != c.typ {
			t.Errorf("%s: type %q, want %q", name, got, c.typ)
		}
		if got := w.Header().Get("Content-Encoding"); got != c.encoding {
			t.Errorf("%s: encoding %q, want %q", name, got, c.encoding)
		}
		if strings.HasPrefix(c.path, "/tupl.wasm") && w.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s: no Vary: Accept-Encoding", name)
		}
		if !bytes.Equal(w.Body.Bytes(), c.body) {
			t.Errorf("%s: body of %d bytes, want %d", name, w.Body.Len(), len(c.body))
		}
	}
	// The engine gzipped, inflated by the client, is the engine.
	z, err := gzip.NewReader(bytes.NewReader(get("GET", "/tupl.wasm", "gzip").Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(z); err != nil || !bytes.Equal(b, engine) {
		t.Fatalf("inflated: %d bytes, %v", len(b), err)
	}
	// A damaged engine is an error, not garbage.
	bad := Serve(fstest.MapFS{"tupl.wasm.gz": {Data: []byte("not gzip")}})
	w := httptest.NewRecorder()
	bad.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tupl.wasm", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a damaged engine: %d", w.Code)
	}
}

// Each file has a strong ETag, the engine one for each encoding, and a
// request whose If-None-Match names it gets 304 with no body.
func TestServeETag(t *testing.T) {
	engine := bytes.Repeat([]byte("\x00asm engine "), 100)
	h := Serve(fstest.MapFS{
		"index.html":   {Data: []byte("<title>Playground</title>")},
		"tupl.wasm.gz": {Data: gz(t, engine)},
	})
	get := func(path, accept, ifNoneMatch string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if accept != "" {
			r.Header.Set("Accept-Encoding", accept)
		}
		if ifNoneMatch != "" {
			r.Header.Set("If-None-Match", ifNoneMatch)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	page := get("/", "", "")
	tag := page.Header().Get("ETag")
	if page.Code != 200 || !strings.HasPrefix(tag, `"`) || !strings.HasSuffix(tag, `"`) || len(tag) < 10 {
		t.Fatalf("the page: %d, ETag %q", page.Code, tag)
	}
	for _, c := range []struct {
		inm  string
		code int
	}{
		{tag, http.StatusNotModified},
		{"W/" + tag, http.StatusNotModified},
		{`"stale", ` + tag, http.StatusNotModified},
		{"*", http.StatusNotModified},
		{`"stale"`, http.StatusOK},
	} {
		w := get("/", "", c.inm)
		if w.Code != c.code || w.Header().Get("ETag") != tag {
			t.Errorf("If-None-Match %s: %d, ETag %q; want %d", c.inm, w.Code, w.Header().Get("ETag"), c.code)
		}
		if c.code == http.StatusNotModified && w.Body.Len() != 0 {
			t.Errorf("If-None-Match %s: a 304 with %d bytes", c.inm, w.Body.Len())
		}
	}
	zipped, plain := get("/tupl.wasm", "gzip", ""), get("/tupl.wasm", "", "")
	zt, pt := zipped.Header().Get("ETag"), plain.Header().Get("ETag")
	if zt == "" || pt == "" || zt == pt || zt == tag {
		t.Fatalf("the engine's tags: gzip %q, identity %q, the page's %q", zt, pt, tag)
	}
	if w := get("/tupl.wasm", "gzip", zt); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("the gzipped engine revalidated: %d, %d bytes", w.Code, w.Body.Len())
	}
	// The gzipped one's tag doesn't stand for the inflated one.
	if w := get("/tupl.wasm", "", zt); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), engine) {
		t.Fatalf("the inflated engine with the gzip tag: %d", w.Code)
	}
	// The tags are the same from one request to the next.
	if again := get("/tupl.wasm", "gzip", ""); again.Header().Get("ETag") != zt {
		t.Fatalf("the tag changed: %q, then %q", zt, again.Header().Get("ETag"))
	}
}

// A build with the playground serves its page; one without says so.
func TestHandler(t *testing.T) {
	h, err := Handler()
	if !Built {
		if !errors.Is(err, ErrNotBuilt) || h != nil {
			t.Fatalf("without the playground: %v, %v", h, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	page := w.Body.String()
	if w.Code != 200 || !strings.Contains(page, "<title>Playground") || !strings.Contains(page, `src="wasm_exec.js"`) || strings.Contains(page, `href="docs/`) {
		t.Fatalf("the page: %d\n%s", w.Code, page)
	}
	// Both engines: the first, and the one with CEL a caveat loads.
	for _, name := range Engines {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+name, nil))
		if w.Code != 200 || !bytes.HasPrefix(w.Body.Bytes(), []byte("\x00asm")) || w.Header().Get("Content-Type") != "application/wasm" {
			t.Fatalf("%s: %d, %d bytes", name, w.Code, w.Body.Len())
		}
	}
	if len(Engines) != 2 {
		t.Fatalf("engines %v", Engines)
	}
	// wasm_exec.js says its license is in Go's LICENSE file, which comes
	// with it.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/wasm_exec.js.LICENSE", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "The Go Authors") {
		t.Fatalf("Go's license for wasm_exec.js: %d\n%s", w.Code, w.Body.String())
	}
}

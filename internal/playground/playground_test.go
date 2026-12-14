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
		"index.html":      {Data: []byte("<!doctype html><title>Playground</title>")},
		"assets/site.css": {Data: []byte("body{}")},
		"assets/js/a.js":  {Data: []byte("export {}")},
		"zbar.wasm.gz":    {Data: packed},
		"notes.txt":       {Data: []byte("not served")},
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
		{"GET", "/zbar.wasm", "gzip, deflate, br", 200, "application/wasm", "gzip", packed},
		{"GET", "/zbar.wasm", "", 200, "application/wasm", "", engine},
		{"GET", "/zbar.wasm", "br, gzip;q=0", 200, "application/wasm", "", engine},
		{"HEAD", "/zbar.wasm", "gzip", 200, "application/wasm", "gzip", nil},
		{"GET", "/zbar.wasm.gz", "", 404, "", "", nil},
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
		if strings.HasPrefix(c.path, "/zbar.wasm") && w.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s: no Vary: Accept-Encoding", name)
		}
		if !bytes.Equal(w.Body.Bytes(), c.body) {
			t.Errorf("%s: body of %d bytes, want %d", name, w.Body.Len(), len(c.body))
		}
	}
	// The engine gzipped, inflated by the client, is the engine.
	z, err := gzip.NewReader(bytes.NewReader(get("GET", "/zbar.wasm", "gzip").Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(z); err != nil || !bytes.Equal(b, engine) {
		t.Fatalf("inflated: %d bytes, %v", len(b), err)
	}
	// A damaged engine is an error, not garbage.
	bad := Serve(fstest.MapFS{"zbar.wasm.gz": {Data: []byte("not gzip")}})
	w := httptest.NewRecorder()
	bad.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/zbar.wasm", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a damaged engine: %d", w.Code)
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
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/zbar.wasm", nil))
	if w.Code != 200 || !bytes.HasPrefix(w.Body.Bytes(), []byte("\x00asm")) {
		t.Fatalf("the engine: %d, %d bytes", w.Code, w.Body.Len())
	}
}

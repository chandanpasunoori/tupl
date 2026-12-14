package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/fstest"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/zbar/datastore/memory"
	"github.com/chandanpasunoori/zbar/internal/playground"
)

// With Playground set, the public listener serves the playground at
// /playground/ beside the API. The mounting is tested with a small bundle
// in any build; the real one where this build has it.
func TestPlaygroundOption(t *testing.T) {
	defer func(f func() (http.Handler, error)) { playgroundHandler = f }(playgroundHandler)
	playgroundHandler = func() (http.Handler, error) {
		return playground.Serve(fstest.MapFS{
			"index.html":   {Data: []byte("<title>Playground</title>")},
			"zbar.wasm.gz": {Data: []byte("not read")},
		}), nil
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	h := start(t, memory.New(), func(c *Config) { c.Playground = true })
	resp, err := noRedirect.Get(h.url + "/playground")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/playground/" {
		t.Fatalf("/playground: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, err = http.Get(h.url + "/playground/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "<title>Playground</title>" || resp.Header.Get("Content-Security-Policy") != playground.CSP {
		t.Fatalf("/playground/: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	// The API is still there.
	h.setup("document:d#owner@user:olga")
	if _, err := h.as(ScopeCheck).perms.Check(context.Background(), connect.NewRequest(checkReq("document:d", "edit", "user:olga"))); err != nil {
		t.Fatal(err)
	}
	// Without the option, there's no playground.
	off := start(t, memory.New(), nil)
	resp, err = http.Get(off.url + "/playground/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("without the option: %d", resp.StatusCode)
	}

	// The real one: refused without the playground, served with it.
	playgroundHandler = playground.Handler
	if !playground.Built {
		_, err := New(context.Background(), Config{Datastore: memory.New(), AllowUnauthenticated: true, Playground: true})
		if !errors.Is(err, playground.ErrNotBuilt) {
			t.Fatalf("without the playground: %v", err)
		}
		return
	}
	real := start(t, memory.New(), func(c *Config) { c.Playground = true })
	for path, typ := range map[string]string{"/playground/": "text/html; charset=utf-8", "/playground/zbar.wasm": "application/wasm"} {
		resp, err := http.Get(real.url + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != typ {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, resp.Header)
		}
	}
}

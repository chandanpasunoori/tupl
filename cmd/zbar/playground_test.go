package main

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/chandanpasunoori/zbar/internal/playground"
)

const playgroundFile = `schema: |-
  definition user {}
  definition doc {
    relation viewer: user
    permission view = viewer
  }
relationships: |-
  doc:readme#viewer@user:ann
assertions:
  assertTrue:
    - doc:readme#view@user:ann
  assertFalse:
    - doc:readme#view@user:bob
`

// The fragment is what the playground's share.ts reads: raw deflate of the
// state as JSON, in unpadded base64url.
func TestShareFragment(t *testing.T) {
	frag, err := shareFragment(playgroundFile)
	if err != nil {
		t.Fatal(err)
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(frag, "#s="))
	if err != nil || !strings.HasPrefix(frag, "#s=") {
		t.Fatalf("%q: %v", frag, err)
	}
	raw, err := io.ReadAll(flate.NewReader(bytes.NewReader(b)))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"v": 1.0, "schema": "definition user {}\ndefinition doc {\n  relation viewer: user\n  permission view = viewer\n}",
		"relationships": "doc:readme#viewer@user:ann", "assertions": "allowed doc:readme#view@user:ann\ndenied doc:readme#view@user:bob",
		"resource": "", "permission": "", "subject": "",
	}
	for k, v := range want {
		if state[k] != v {
			t.Errorf("%s: %q, want %q", k, state[k], v)
		}
	}
	if len(state) != len(want) {
		t.Errorf("state has %d fields, want %d: %v", len(state), len(want), state)
	}
	if _, err := shareFragment("schemaFile: other.zed\n"); err == nil {
		t.Fatal("a file naming a schemaFile gave a link")
	}
	if _, err := shareFragment("schema: |-\n  " + strings.Repeat("x", 1<<20) + "\n"); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("a state over the cap: %v", err)
	}
}

// syncBuf is a buffer a goroutine writes while the test reads it.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestPlaygroundCommand(t *testing.T) {
	file := filepath.Join(t.TempDir(), "model.yaml")
	if err := os.WriteFile(file, []byte(playgroundFile), 0o644); err != nil {
		t.Fatal(err)
	}
	// With a small bundle, in any build: the address, with the file's state
	// after the #, the page, and a clean stop.
	defer func(f func() (http.Handler, error)) { playgroundHandler = f }(playgroundHandler)
	playgroundHandler = func() (http.Handler, error) {
		return playground.Serve(fstest.MapFS{"index.html": {Data: []byte("<title>Playground</title>")}}), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut syncBuf
	done := make(chan int, 1)
	go func() { done <- cmdPlayground(ctx, []string{file}, &out, &errOut) }()
	var url string
	for deadline := time.Now().Add(10 * time.Second); url == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if line, _, ok := strings.Cut(out.String(), "\n"); ok {
			url = line
		}
	}
	frag, err := shareFragment(playgroundFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.HasSuffix(url, "/"+frag) {
		t.Fatalf("address %q, stderr %s", url, errOut.String())
	}
	resp, err := http.Get(strings.TrimSuffix(url, frag))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "<title>Playground</title>" || resp.Header.Get("Content-Security-Policy") != playground.CSP {
		t.Fatalf("the page: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d after Ctrl-C: %s", code, errOut.String())
	}
	if code, _, errOut := runZbar("playground", "one.yaml", "two.yaml"); code != 2 || !strings.Contains(errOut, "Usage:") {
		t.Fatalf("two files: exit %d, %s", code, errOut)
	}

	// The real one, in a build without the playground: both ways to ask for
	// it say so, with exit 2. A build with it is tested in the browser.
	playgroundHandler = playground.Handler
	if !playground.Built {
		code, _, errOut := runZbar("playground", file)
		if code != 2 || !strings.Contains(errOut, "built without the playground; build it with make zbar") {
			t.Fatalf("playground: exit %d, %s", code, errOut)
		}
		code, _, errOut = runZbar("serve", "--playground", "--insecure-no-auth")
		if code != 2 || !strings.Contains(errOut, "built without the playground") {
			t.Fatalf("serve --playground: exit %d, %s", code, errOut)
		}
	}
}

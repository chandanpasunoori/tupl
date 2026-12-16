package client_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/sdk/conformance"
)

// helper is the conformance test server: $TUPL_TESTSERVER, as make sets
// it, or else one built here, so these tests never skip.
var helper string

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	helper = os.Getenv("TUPL_TESTSERVER")
	if helper == "" {
		dir, err := os.MkdirTemp("", "tupl-client-test-")
		if err != nil {
			return 0, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		for _, b := range [][2]string{{"tupl", "../cmd/tupl"}, {"tupl-testserver", "../sdk/conformance/testserver"}} {
			if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, b[0]), b[1]).CombinedOutput(); err != nil {
				return 0, fmt.Errorf("%s: build failed: %w\n%s", b[1], err, out)
			}
		}
		helper = filepath.Join(dir, "tupl-testserver")
	}
	return m.Run(), nil
}

// The SDK conformance cases against a real `tupl serve`.
func TestConformance(t *testing.T) {
	conformance.Run(t, conformance.Target{Name: "remote", Open: func(t *testing.T, c conformance.Case) conformance.Opened {
		s := conformance.Start(t, helper, c)
		return conformance.Opened{Admin: s.Admin, API: func(key string, n int) tupl.API {
			k, ok := s.Keys[key]
			if !ok {
				t.Fatalf("%s: no key %q", c.File, key)
			}
			return client.New(s.URL, k, client.WithPageSize(n))
		}}
	}})
}

// The helper's server stops when the helper dies, however it dies, so a
// test runner that crashes leaves no server running.
func TestHelperKilledStopsServer(t *testing.T) {
	cmd := exec.Command(helper)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var s conformance.Server
	if err := json.NewDecoder(out).Decode(&s); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(s.URL)
	if err != nil {
		t.Fatalf("the server isn't up: %v", err)
	}
	_ = resp.Body.Close()
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(s.URL)
		if err != nil {
			return // refused: the server has stopped
		}
		_ = resp.Body.Close()
		if time.Now().After(deadline) {
			t.Fatal("the server is still up 5s after its helper was killed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

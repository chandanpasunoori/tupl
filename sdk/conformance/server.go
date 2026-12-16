package conformance

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// Server is a test server the helper started: its URL, its admin
// listener's URL (which serves /metrics), and a key for each of check,
// read, write and admin, plus unknown, a key it doesn't accept.
type Server struct {
	URL   string            `json:"url"`
	Admin string            `json:"admin"`
	Keys  map[string]string `json:"keys"`
}

// Start runs the helper (sdk/conformance/testserver) for c, with c's
// server flags and limits, and stops it when the test ends.
func Start(t *testing.T, helper string, c Case) Server {
	t.Helper()
	args := []string{"--"}
	for _, flags := range []map[string]int{c.Server, c.Limits} {
		names := make([]string, 0, len(flags))
		for name := range flags {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			args = append(args, fmt.Sprintf("--%s=%d", name, flags[name]))
		}
	}
	cmd := exec.Command(helper, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Closing stdin is the helper's signal to stop its server.
		_ = stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the test server failed: %v: %s", err, stderr.String())
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			t.Errorf("the test server didn't stop when its stdin closed")
		}
	})
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- l
		_, _ = io.Copy(io.Discard, stdout)
	}()
	var l string
	select {
	case l = <-line:
	case <-time.After(30 * time.Second):
		t.Fatalf("the test server didn't start in 30s: %s", stderr.String())
	}
	var s Server
	if err := json.Unmarshal([]byte(l), &s); err != nil || s.URL == "" {
		t.Fatalf("the test server printed %q, not its address (%v): %s", l, err, stderr.String())
	}
	s.Keys["none"] = ""
	return s
}

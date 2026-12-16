// Command testserver runs a real tupl server for an SDK's conformance tests:
// `tupl serve --datastore memory` on a random loopback port, with one fresh
// key per scope. It prints one JSON line,
//
//	{"url":"http://127.0.0.1:N","admin":"http://127.0.0.1:M","keys":{"check":"...","read":"...","write":"...","admin":"...","unknown":"..."}}
//
// where admin is the admin listener's base URL, which serves /metrics. It
// stops the server when its stdin closes, so a runner that dies leaves
// nothing behind. Arguments after -- go to tupl serve, such as
// --max-page-size=2. The tupl binary is the one next to this program, or
// --tupl.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/chandanpasunoori/tupl/server"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "testserver:", err)
		os.Exit(1)
	}
}

func run() error {
	bin := flag.String("tupl", "", "the tupl binary (default: tupl next to this program)")
	flag.Parse()
	if *bin == "" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		*bin = filepath.Join(filepath.Dir(self), "tupl")
	}
	dir, err := os.MkdirTemp("", "tupl-testserver-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	keys := map[string]string{}
	var lines []string
	for _, scope := range []server.Scope{server.ScopeCheck, server.ScopeRead, server.ScopeWrite, server.ScopeAdmin} {
		secret, line := server.NewKey("conformance-"+scope.String(), scope)
		keys[scope.String()] = secret
		lines = append(lines, line)
	}
	keys["unknown"], _ = server.NewKey("unknown", server.ScopeAdmin)
	keysFile := filepath.Join(dir, "keys")
	if err := os.WriteFile(keysFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}

	// The server's lifetime pipe: this program holds the write end and never
	// writes, so the server stops when this program exits, even by SIGKILL,
	// and a test runner that dies leaves no server behind.
	life, lifeW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = lifeW.Close() }()
	args := append([]string{"serve", "--datastore", "memory", "--listen", "127.0.0.1:0", "--admin-listen", "127.0.0.1:0",
		"--keys-file", keysFile, "--log-format", "json", "--stop-when-closed", "3"}, flag.Args()...)
	// The server's logs come through a pipe this program owns, so reading
	// them doesn't race with Wait.
	logs, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command(*bin, args...)
	cmd.Stderr = w
	cmd.ExtraFiles = []*os.File{life} // fd 3 in the server
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = w.Close()
	_ = life.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	// The server logs its real addresses once it listens. Until then the
	// logs are kept, to explain a failed start.
	type addrs struct {
		Msg   string `json:"msg"`
		API   string `json:"api"`
		Admin string `json:"admin"`
	}
	serving, early := make(chan addrs, 1), make(chan string, 1)
	go func() {
		var log strings.Builder
		sc := bufio.NewScanner(logs)
		for sc.Scan() {
			var entry addrs
			if json.Unmarshal(sc.Bytes(), &entry) == nil && entry.Msg == "tupl serving" {
				serving <- entry
				_, _ = io.Copy(io.Discard, logs)
				return
			}
			log.WriteString(sc.Text() + "\n")
		}
		early <- log.String()
	}()
	select {
	case a := <-serving:
		out, _ := json.Marshal(map[string]any{"url": a.API, "admin": a.Admin, "keys": keys})
		fmt.Println(string(out))
	case log := <-early:
		return fmt.Errorf("tupl serve exited (%w): %s", <-exited, log)
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		return errors.New("tupl serve didn't start in 20s")
	}

	stdinClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdinClosed)
	}()
	select {
	case <-stdinClosed:
	case err := <-exited:
		return fmt.Errorf("tupl serve exited early: %w", err)
	}
	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case err := <-exited:
		return err
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		return fmt.Errorf("tupl serve didn't stop in 5s: %w", <-exited)
	}
}

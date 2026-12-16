package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/server"
)

func TestKeyNew(t *testing.T) {
	code, out, _ := tupl(t, "", "key", "new", "--scope", "check", "--name", "web-app")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("output:\n%s", out)
	}
	secret, cfgLine := strings.TrimSpace(lines[1]), strings.TrimSpace(lines[3])
	k, err := server.ParseKey(cfgLine)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(secret))
	if k.Scope != server.ScopeCheck || k.Name != "web-app" || k.Hash != sum || strings.Contains(cfgLine, secret) {
		t.Fatalf("key %+v from line %q", k, cfgLine)
	}
	if !strings.HasPrefix(cfgLine, "sha256:"+hex.EncodeToString(sum[:])) {
		t.Fatal(cfgLine)
	}
	for _, args := range [][]string{{"key", "new"}, {"key", "new", "--scope", "root", "--name", "x"}, {"key", "new", "--scope", "read", "--name", "Has Space"}} {
		if code, _, _ := tupl(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestServeConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "tupl.yaml")
	if err := os.WriteFile(file, []byte("listen: ':1001'\nadmin_listen: ':2001'\ncache_size: 7\nmax_staleness: 3s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, code := parseServe([]string{"--config", file}, io.Discard)
	if code != 0 || cfg.Listen != ":1001" || cfg.AdminListen != ":2001" || cfg.CacheSize != 7 || cfg.MaxStaleness != 3*time.Second || cfg.Datastore != "memory" {
		t.Fatalf("file: %+v %d", cfg, code)
	}
	t.Setenv("TUPL_LISTEN", ":1002")
	t.Setenv("TUPL_CACHE_SIZE", "8")
	cfg, _ = parseServe([]string{"--config", file}, io.Discard)
	if cfg.Listen != ":1002" || cfg.CacheSize != 8 || cfg.AdminListen != ":2001" {
		t.Fatalf("env over file: %+v", cfg)
	}
	cfg, _ = parseServe([]string{"--config", file, "--listen", ":1003", "--cache-size", "-1"}, io.Discard)
	if cfg.Listen != ":1003" || cfg.CacheSize != -1 {
		t.Fatalf("flags over env: %+v", cfg)
	}
	t.Setenv("TUPL_CACHE_SIZE", "lots")
	if _, code := parseServe(nil, io.Discard); code != 2 {
		t.Fatal("a bad environment value was accepted")
	}
	if err := os.WriteFile(file, []byte("listn: ':1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, code := parseServe([]string{"--config", file}, io.Discard); code != 1 {
		t.Fatal("an unknown config key was accepted")
	}
}

func TestServeMismatchLogSetting(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tupl.yaml")
	if err := os.WriteFile(file, []byte("mismatch_log_per_second: 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := parseServe([]string{"--config", file}, io.Discard); cfg.MismatchLogRate != 5 {
		t.Fatalf("file: %v", cfg.MismatchLogRate)
	}
	t.Setenv("TUPL_MISMATCH_LOG_PER_SECOND", "6")
	if cfg, _ := parseServe([]string{"--config", file}, io.Discard); cfg.MismatchLogRate != 6 {
		t.Fatalf("env: %v", cfg.MismatchLogRate)
	}
	if cfg, _ := parseServe([]string{"--config", file, "--mismatch-log-per-second", "-1"}, io.Discard); cfg.MismatchLogRate != -1 {
		t.Fatalf("flag: %v", cfg.MismatchLogRate)
	}
}

func TestServeWalkCacheSetting(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tupl.yaml")
	if err := os.WriteFile(file, []byte("walk_cache_bytes: 1000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := parseServe([]string{"--config", file}, io.Discard); cfg.WalkCacheBytes != 1000 {
		t.Fatalf("file: %v", cfg.WalkCacheBytes)
	}
	t.Setenv("TUPL_WALK_CACHE_BYTES", "2000")
	if cfg, _ := parseServe([]string{"--config", file}, io.Discard); cfg.WalkCacheBytes != 2000 {
		t.Fatalf("env: %v", cfg.WalkCacheBytes)
	}
	if cfg, _ := parseServe([]string{"--config", file, "--walk-cache-bytes", "-1"}, io.Discard); cfg.WalkCacheBytes != -1 {
		t.Fatalf("flag: %v", cfg.WalkCacheBytes)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestServe(t *testing.T) {
	dir := t.TempDir()
	adminKey, adminLine := server.NewKey("ops", server.ScopeAdmin)
	checkKey, checkLine := server.NewKey("app", server.ScopeCheck)
	keys := filepath.Join(dir, "keys")
	if err := os.WriteFile(keys, []byte("# keys\n"+adminLine+"\n\n"+checkLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	logs := &lockedBuffer{}
	done := make(chan int)
	go func() {
		done <- serve(ctx, []string{"--datastore", "sqlite:" + filepath.Join(dir, "z.db"), "--listen", "127.0.0.1:0",
			"--admin-listen", "127.0.0.1:0", "--keys-file", keys}, logs)
	}()
	var api, admin string
	deadline := time.Now().Add(10 * time.Second)
	for api == "" {
		for line := range strings.Lines(logs.String()) {
			var e map[string]any
			if json.Unmarshal([]byte(line), &e) == nil && e["msg"] == "tupl serving" {
				api, admin = e["api"].(string), e["admin"].(string)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server didn't start:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	post := func(key, procedure, body string) (int, map[string]any) {
		req, err := http.NewRequest(http.MethodPost, api+"/tupl.v1."+procedure, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, out := post(adminKey, "SchemaService/WriteSchema", `{"schema":"definition user {}\ndefinition doc { relation owner: user }"}`); code != 200 {
		t.Fatalf("write schema: %d %v", code, out)
	}
	if code, out := post(adminKey, "RelationshipsService/WriteRelationships",
		`{"updates":[{"op":"OP_TOUCH","relationship":{"resource":{"type":"doc","id":"1"},"relation":"owner","subject":{"type":"user","id":"ann"}}}]}`); code != 200 {
		t.Fatalf("write: %d %v", code, out)
	}
	code, out := post(checkKey, "PermissionsService/Check",
		`{"resource":{"type":"doc","id":"1"},"permission":"owner","subject":{"type":"user","id":"ann"},"consistency":{"fullyConsistent":true}}`)
	if code != 200 || out["allowed"] != true {
		t.Fatalf("check: %d %v", code, out)
	}
	if code, _ := post(checkKey, "SchemaService/WriteSchema", `{"schema":"definition user {}"}`); code != http.StatusForbidden {
		t.Fatalf("a check key wrote the schema: %d", code)
	}
	// Plaintext gRPC needs unencrypted HTTP/2 on the public listener.
	conn, err := grpc.NewClient(strings.TrimPrefix(api, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	var got tuplv1.CheckResponse
	gctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+checkKey)
	err = conn.Invoke(gctx, "/tupl.v1.PermissionsService/Check", &tuplv1.CheckRequest{
		Resource: &tuplv1.ObjectRef{Type: "doc", Id: "1"}, Permission: "owner", Subject: &tuplv1.SubjectRef{Type: "user", Id: "ann"},
		Consistency: &tuplv1.Consistency{Requirement: &tuplv1.Consistency_FullyConsistent{FullyConsistent: true}},
	}, &got)
	_ = conn.Close()
	if err != nil || !got.GetAllowed() {
		t.Fatalf("gRPC check: %v %v", &got, err)
	}
	resp, err := http.Get(admin + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exited %d:\n%s", code, logs.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve didn't stop")
	}
	for _, secret := range []string{adminKey, checkKey} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("a key appears in the server log")
		}
	}
}

// Without authentication every caller is an admin, so it is allowed only on
// a loopback address, and logged.
func TestServeInsecureNoAuth(t *testing.T) {
	for _, listen := range []string{":0", "0.0.0.0:0", "[::]:0", "192.0.2.1:0"} {
		logs := &lockedBuffer{}
		code := serve(context.Background(), []string{"--insecure-no-auth", "--listen", listen, "--admin-listen", "127.0.0.1:0"}, logs)
		if code != 1 || !strings.Contains(logs.String(), "needs a loopback --listen address") {
			t.Errorf("--listen %s: exit %d\n%s", listen, code, logs.String())
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	logs := &lockedBuffer{}
	done := make(chan int)
	go func() {
		done <- serve(ctx, []string{"--insecure-no-auth", "--listen", "127.0.0.1:0", "--admin-listen", "127.0.0.1:0"}, logs)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "tupl serving") {
		if time.Now().After(deadline) {
			t.Fatalf("didn't start:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	var warned bool
	for line := range strings.Lines(logs.String()) {
		var e map[string]any
		if json.Unmarshal([]byte(line), &e) == nil && e["level"] == "WARN" && strings.Contains(e["msg"].(string), "authentication is off") {
			warned = true
		}
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !warned {
		t.Fatalf("no WARN that authentication is off:\n%s", logs.String())
	}
}

func TestServeRefusesWithoutKeys(t *testing.T) {
	logs := &lockedBuffer{}
	code := serve(context.Background(), []string{"--listen", "127.0.0.1:0", "--admin-listen", "127.0.0.1:0"}, logs)
	if code != 1 || !strings.Contains(logs.String(), "no API keys configured") {
		t.Fatalf("exit %d:\n%s", code, logs.String())
	}
	if code := serve(context.Background(), []string{"--datastore", "nosuch:x"}, logs); code != 1 || !strings.Contains(logs.String(), "unknown datastore") {
		t.Fatalf("unknown datastore: exit %d", code)
	}
}

// --stop-when-closed stops the server when the descriptor's other end
// closes. Logs go to a buffer here, so nothing but the flag can stop it.
func TestServeStopsWhenClosed(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	logs := &lockedBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- serve(t.Context(), []string{"--insecure-no-auth", "--listen", "127.0.0.1:0", "--admin-listen", "127.0.0.1:0",
			"--stop-when-closed", strconv.Itoa(int(r.Fd()))}, logs)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "tupl serving") {
		if time.Now().After(deadline) {
			t.Fatalf("server didn't start:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = w.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server is still up 5s after its --stop-when-closed descriptor closed")
	}
}

func TestServeSweepSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tupl.yaml")
	if err := os.WriteFile(file, []byte("expiry_sweep_interval: 5m\nexpiry_sweep_grace: 1m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := parseServe([]string{"--config", file}, io.Discard); cfg.SweepInterval != 5*time.Minute || cfg.SweepGrace != time.Minute {
		t.Fatalf("file: %v, %v", cfg.SweepInterval, cfg.SweepGrace)
	}
	t.Setenv("TUPL_EXPIRY_SWEEP_INTERVAL", "10m")
	t.Setenv("TUPL_EXPIRY_SWEEP_GRACE", "2m")
	if cfg, _ := parseServe([]string{"--config", file}, io.Discard); cfg.SweepInterval != 10*time.Minute || cfg.SweepGrace != 2*time.Minute {
		t.Fatalf("env: %v, %v", cfg.SweepInterval, cfg.SweepGrace)
	}
	if cfg, _ := parseServe([]string{"--config", file, "--expiry-sweep-interval", "-1s", "--expiry-sweep-grace", "3m"}, io.Discard); cfg.SweepInterval != -time.Second || cfg.SweepGrace != 3*time.Minute {
		t.Fatalf("flag: %v, %v", cfg.SweepInterval, cfg.SweepGrace)
	}
}

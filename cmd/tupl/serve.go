package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/datastore/mongo"
	"github.com/chandanpasunoori/tupl/datastore/postgres"
	"github.com/chandanpasunoori/tupl/datastore/redis"
	"github.com/chandanpasunoori/tupl/datastore/sqlite"
	"github.com/chandanpasunoori/tupl/internal/playground"
	"github.com/chandanpasunoori/tupl/server"
)

// serveConfig is the server's configuration. It comes from a YAML file, then
// TUPL_* environment variables, then flags, each overriding the one before.
type serveConfig struct {
	Datastore       string        `yaml:"datastore"`
	Listen          string        `yaml:"listen"`
	AdminListen     string        `yaml:"admin_listen"`
	KeysFile        string        `yaml:"keys_file"`
	InsecureNoAuth  bool          `yaml:"insecure_no_auth"`
	MaxStaleness    time.Duration `yaml:"max_staleness"`
	CacheSize       int           `yaml:"cache_size"`
	DecisionLog     string        `yaml:"decision_log"`
	AllowedSample   float64       `yaml:"allowed_sample_rate"`
	DeniedSample    float64       `yaml:"denied_sample_rate"`
	MismatchLogRate float64       `yaml:"mismatch_log_per_second"`
	Playground      bool          `yaml:"playground"`
	WalkCacheBytes  int64         `yaml:"walk_cache_bytes"`
	SweepInterval   time.Duration `yaml:"expiry_sweep_interval"`
	SweepGrace      time.Duration `yaml:"expiry_sweep_grace"`
	LogFormat       string        `yaml:"log_format"`
	MaxDepth        int           `yaml:"max_depth"`
	MaxWork         int           `yaml:"max_work"`
	MaxBulkCheck    int           `yaml:"max_bulk_check_items"`
	MaxPageSize     int           `yaml:"max_page_size"`
	MaxBodyBytes    int           `yaml:"max_body_bytes"`
	MaxReplyBytes   int           `yaml:"max_reply_bytes"`
	MaxSchemaBytes  int           `yaml:"max_schema_bytes"`
	MaxWriteUpdates int           `yaml:"max_write_updates"`
	MaxImportBatch  int           `yaml:"max_import_batch"`
	// StopWhenClosed is a file descriptor; the server stops when its other
	// end closes. A flag only: it belongs to the process, not the config.
	StopWhenClosed int `yaml:"-"`
}

const serveUsage = `Usage: tupl serve [flags]

Runs the API server. Settings come from --config (YAML), then TUPL_* environment
variables (TUPL_DATASTORE, TUPL_LISTEN, ...), then flags.

  --datastore         memory, sqlite:<path>, postgres:<dsn>, mongo:<uri> or redis:<url> (default memory)
  --listen            public API address (default :8080)
  --admin-listen      health, readiness and metrics address (default :9090)
  --keys-file         API keys, one "sha256:<hex> <scope> <name>" per line
  --insecure-no-auth  accept every request with admin scope (local development only)
  --max-staleness     how old a minimize_latency read may be (default 5s)
  --cache-size        cached check results (default 100000; -1 turns it off)
  --decision-log      file for sampled decision logs ("-" for stderr)
  --allowed-sample-rate, --denied-sample-rate  sampling for the decision log (0.01, 0.1)
  --mismatch-log-per-second  disagreements with another system's decision
                      logged each second, unsampled (default 100; -1 logs none)
  --walk-cache-bytes  bytes of lookups' walks kept between their pages
                      (default 64 MiB; -1 turns it off)
  --playground        serve the browser playground at /playground/ (default
                      off; needs a tupl built with make tupl)
  --log-format        json or text (default json)
  --max-depth, --max-work, --max-bulk-check-items, --max-page-size,
  --max-body-bytes, --max-reply-bytes, --max-schema-bytes, --max-write-updates,
  --max-import-batch  request and reply limits
  --stop-when-closed  a file descriptor, such as 3, whose other end a supervisor
                      holds: the server stops when it closes, however the
                      supervisor exits
`

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, code := parseServe(args, stderr)
	if code != 0 {
		return code
	}
	var handler slog.Handler = slog.NewJSONHandler(stderr, nil)
	if cfg.LogFormat == "text" {
		handler = slog.NewTextHandler(stderr, nil)
	}
	log := slog.New(handler)
	if cfg.StopWhenClosed > 0 {
		// Nothing is ever written: a read returns when the other end
		// closes, as it does when the supervisor exits, even by SIGKILL.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		f := os.NewFile(uintptr(cfg.StopWhenClosed), "stop-when-closed")
		go func() {
			_, _ = io.Copy(io.Discard, f)
			log.Info("stopping: the --stop-when-closed descriptor closed")
			cancel()
		}()
	}
	if err := runServer(ctx, cfg, log, stderr); err != nil {
		log.Error("tupl serve stopped", "error", err)
		return 1
	}
	return 0
}

// parseServe builds the config from the file, the environment and the flags.
func parseServe(args []string, stderr io.Writer) (serveConfig, int) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, serveUsage) }
	file := fs.String("config", "", "YAML config file")
	cfg := serveConfig{Datastore: "memory", Listen: ":8080", AdminListen: ":9090", LogFormat: "json"}
	var flagCfg serveConfig
	fs.StringVar(&flagCfg.Datastore, "datastore", "", "")
	fs.StringVar(&flagCfg.Listen, "listen", "", "")
	fs.StringVar(&flagCfg.AdminListen, "admin-listen", "", "")
	fs.StringVar(&flagCfg.KeysFile, "keys-file", "", "")
	fs.BoolVar(&flagCfg.InsecureNoAuth, "insecure-no-auth", false, "")
	fs.DurationVar(&flagCfg.MaxStaleness, "max-staleness", 0, "")
	fs.IntVar(&flagCfg.CacheSize, "cache-size", 0, "")
	fs.StringVar(&flagCfg.DecisionLog, "decision-log", "", "")
	fs.Float64Var(&flagCfg.AllowedSample, "allowed-sample-rate", 0, "")
	fs.Float64Var(&flagCfg.DeniedSample, "denied-sample-rate", 0, "")
	fs.Float64Var(&flagCfg.MismatchLogRate, "mismatch-log-per-second", 0, "")
	fs.BoolVar(&flagCfg.Playground, "playground", false, "")
	fs.Int64Var(&flagCfg.WalkCacheBytes, "walk-cache-bytes", 0, "")
	fs.DurationVar(&flagCfg.SweepInterval, "expiry-sweep-interval", 0, "")
	fs.DurationVar(&flagCfg.SweepGrace, "expiry-sweep-grace", 0, "")
	fs.StringVar(&flagCfg.LogFormat, "log-format", "", "")
	fs.IntVar(&flagCfg.MaxDepth, "max-depth", 0, "")
	fs.IntVar(&flagCfg.MaxWork, "max-work", 0, "")
	fs.IntVar(&flagCfg.MaxBulkCheck, "max-bulk-check-items", 0, "")
	fs.IntVar(&flagCfg.MaxPageSize, "max-page-size", 0, "")
	fs.IntVar(&flagCfg.MaxBodyBytes, "max-body-bytes", 0, "")
	fs.IntVar(&flagCfg.MaxReplyBytes, "max-reply-bytes", 0, "")
	fs.IntVar(&flagCfg.MaxSchemaBytes, "max-schema-bytes", 0, "")
	fs.IntVar(&flagCfg.MaxWriteUpdates, "max-write-updates", 0, "")
	fs.IntVar(&flagCfg.MaxImportBatch, "max-import-batch", 0, "")
	fs.IntVar(&flagCfg.StopWhenClosed, "stop-when-closed", 0, "")
	if pos, err := parseAnywhere(fs, args); err != nil || len(pos) > 0 {
		return cfg, 2
	}
	if *file != "" {
		b, err := os.ReadFile(*file)
		if err != nil {
			fmt.Fprintln(stderr, "tupl serve:", err)
			return cfg, 1
		}
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			fmt.Fprintf(stderr, "tupl serve: %s: %v\n", *file, err)
			return cfg, 1
		}
	}
	if err := applyEnv(&cfg); err != nil {
		fmt.Fprintln(stderr, "tupl serve:", err)
		return cfg, 2
	}
	fs.Visit(func(f *flag.Flag) { applyFlag(&cfg, &flagCfg, f.Name) })
	if cfg.Playground && !playground.Built {
		fmt.Fprintln(stderr, "tupl serve:", playground.ErrNotBuilt)
		return cfg, 2
	}
	return cfg, 0
}

// applyEnv sets every field from its TUPL_ variable, named after its YAML key.
func applyEnv(cfg *serveConfig) error {
	set := map[string]func(string) error{
		"datastore":     func(v string) error { cfg.Datastore = v; return nil },
		"listen":        func(v string) error { cfg.Listen = v; return nil },
		"admin_listen":  func(v string) error { cfg.AdminListen = v; return nil },
		"keys_file":     func(v string) error { cfg.KeysFile = v; return nil },
		"decision_log":  func(v string) error { cfg.DecisionLog = v; return nil },
		"log_format":    func(v string) error { cfg.LogFormat = v; return nil },
		"max_staleness": func(v string) (err error) { cfg.MaxStaleness, err = time.ParseDuration(v); return err },
		"expiry_sweep_interval": func(v string) (err error) {
			cfg.SweepInterval, err = time.ParseDuration(v)
			return err
		},
		"expiry_sweep_grace": func(v string) (err error) { cfg.SweepGrace, err = time.ParseDuration(v); return err },
		"insecure_no_auth": func(v string) (err error) {
			cfg.InsecureNoAuth, err = strconv.ParseBool(v)
			return err
		},
		"walk_cache_bytes": func(v string) (err error) {
			cfg.WalkCacheBytes, err = strconv.ParseInt(v, 10, 64)
			return err
		},
		"playground": func(v string) (err error) {
			cfg.Playground, err = strconv.ParseBool(v)
			return err
		},
		"cache_size":              intVar(&cfg.CacheSize),
		"max_depth":               intVar(&cfg.MaxDepth),
		"max_work":                intVar(&cfg.MaxWork),
		"max_bulk_check_items":    intVar(&cfg.MaxBulkCheck),
		"max_page_size":           intVar(&cfg.MaxPageSize),
		"max_body_bytes":          intVar(&cfg.MaxBodyBytes),
		"max_reply_bytes":         intVar(&cfg.MaxReplyBytes),
		"max_schema_bytes":        intVar(&cfg.MaxSchemaBytes),
		"max_write_updates":       intVar(&cfg.MaxWriteUpdates),
		"max_import_batch":        intVar(&cfg.MaxImportBatch),
		"allowed_sample_rate":     floatVar(&cfg.AllowedSample),
		"denied_sample_rate":      floatVar(&cfg.DeniedSample),
		"mismatch_log_per_second": floatVar(&cfg.MismatchLogRate),
	}
	for key, fn := range set {
		name := "TUPL_" + strings.ToUpper(key)
		if v, ok := os.LookupEnv(name); ok {
			if err := fn(v); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	return nil
}

func intVar(p *int) func(string) error {
	return func(v string) (err error) { *p, err = strconv.Atoi(v); return err }
}

func floatVar(p *float64) func(string) error {
	return func(v string) (err error) { *p, err = strconv.ParseFloat(v, 64); return err }
}

func applyFlag(cfg, f *serveConfig, name string) {
	switch name {
	case "datastore":
		cfg.Datastore = f.Datastore
	case "listen":
		cfg.Listen = f.Listen
	case "admin-listen":
		cfg.AdminListen = f.AdminListen
	case "keys-file":
		cfg.KeysFile = f.KeysFile
	case "insecure-no-auth":
		cfg.InsecureNoAuth = f.InsecureNoAuth
	case "max-staleness":
		cfg.MaxStaleness = f.MaxStaleness
	case "cache-size":
		cfg.CacheSize = f.CacheSize
	case "decision-log":
		cfg.DecisionLog = f.DecisionLog
	case "allowed-sample-rate":
		cfg.AllowedSample = f.AllowedSample
	case "denied-sample-rate":
		cfg.DeniedSample = f.DeniedSample
	case "mismatch-log-per-second":
		cfg.MismatchLogRate = f.MismatchLogRate
	case "playground":
		cfg.Playground = f.Playground
	case "walk-cache-bytes":
		cfg.WalkCacheBytes = f.WalkCacheBytes
	case "expiry-sweep-interval":
		cfg.SweepInterval = f.SweepInterval
	case "expiry-sweep-grace":
		cfg.SweepGrace = f.SweepGrace
	case "log-format":
		cfg.LogFormat = f.LogFormat
	case "max-depth":
		cfg.MaxDepth = f.MaxDepth
	case "max-work":
		cfg.MaxWork = f.MaxWork
	case "max-bulk-check-items":
		cfg.MaxBulkCheck = f.MaxBulkCheck
	case "max-page-size":
		cfg.MaxPageSize = f.MaxPageSize
	case "max-body-bytes":
		cfg.MaxBodyBytes = f.MaxBodyBytes
	case "max-reply-bytes":
		cfg.MaxReplyBytes = f.MaxReplyBytes
	case "max-schema-bytes":
		cfg.MaxSchemaBytes = f.MaxSchemaBytes
	case "max-write-updates":
		cfg.MaxWriteUpdates = f.MaxWriteUpdates
	case "max-import-batch":
		cfg.MaxImportBatch = f.MaxImportBatch
	case "stop-when-closed":
		cfg.StopWhenClosed = f.StopWhenClosed
	}
}

func openDatastore(ctx context.Context, spec string) (datastore.Datastore, error) {
	kind, arg, _ := strings.Cut(spec, ":")
	switch kind {
	case "memory":
		return memory.New(), nil
	case "sqlite":
		if arg == "" {
			return nil, errors.New("sqlite needs a path: --datastore sqlite:/var/lib/tupl/tupl.db")
		}
		return sqlite.Open(arg)
	case "postgres":
		if arg == "" {
			return nil, errors.New("postgres needs a DSN: --datastore 'postgres:host=... dbname=...'")
		}
		return postgres.Open(ctx, arg)
	case "mongo":
		if arg == "" {
			return nil, errors.New("mongo needs a URI naming a replica set: --datastore 'mongo:mongodb://host:27017/?replicaSet=rs0'")
		}
		return mongo.Open(ctx, arg)
	case "redis":
		if arg == "" {
			return nil, errors.New("redis needs a URL: --datastore redis:redis://host:6379/0")
		}
		return redis.Open(ctx, arg)
	}
	return nil, fmt.Errorf("unknown datastore %q: use memory, sqlite:<path>, postgres:<dsn>, mongo:<uri> or redis:<url>", spec)
}

func readKeys(path string) ([]server.Key, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var keys []server.Key
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, err := server.ParseKey(line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		keys = append(keys, k)
	}
	return keys, sc.Err()
}

func runServer(ctx context.Context, cfg serveConfig, log *slog.Logger, stderr io.Writer) error {
	ds, err := openDatastore(ctx, cfg.Datastore)
	if err != nil {
		return err
	}
	defer func() { _ = ds.Close() }()
	sc := server.Config{
		Datastore:            ds,
		AllowUnauthenticated: cfg.InsecureNoAuth,
		MaxStaleness:         cfg.MaxStaleness,
		CacheSize:            cfg.CacheSize,
		MaxDepth:             cfg.MaxDepth,
		MaxWork:              cfg.MaxWork,
		Logger:               log,
		AllowedSampleRate:    cfg.AllowedSample,
		DeniedSampleRate:     cfg.DeniedSample,
		MismatchLogPerSecond: cfg.MismatchLogRate,
		Playground:           cfg.Playground,
		WalkCacheBytes:       cfg.WalkCacheBytes,
		ExpirySweepInterval:  cfg.SweepInterval,
		ExpirySweepGrace:     cfg.SweepGrace,
		Limits: server.Limits{
			MaxBodyBytes: cfg.MaxBodyBytes, MaxReplyBytes: cfg.MaxReplyBytes, MaxSchemaBytes: cfg.MaxSchemaBytes,
			MaxBulkCheckItems: cfg.MaxBulkCheck, MaxPageSize: cfg.MaxPageSize,
			MaxWriteUpdates: cfg.MaxWriteUpdates, MaxImportBatch: cfg.MaxImportBatch,
		},
	}
	if cfg.KeysFile != "" {
		if sc.Keys, err = readKeys(cfg.KeysFile); err != nil {
			return err
		}
	}
	switch cfg.DecisionLog {
	case "":
	case "-":
		sc.Decisions = stderr
	default:
		f, err := os.OpenFile(cfg.DecisionLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		sc.Decisions = f
	}
	srv, err := server.New(ctx, sc)
	if err != nil {
		return err
	}
	if cfg.InsecureNoAuth {
		host, _, err := net.SplitHostPort(cfg.Listen)
		if err != nil || host != "localhost" && !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("--insecure-no-auth gives every caller admin scope, so it needs a loopback --listen address (127.0.0.1, ::1 or localhost), not %q", cfg.Listen)
		}
	}
	public, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	if tcp, ok := public.Addr().(*net.TCPAddr); cfg.InsecureNoAuth && (!ok || !tcp.IP.IsLoopback()) {
		_ = public.Close()
		return fmt.Errorf("--insecure-no-auth: %s is not a loopback address", public.Addr())
	}
	if cfg.InsecureNoAuth {
		log.Warn("authentication is off: every request gets admin scope; for local development only", "api", public.Addr().String())
	}
	admin, err := net.Listen("tcp", cfg.AdminListen)
	if err != nil {
		_ = public.Close()
		return err
	}
	log.Info("tupl serving", "api", "http://"+public.Addr().String(), "admin", "http://"+admin.Addr().String(),
		"datastore", strings.SplitN(cfg.Datastore, ":", 2)[0], "keys", len(sc.Keys))
	return srv.Serve(ctx, public, admin)
}

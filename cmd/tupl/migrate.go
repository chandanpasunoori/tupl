package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	zclient "github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/migrate"
)

const migrateUsage = `Usage:
  tupl replay [flags] RECORDS SOURCE
  tupl compare [flags] A B

replay checks another system's recorded decisions against tupl, and reports
where tupl would decide otherwise, grouped by cause. RECORDS has one decision
a line, "document:readme#view@user:alice allow" (or deny), or a JSON object
{"resource", "permission", "subject", "allowed"}; - reads stdin. A bad line
stops it.

compare lists every access two sources give and reports where they differ,
grouped by cause, such as the schema in use against a new one.

A source is "server" (the --server's schema and relationships, read at one
revision), a validation file (.yaml or .yml), or for compare, a listing of
all the access another system allows, one "resource#permission@subject" a
line, any other file.

Both run a control that must find differences, and fail when it doesn't. A
replay from a server checks a sample of records on the server too, and
fails when the server answers otherwise.

Exit status: 0 when nothing differs, 1 when something does, 2 when it
couldn't run, or a control or cross-check failed.

Flags:
  --server, --key     as for the other commands; the key needs read scope
  --json              the report as JSON
  --examples N        examples kept for each group (default 3)
  --cross-check N     replay from a server: records also checked there (default 100; 0 for none)
  --seed N            seed of the cross-check's draw (default 1)
  --b-schema FILE     compare: B's relationships under this schema
  --permission T#P    compare only this type#permission; repeat for more
  --quiet             compare: no progress lines on stderr
  -j N                compare: subjects compared at once (default: the number of CPUs)
  --now TIME          judge expirations at this RFC 3339 time (default: when the run starts);
                      a replay with --now needs --cross-check 0, since the server judges at its own time
`

// parseNow reads --now: empty for when the run starts.
func parseNow(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("--now %q: want an RFC 3339 time such as 2026-12-31T00:00:00Z", v)
	}
	return t, nil
}

// list is a flag that may be repeated.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func cmdReplay(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := newClient("replay", stdout, stderr)
	c.fs.Usage = func() { fmt.Fprint(stderr, migrateUsage) }
	asJSON := c.fs.Bool("json", false, "")
	examples := c.fs.Int("examples", 3, "")
	cross := c.fs.Int("cross-check", 100, "")
	seed := c.fs.Uint64("seed", 1, "")
	nowFlag := c.fs.String("now", "", "")
	pos, ok := c.parse(args)
	if !ok || len(pos) != 2 {
		fmt.Fprint(stderr, migrateUsage)
		return 2
	}
	now, err := parseNow(*nowFlag)
	if err != nil {
		return c.fail(err)
	}
	if !now.IsZero() && pos[1] == "server" && *cross != 0 {
		return c.fail(errors.New("--now and a cross-check on the server can't go together: the server judges expirations at its own time; add --cross-check 0"))
	}
	src, err := openSource(ctx, pos[1], c)
	if err != nil {
		return c.fail(err)
	}
	in, name := stdin, "stdin"
	if pos[0] != "-" {
		f, err := os.Open(pos[0])
		if err != nil {
			return c.fail(err)
		}
		defer func() { _ = f.Close() }()
		in, name = f, pos[0]
	}
	if *cross == 0 {
		*cross = -1
	}
	rep, err := migrate.Replay(ctx, src, migrate.ReadRecords(in), migrate.ReplayOptions{
		Name: name, Examples: *examples, CrossCheck: *cross, Seed: *seed, Now: now,
	})
	return finish(rep, err, *asJSON, stdout, stderr)
}

func cmdCompare(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newClient("compare", stdout, stderr)
	c.fs.Usage = func() { fmt.Fprint(stderr, migrateUsage) }
	asJSON := c.fs.Bool("json", false, "")
	examples := c.fs.Int("examples", 3, "")
	bSchema := c.fs.String("b-schema", "", "")
	quiet := c.fs.Bool("quiet", false, "")
	workers := c.fs.Int("j", 0, "")
	nowFlag := c.fs.String("now", "", "")
	var perms list
	c.fs.Var(&perms, "permission", "")
	pos, ok := c.parse(args)
	if !ok || len(pos) != 2 {
		fmt.Fprint(stderr, migrateUsage)
		return 2
	}
	now, err := parseNow(*nowFlag)
	if err != nil {
		return c.fail(err)
	}
	a, err := openSource(ctx, pos[0], c)
	if err != nil {
		return c.fail(err)
	}
	b, err := openSource(ctx, pos[1], c)
	if err != nil {
		return c.fail(err)
	}
	if *bSchema != "" {
		text, err := os.ReadFile(*bSchema)
		if err != nil {
			return c.fail(err)
		}
		if b, err = b.WithSchema(ctx, b.Name+" under "+*bSchema, string(text)); err != nil {
			return c.fail(err)
		}
	}
	o := migrate.CompareOptions{Permissions: perms, Examples: *examples, Workers: *workers, Now: now}
	if !*quiet {
		o.Progress = stderr
	}
	rep, err := migrate.Compare(ctx, a, b, o)
	return finish(rep, err, *asJSON, stdout, stderr)
}

// openSource opens "server", a validation file, or a listing.
func openSource(ctx context.Context, spec string, c *client) (*migrate.Source, error) {
	switch {
	case spec == "server":
		return migrate.FromServer(ctx, c.server, zclient.New(c.server, c.key))
	case strings.HasSuffix(spec, ".yaml"), strings.HasSuffix(spec, ".yml"):
		return migrate.FromFile(ctx, spec)
	}
	f, err := os.Open(spec)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return migrate.FromListing(spec, f)
}

// finish writes the report, if there is one, and returns the exit status.
func finish(rep *migrate.Report, err error, asJSON bool, stdout, stderr io.Writer) int {
	if rep != nil {
		write := rep.WriteText
		if asJSON {
			write = rep.WriteJSON
		}
		if werr := write(stdout); werr != nil && err == nil {
			err = werr
		}
	}
	switch {
	case err != nil:
		fmt.Fprintln(stderr, "tupl:", err)
		return 2
	case rep.Differ > 0 || rep.Errors > 0:
		return 1
	}
	return 0
}

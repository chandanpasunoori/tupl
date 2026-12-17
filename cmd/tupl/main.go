// Command tupl validates and formats tupl schemas and validation files.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/server"
	"github.com/chandanpasunoori/tupl/tuple"
	"github.com/chandanpasunoori/tupl/validation"
)

const usage = `tupl is a relationship-based access control server and toolkit.

Usage:
  tupl serve [flags]                                run the API server (tupl serve --help)
  tupl key new --scope <scope> --name <name>        make an API key and its config line
  tupl validate [--skip-expected] <file.yaml>...   run validation files: schema, relationships, assertions, expected relations
  tupl schema validate [--strict] <file>...        type-check schema files; --strict fails on warnings
  tupl schema fmt [-w] [--check] [<file>...]       format schema files (stdin when no file is given)
  tupl replay <records> <source>                   replay another system's decisions against tupl (tupl replay --help)
  tupl compare <a> <b>                             compare all the access two sources give (tupl compare --help)
  tupl playground [--addr host:port] [file.yaml]   serve the browser playground from this binary (built with make tupl)
  tupl version                                     print the version tupl was built at

Exit status: 0 when everything passes, 1 on any failure, 2 on bad usage.

` + clientUsage

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(ctx, args[1:], stderr)
	case "check":
		return cmdCheck(ctx, args[1:], stdout, stderr)
	case "expand":
		return cmdExpand(ctx, args[1:], stdout, stderr)
	case "lookup":
		return cmdLookup(ctx, args[1:], stdout, stderr)
	case "rel":
		return cmdRel(ctx, args[1:], stdin, stdout, stderr)
	case "key":
		if len(args) >= 2 && args[1] == "new" {
			return keyNew(args[2:], stdout, stderr)
		}
	case "validate":
		return validate(args[1:], stdout, stderr)
	case "replay":
		return cmdReplay(ctx, args[1:], stdin, stdout, stderr)
	case "playground":
		return cmdPlayground(ctx, args[1:], stdout, stderr)
	case "compare":
		return cmdCompare(ctx, args[1:], stdout, stderr)
	case "schema":
		if len(args) < 2 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		switch args[1] {
		case "validate":
			return schemaValidate(args[2:], stdout, stderr)
		case "fmt":
			return schemaFmt(args[2:], stdin, stdout, stderr)
		case "read", "write", "diff":
			return cmdSchemaRemote(ctx, args[1], args[2:], stdout, stderr)
		}
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, version())
		return 0
	}
	fmt.Fprintf(stderr, "tupl: unknown command %q\n\n%s", strings.Join(args, " "), usage)
	return 2
}

// parseAnywhere parses flags that may come before, between or after the
// positional arguments, and returns the positional ones. After "--" every
// argument is positional.
func parseAnywhere(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(pos, rest...), nil
		}
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

func flags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	return fs
}

func validate(args []string, stdout, stderr io.Writer) int {
	fs := flags("validate", stderr)
	skip := fs.Bool("skip-expected", false, "don't check the validation section (expected relations)")
	files, err := parseAnywhere(fs, args)
	if err != nil {
		return 2
	}
	if len(files) == 0 {
		fmt.Fprintln(stderr, "tupl validate: no files given")
		return 2
	}
	status := 0
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(stderr, err)
			status = 1
			continue
		}
		f, err := validation.Parse(path, data)
		if err != nil {
			fmt.Fprintln(stdout, err)
			status = 1
			continue
		}
		res, err := validation.Run(context.Background(), f, validation.Options{SkipExpected: *skip})
		if err != nil {
			fmt.Fprintln(stderr, err)
			status = 1
			continue
		}
		for _, w := range res.Warnings {
			fmt.Fprintln(stdout, "warning: "+w.String())
		}
		for _, p := range res.Failures {
			fmt.Fprintln(stdout, p)
			if p.Detail != "" {
				for line := range strings.Lines(p.Detail) {
					fmt.Fprint(stdout, "    "+line)
				}
			}
		}
		if len(res.Failures) > 0 {
			fmt.Fprintf(stdout, "FAIL %s: %s\n", path, plural(len(res.Failures), "problem"))
			status = 1
			continue
		}
		fmt.Fprintf(stdout, "ok   %s: %d definitions, %d relationships, %d assertions, %d expected relations\n", path, res.Definitions, res.Relationships, res.Assertions, res.Expected)
	}
	return status
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func schemaValidate(args []string, stdout, stderr io.Writer) int {
	fs := flags("schema validate", stderr)
	strict := fs.Bool("strict", false, "fail on warnings")
	files, err := parseAnywhere(fs, args)
	if err != nil {
		return 2
	}
	if len(files) == 0 {
		fmt.Fprintln(stderr, "tupl schema validate: no files given")
		return 2
	}
	status := 0
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(stderr, err)
			status = 1
			continue
		}
		s, err := schema.Load(string(data))
		if err != nil {
			printSchemaErrors(stdout, path, err)
			status = 1
			continue
		}
		for _, w := range s.Warnings {
			fmt.Fprintf(stdout, "%s:%s: warning: %s\n", path, w.Pos, w.Msg)
		}
		if *strict && len(s.Warnings) > 0 {
			fmt.Fprintf(stdout, "FAIL %s: %s\n", path, plural(len(s.Warnings), "warning"))
			status = 1
			continue
		}
		fmt.Fprintf(stdout, "ok   %s: %d definitions\n", path, len(s.File.Definitions))
	}
	return status
}

func printSchemaErrors(w io.Writer, path string, err error) {
	var es schema.Errors
	var e *schema.Error
	switch {
	case errors.As(err, &es):
		for _, x := range es {
			fmt.Fprintf(w, "%s:%s\n", path, x)
		}
	case errors.As(err, &e):
		fmt.Fprintf(w, "%s:%s\n", path, e)
	default:
		fmt.Fprintf(w, "%s: %v\n", path, err)
	}
}

func schemaFmt(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flags("schema fmt", stderr)
	write := fs.Bool("w", false, "write the result back to each file")
	check := fs.Bool("check", false, "list files that aren't formatted and fail if there are any")
	files, err := parseAnywhere(fs, args)
	if err != nil {
		return 2
	}
	if len(files) == 0 {
		if *write || *check {
			fmt.Fprintln(stderr, "tupl schema fmt: -w and --check need files")
			return 2
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		f, err := schema.Parse(string(data))
		if err != nil {
			printSchemaErrors(stderr, "<stdin>", err)
			return 1
		}
		fmt.Fprint(stdout, schema.Format(f))
		return 0
	}
	status := 0
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(stderr, err)
			status = 1
			continue
		}
		f, err := schema.Parse(string(data))
		if err != nil {
			printSchemaErrors(stderr, path, err)
			status = 1
			continue
		}
		out := schema.Format(f)
		switch {
		case *check:
			if out != string(data) {
				fmt.Fprintln(stdout, path)
				status = 1
			}
		case *write:
			if out != string(data) {
				if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
					fmt.Fprintln(stderr, err)
					status = 1
				}
			}
		default:
			fmt.Fprint(stdout, out)
		}
	}
	return status
}

func keyNew(args []string, stdout, stderr io.Writer) int {
	fs := flags("key new", stderr)
	scopeName := fs.String("scope", "", "check, read, write or admin")
	name := fs.String("name", "", "a name for the key, shown in logs")
	if pos, err := parseAnywhere(fs, args); err != nil || len(pos) > 0 {
		return 2
	}
	scope, err := server.ParseScope(*scopeName)
	if err != nil || !tuple.IsName(strings.ReplaceAll(*name, "-", "_")) {
		fmt.Fprintln(stderr, "tupl key new: give --scope check|read|write|admin and a --name of lowercase letters, digits, - and _")
		return 2
	}
	secret, line := server.NewKey(*name, scope)
	fmt.Fprintf(stdout, "key (shown once; give it to the client and keep it secret):\n  %s\n", secret)
	fmt.Fprintf(stdout, "keys file line (the server keeps only this hash):\n  %s\n", line)
	return 0
}

// version says what tupl was built at: the module version go install
// records, and the commit when it was built from a checkout, with the Go
// version.
func version() string {
	out := "tupl"
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return out + " (no build information) " + runtime.Version()
	}
	out += " " + info.Main.Version
	var rev, at string
	modified := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.time":
			at = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev != "" {
		out += " (commit " + rev[:min(12, len(rev))]
		if at != "" {
			out += ", " + at
		}
		if modified {
			out += ", with uncommitted changes"
		}
		out += ")"
	}
	return out + " " + runtime.Version()
}

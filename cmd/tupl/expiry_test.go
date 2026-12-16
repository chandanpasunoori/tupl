package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zclient "github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/server"
)

const expirySchema = `use expiration
definition user {}
definition document {
  relation viewer: user | user with expiration
}
`

// An expiration survives write, read, export and an import into another
// server, to the microsecond.
func TestExpirationRoundTrip(t *testing.T) {
	ctx := context.Background()
	serve := func() string {
		srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		if _, err := zclient.New(ts.URL, "").WriteSchema(ctx, expirySchema); err != nil {
			t.Fatal(err)
		}
		return ts.URL
	}
	a, b := serve(), serve()
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Add(123456 * time.Microsecond).Format(time.RFC3339Nano)
	rels := "document:d#viewer@user:ann\ndocument:d#viewer@user:bob[expiration:" + at + "]\n"
	if code, out, errOut := runTupl("rel", "write", "--server", a, "document:d#viewer@user:ann", "document:d#viewer@user:bob[expiration:"+at+"]"); code != 0 {
		t.Fatalf("rel write: %d %s %s", code, out, errOut)
	}
	for _, cmd := range [][]string{{"rel", "read", "document"}, {"rel", "export"}} {
		code, out, errOut := runTupl(append(cmd, "--server", a)...)
		if code != 0 || out != rels {
			t.Fatalf("%v: %d %q %s; want %q", cmd, code, out, errOut, rels)
		}
	}
	file := filepath.Join(t.TempDir(), "export.txt")
	if err := os.WriteFile(file, []byte(rels), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runTupl("rel", "import", file, "--server", b, "--quiet"); code != 0 {
		t.Fatalf("rel import: %d %s %s", code, out, errOut)
	}
	if code, out, _ := runTupl("rel", "export", "--server", b); code != 0 || out != rels {
		t.Fatalf("export after import: %d %q, want %q", code, out, rels)
	}
	// One that has passed is refused.
	code, _, errOut := runTupl("rel", "write", "--server", a, "document:d#viewer@user:cy[expiration:2020-01-01T00:00:00Z]")
	if code == 0 || !strings.Contains(errOut, "has already passed") {
		t.Fatalf("a past expiration: exit %d, %s", code, errOut)
	}
}

package tupl_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/tuple"
)

// raceStore runs before, once, ahead of the first schema write that expects
// a head: a write landing between the engine's read for orphans and its
// schema write.
type raceStore struct {
	datastore.Datastore
	before    func()
	sawIfHead int
}

func (s *raceStore) WriteSchema(ctx context.Context, w datastore.SchemaWrite) (datastore.Revision, error) {
	if w.IfHead != 0 {
		s.sawIfHead++
		if s.before != nil {
			f := s.before
			s.before = nil
			f()
		}
	}
	return s.Datastore.WriteSchema(ctx, w)
}

// A change that strands one form of a subject is checked by reading, not by
// a precondition: a relationship of that form written in between moves the
// head, and the engine reads again and refuses.
func TestSchemaOrphansRace(t *testing.T) {
	ctx := context.Background()
	const base = `caveat on_net(user_ip ipaddress, cidr string) { user_ip.in_cidr(cidr) }
definition user {}
definition doc {
	relation reader: user | user with on_net
}`
	const next = `caveat on_net(user_ip ipaddress, cidr string) { user_ip.in_cidr(cidr) }
definition user {}
definition doc {
	relation reader: user
}`
	for _, slip := range []bool{true, false} {
		ds := &raceStore{Datastore: memory.New()}
		z := tupl.New(ds)
		if _, err := z.WriteSchema(ctx, base); err != nil {
			t.Fatal(err)
		}
		if _, err := z.Grant(ctx, tuple.MustParse("doc:1#reader@user:a")); err != nil {
			t.Fatal(err)
		}
		if slip {
			ds.before = func() {
				if _, err := z.Grant(ctx, tuple.MustParse(`doc:2#reader@user:b[on_net:{"cidr":"10.0.0.0/8"}]`)); err != nil {
					t.Error(err)
				}
			}
		}
		_, err := z.WriteSchema(ctx, next)
		var oe *tupl.OrphanError
		switch {
		case ds.sawIfHead == 0:
			t.Fatalf("slip %v: the schema write didn't expect a head", slip)
		case slip && (!errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].Count != 1 || !oe.Orphans[0].Broad):
			t.Fatalf("a caveated reader slipped in: %v, want it refused as one broad orphan", err)
		case !slip && err != nil:
			t.Fatalf("nothing stranded, the plain reader allowed: %v", err)
		}
	}
}

// What has expired strands nothing: a schema change that drops the form of
// an expired relationship, and only that, goes through.
func TestSchemaOrphansExpired(t *testing.T) {
	ctx := context.Background()
	z := tupl.New(memory.New())
	if _, err := z.WriteSchema(ctx, "use expiration\ndefinition user {}\ndefinition doc {\n\trelation reader: user | user with expiration\n}"); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Grant(ctx, tuple.MustParse("doc:1#reader@user:a"), tuple.MustParse("doc:1#reader@user:c[expiration:2099-01-01T00:00:00Z]")); err != nil {
		t.Fatal(err)
	}
	next := "use expiration\ndefinition user {}\ndefinition doc {\n\trelation reader: user\n}"
	if res, err := z.WriteSchema(ctx, next, tupl.DryRun()); err != nil || len(res.Orphans) != 1 {
		t.Fatalf("before it expires: %v, %v; want c stranded", res, err)
	}
	later := tupl.WithNow(ctx, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
	if _, err := z.WriteSchema(later, next); err != nil {
		t.Fatalf("after c expired: %v, want the change written", err)
	}
}

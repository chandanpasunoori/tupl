package eval

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"testing"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// batchCounter is a store's reader that reads for several filters at once,
// and records each read.
type batchCounter struct {
	datastore.Reader
	reads []string
}

func (b *batchCounter) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	b.reads = append(b.reads, "query "+f.String())
	return b.Reader.Query(ctx, f, p)
}

func (b *batchCounter) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	b.reads = append(b.reads, fmt.Sprintf("%d filters on %s:%s#%s", len(fs), fs[0].ResourceType, fs[0].ResourceID, fs[0].Relation))
	return datastore.QueryOneByOne(ctx, b.Reader, fs)
}

// A check reads each relation it visits once, asking for the subject, its
// type's wildcard and each subject set together; an arrow reads its
// relation once.
func TestCheckBatchesAReadsOfARelation(t *testing.T) {
	e := newEnv(t, `definition user {}
definition team {
  relation member: user | team#member
}
definition folder {
  relation viewer: user
}
definition document {
  relation parent: folder
  relation viewer: user | user:* | team#member
  permission view = viewer + parent->viewer
}`, "document:d#viewer@team:t#member", "team:t#member@team:u#member", "team:u#member@user:bob", "document:d#parent@folder:f")
	for _, c := range []struct {
		check string
		want  Result
		reads []string
	}{
		{"document:d#view@user:bob", Allowed, []string{
			"3 filters on document:d#viewer", "2 filters on team:t#member", "2 filters on team:u#member",
		}},
		{"document:d#view@user:alice", Denied, []string{
			"3 filters on document:d#viewer", "2 filters on team:t#member", "2 filters on team:u#member",
			"query {resource_type=document resource_id=d relation=parent}",
			// The folder's viewer has one type, so one filter: a plain query.
			"query {resource_type=folder resource_id=f relation=viewer subject_type=user subject_id=alice subject_relation=none}",
		}},
		// A subject set has no wildcard to look for.
		{"document:d#view@team:u#member", Allowed, []string{
			"2 filters on document:d#viewer", "2 filters on team:t#member",
		}},
	} {
		b := &batchCounter{Reader: e.ds.At(e.head())}
		got, err := New(e.schema, b, e.opts).Check(context.Background(), req(c.check))
		if err != nil || got != c.want {
			t.Fatalf("%s: %v, %v, want %v", c.check, got, err, c.want)
		}
		if !slices.Equal(b.reads, c.reads) {
			t.Errorf("%s read\n %q\nwant\n %q", c.check, b.reads, c.reads)
		}
	}
}

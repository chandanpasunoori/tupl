package tupl_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
)

// An Engine reports each check that carries another system's decision, from
// Check, CheckAll, Explain and its views, and only those.
func TestComparisons(t *testing.T) {
	ctx := context.Background()
	var got []string
	z := tupl.New(memory.New(), tupl.WithComparisons(func(ctx context.Context, c tupl.Comparison) {
		cause, exp, err := c.Cause(ctx)
		if (err == nil) != (exp != nil) {
			t.Errorf("%v: explanation %v with error %v", c.Request, exp, err)
		}
		got = append(got, fmt.Sprintf("%s %s tupl=%v cause=%q err=%v", c.Request, c.Outcome, c.Allowed, cause, c.Err != nil))
	}))
	if _, err := z.WriteSchema(ctx, docsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Grant(ctx, tupl.User("ann").As("owner").On("folder", "f")); err != nil {
		t.Fatal(err)
	}
	ann := tupl.User("ann").Can("view").On("folder", "f")
	bob := tupl.User("bob").Can("view").On("folder", "f")
	if _, err := z.Check(ctx, ann.ComparedWith(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Check(ctx, ann); err != nil {
		t.Fatal(err)
	}
	if _, err := z.CheckAll(ctx, ann.ComparedWith(true), bob.ComparedWith(true), bob); err != nil {
		t.Fatal(err)
	}
	if _, _, err := z.Explain(ctx, bob.ComparedWith(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Using(tupl.Full()).Check(ctx, bob.ComparedWith(true)); err != nil {
		t.Fatal(err)
	}
	nope := tupl.User("ann").Can("nope").On("folder", "f")
	if _, err := z.Check(ctx, nope.ComparedWith(true)); err == nil {
		t.Fatal("an unknown permission was checked")
	}
	// Every item is reported, those after a failing one included, and the
	// failure is still returned.
	if _, err := z.CheckAll(ctx, ann.ComparedWith(true), nope.ComparedWith(true), bob.ComparedWith(false)); err == nil {
		t.Fatal("CheckAll with an unknown permission succeeded")
	}
	want := []string{
		`folder:f#view@user:ann tupl_allows tupl=true cause="via folder#owner@user" err=false`,
		`folder:f#view@user:ann agree tupl=true cause="via folder#owner@user" err=false`,
		`folder:f#view@user:bob tupl_denies tupl=false cause="unknown_subject" err=false`,
		`folder:f#view@user:bob agree tupl=false cause="unknown_subject" err=false`,
		`folder:f#view@user:bob tupl_denies tupl=false cause="unknown_subject" err=false`,
		`folder:f#nope@user:ann error tupl=false cause="" err=true`,
		`folder:f#view@user:ann agree tupl=true cause="via folder#owner@user" err=false`,
		`folder:f#nope@user:ann error tupl=false cause="" err=true`,
		`folder:f#view@user:bob agree tupl=false cause="unknown_subject" err=false`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("comparisons:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCompareOutcome(t *testing.T) {
	for _, c := range []struct {
		allowed, legacy bool
		err             error
		want            tupl.Outcome
	}{
		{true, true, nil, tupl.Agree},
		{false, false, nil, tupl.Agree},
		{true, false, nil, tupl.TuplAllows},
		{false, true, nil, tupl.TuplDenies},
		{false, true, context.Canceled, tupl.Errored},
		{false, false, context.Canceled, tupl.Errored},
	} {
		if got := tupl.CompareOutcome(c.allowed, c.err, c.legacy); got != c.want {
			t.Errorf("tupl %v, legacy %v, error %v: %s, want %s", c.allowed, c.legacy, c.err, got, c.want)
		}
	}
}

package tupl_test

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
)

func TestTokenRoundTrip(t *testing.T) {
	tok := tupl.NewTokens("store-a").Encode(42)
	if rev, err := tupl.NewTokens("store-a").Decode(tok); err != nil || rev != 42 {
		t.Fatalf("decoded %d, %v; want 42", rev, err)
	}
	if _, err := tupl.NewTokens("store-b").Decode(tok); !errors.Is(err, tupl.ErrBadToken) {
		t.Fatalf("another store's token: %v; want ErrBadToken", err)
	}
	// The same store and revision with another version byte is refused,
	// not misread.
	b, err := base64.RawURLEncoding.DecodeString(string(tok))
	if err != nil {
		t.Fatal(err)
	}
	b[0] = 2
	if _, err := tupl.NewTokens("store-a").Decode(tupl.Token(base64.RawURLEncoding.EncodeToString(b))); !errors.Is(err, tupl.ErrBadToken) {
		t.Fatalf("a version 2 token: %v; want ErrBadToken", err)
	}
	for _, bad := range []tupl.Token{"", "not-a-token", tupl.Token(base64.RawURLEncoding.EncodeToString(b[:16]))} {
		if _, err := tupl.NewTokens("store-a").Decode(bad); !errors.Is(err, tupl.ErrBadToken) {
			t.Fatalf("%q: %v; want ErrBadToken", bad, err)
		}
	}
}

// A token past the head, which this store can't have issued, is refused for
// AtLeast and Exact alike.
func TestEngineRefusesFutureTokens(t *testing.T) {
	ctx := t.Context()
	ds := memory.New()
	z := tupl.New(ds)
	if _, err := z.WriteSchema(ctx, "definition user {}\ndefinition doc { relation viewer: user }"); err != nil {
		t.Fatal(err)
	}
	id, err := ds.ID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	head, err := ds.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	future := tupl.NewTokens(id).Encode(head + 100)
	check := tupl.User("a").Can("viewer").On("doc", "1")
	for name, c := range map[string]tupl.Consistency{"at least": tupl.AtLeast(future), "exact": tupl.Exact(future)} {
		_, err := z.Using(c).Check(ctx, check)
		if !errors.Is(err, tupl.ErrFutureToken) || tupl.ReasonOf(err) != "future_token" || tupl.CodeOf(err) != tupl.CodeFailedPrecondition {
			t.Errorf("%s a future token: %v; want future_token", name, err)
		}
	}
	// The head itself is fine.
	if _, err := z.Using(tupl.Exact(tupl.NewTokens(id).Encode(head))).Check(ctx, check); err != nil {
		t.Errorf("exact at the head: %v", err)
	}
}

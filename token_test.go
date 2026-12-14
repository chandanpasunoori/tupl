package zbar_test

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore/memory"
)

func TestTokenRoundTrip(t *testing.T) {
	tok := zbar.NewTokens("store-a").Encode(42)
	if rev, err := zbar.NewTokens("store-a").Decode(tok); err != nil || rev != 42 {
		t.Fatalf("decoded %d, %v; want 42", rev, err)
	}
	if _, err := zbar.NewTokens("store-b").Decode(tok); !errors.Is(err, zbar.ErrBadToken) {
		t.Fatalf("another store's token: %v; want ErrBadToken", err)
	}
	// The same store and revision with another version byte is refused,
	// not misread.
	b, err := base64.RawURLEncoding.DecodeString(string(tok))
	if err != nil {
		t.Fatal(err)
	}
	b[0] = 2
	if _, err := zbar.NewTokens("store-a").Decode(zbar.Token(base64.RawURLEncoding.EncodeToString(b))); !errors.Is(err, zbar.ErrBadToken) {
		t.Fatalf("a version 2 token: %v; want ErrBadToken", err)
	}
	for _, bad := range []zbar.Token{"", "not-a-token", zbar.Token(base64.RawURLEncoding.EncodeToString(b[:16]))} {
		if _, err := zbar.NewTokens("store-a").Decode(bad); !errors.Is(err, zbar.ErrBadToken) {
			t.Fatalf("%q: %v; want ErrBadToken", bad, err)
		}
	}
}

// A token past the head, which this store can't have issued, is refused for
// AtLeast and Exact alike.
func TestEngineRefusesFutureTokens(t *testing.T) {
	ctx := t.Context()
	ds := memory.New()
	z := zbar.New(ds)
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
	future := zbar.NewTokens(id).Encode(head + 100)
	check := zbar.User("a").Can("viewer").On("doc", "1")
	for name, c := range map[string]zbar.Consistency{"at least": zbar.AtLeast(future), "exact": zbar.Exact(future)} {
		_, err := z.Using(c).Check(ctx, check)
		if !errors.Is(err, zbar.ErrFutureToken) || zbar.ReasonOf(err) != "future_token" || zbar.CodeOf(err) != zbar.CodeFailedPrecondition {
			t.Errorf("%s a future token: %v; want future_token", name, err)
		}
	}
	// The head itself is fine.
	if _, err := z.Using(zbar.Exact(zbar.NewTokens(id).Encode(head))).Check(ctx, check); err != nil {
		t.Errorf("exact at the head: %v", err)
	}
}

package server

import (
	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
)

// tokens are the root package's, as plain strings for the messages.
type tokens struct{ tupl.Tokens }

func newTokens(storeID string) tokens { return tokens{tupl.NewTokens(storeID)} }

func (t tokens) encode(rev datastore.Revision) string { return string(t.Encode(rev)) }

func (t tokens) decode(s string) (datastore.Revision, error) { return t.Decode(tupl.Token(s)) }

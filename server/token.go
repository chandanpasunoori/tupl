package server

import (
	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
)

// tokens are the root package's, as plain strings for the messages.
type tokens struct{ zbar.Tokens }

func newTokens(storeID string) tokens { return tokens{zbar.NewTokens(storeID)} }

func (t tokens) encode(rev datastore.Revision) string { return string(t.Encode(rev)) }

func (t tokens) decode(s string) (datastore.Revision, error) { return t.Decode(zbar.Token(s)) }

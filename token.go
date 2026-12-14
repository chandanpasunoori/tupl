package zbar

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
)

// Token is an opaque revision token: what a write returns and what a read
// can ask to be at least as fresh as. The embedded engine and the server
// make the same tokens for the same store.
type Token string

// A token is base64url(version, revision, store), where store is the first
// 8 bytes of the SHA-256 of the datastore's id. A token from another store
// is refused, never misread.
const tokenVersion = 1

// Tokens turns one store's revisions into tokens and back.
type Tokens struct {
	store [8]byte
}

// NewTokens returns the tokens of the store with this id.
func NewTokens(storeID string) Tokens {
	sum := sha256.Sum256([]byte(storeID))
	var t Tokens
	copy(t.store[:], sum[:8])
	return t
}

// Encode returns the token of rev.
func (t Tokens) Encode(rev Revision) Token {
	var b [17]byte
	b[0] = tokenVersion
	binary.BigEndian.PutUint64(b[1:9], uint64(rev))
	copy(b[9:], t.store[:])
	return Token(base64.RawURLEncoding.EncodeToString(b[:]))
}

// ErrBadToken is returned for a token that is malformed or from another
// store.
var ErrBadToken = errors.New("invalid revision token")

// ErrFutureToken is returned for a token newer than the store's head.
var ErrFutureToken = errors.New("revision token is newer than the store's head")

// Decode returns the revision of tok.
func (t Tokens) Decode(tok Token) (Revision, error) {
	b, err := base64.RawURLEncoding.DecodeString(string(tok))
	if err != nil || len(b) != 17 || b[0] != tokenVersion {
		return 0, fmt.Errorf("%w %q", ErrBadToken, tok)
	}
	if [8]byte(b[9:]) != t.store {
		return 0, fmt.Errorf("%w %q: it is from another store", ErrBadToken, tok)
	}
	return Revision(binary.BigEndian.Uint64(b[1:9])), nil
}

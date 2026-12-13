package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"

	"example.com/zbar/datastore"
)

// A revision token is base64url(version, revision, store), where store is
// the first 8 bytes of the SHA-256 of the datastore's id. A token from another
// store is refused, never misread.
const tokenVersion = 1

type tokens struct {
	store [8]byte
}

func newTokens(storeID string) tokens {
	sum := sha256.Sum256([]byte(storeID))
	var t tokens
	copy(t.store[:], sum[:8])
	return t
}

func (t tokens) encode(rev datastore.Revision) string {
	var b [17]byte
	b[0] = tokenVersion
	binary.BigEndian.PutUint64(b[1:9], uint64(rev))
	copy(b[9:], t.store[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

var errBadToken = errors.New("invalid revision token")

func (t tokens) decode(s string) (datastore.Revision, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) != 17 || b[0] != tokenVersion {
		return 0, fmt.Errorf("%w %q", errBadToken, s)
	}
	if [8]byte(b[9:]) != t.store {
		return 0, fmt.Errorf("%w %q: it is from another store", errBadToken, s)
	}
	return datastore.Revision(binary.BigEndian.Uint64(b[1:9])), nil
}

package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/zbar/gen/zbar/v1/zbarv1connect"
)

// Scope is what an API key may do. Each scope includes the ones below it.
type Scope int

const (
	ScopeCheck Scope = iota + 1
	ScopeRead
	ScopeWrite
	ScopeAdmin
)

var scopeNames = map[Scope]string{ScopeCheck: "check", ScopeRead: "read", ScopeWrite: "write", ScopeAdmin: "admin"}

func (s Scope) String() string { return scopeNames[s] }

// ParseScope parses check, read, write or admin.
func ParseScope(name string) (Scope, error) {
	for s, n := range scopeNames {
		if n == name {
			return s, nil
		}
	}
	return 0, fmt.Errorf("unknown scope %q: use check, read, write or admin", name)
}

// procedureScopes is the scope each procedure needs. A procedure missing from
// it needs admin.
var procedureScopes = map[string]Scope{
	zbarv1connect.PermissionsServiceCheckProcedure:                 ScopeCheck,
	zbarv1connect.PermissionsServiceBulkCheckProcedure:             ScopeCheck,
	zbarv1connect.PermissionsServiceExpandProcedure:                ScopeRead,
	zbarv1connect.PermissionsServiceLookupResourcesProcedure:       ScopeRead,
	zbarv1connect.PermissionsServiceLookupSubjectsProcedure:        ScopeRead,
	zbarv1connect.RelationshipsServiceReadRelationshipsProcedure:   ScopeRead,
	zbarv1connect.RelationshipsServiceExportRelationshipsProcedure: ScopeRead,
	zbarv1connect.SchemaServiceReadSchemaProcedure:                 ScopeRead,
	zbarv1connect.SchemaServiceValidateSchemaProcedure:             ScopeRead,
	zbarv1connect.SchemaServiceDiffSchemaProcedure:                 ScopeRead,
	zbarv1connect.WatchServiceWatchProcedure:                       ScopeRead,
	zbarv1connect.RelationshipsServiceWriteRelationshipsProcedure:  ScopeWrite,
	zbarv1connect.RelationshipsServiceDeleteRelationshipsProcedure: ScopeAdmin,
	zbarv1connect.RelationshipsServiceImportRelationshipsProcedure: ScopeAdmin,
	zbarv1connect.SchemaServiceWriteSchemaProcedure:                ScopeAdmin,
}

// Key is an API key as the config holds it: the SHA-256 of the secret, never
// the secret itself.
type Key struct {
	Name  string
	Hash  [32]byte
	Scope Scope
}

const keyPrefix = "zbar_"

// NewKey makes a random secret and its config line. Print the secret once.
func NewKey(name string, scope Scope) (secret, line string) {
	secret = keyPrefix + rand.Text()
	sum := sha256.Sum256([]byte(secret))
	return secret, fmt.Sprintf("sha256:%s %s %s", hex.EncodeToString(sum[:]), scope, name)
}

// ParseKey parses a config line: sha256:<hex> <scope> <name>.
func ParseKey(line string) (Key, error) {
	f := strings.Fields(line)
	if len(f) != 3 || !strings.HasPrefix(f[0], "sha256:") {
		return Key{}, fmt.Errorf("key line must be \"sha256:<hex> <scope> <name>\"")
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(f[0], "sha256:"))
	if err != nil || len(raw) != 32 {
		return Key{}, fmt.Errorf("key %q: the hash must be 64 hex characters", f[2])
	}
	scope, err := ParseScope(f[1])
	if err != nil {
		return Key{}, fmt.Errorf("key %q: %w", f[2], err)
	}
	return Key{Name: f[2], Hash: [32]byte(raw), Scope: scope}, nil
}

type authKey struct{}

// keyOf returns the key that made the request.
func keyOf(ctx context.Context) *Key {
	k, _ := ctx.Value(authKey{}).(*Key)
	return k
}

// keyFrom returns the name of the key that made the request.
func keyFrom(ctx context.Context) string {
	if k := keyOf(ctx); k != nil {
		return k.Name
	}
	return ""
}

// authenticate finds the key matching the bearer token, comparing against
// every configured hash in constant time.
func (s *Server) authenticate(h http.Header) (*Key, error) {
	if s.cfg.AllowUnauthenticated {
		return &Key{Name: "unauthenticated", Scope: ScopeAdmin}, nil
	}
	token, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("missing API key: send Authorization: Bearer <key>"))
	}
	sum := sha256.Sum256([]byte(token))
	var found *Key
	for i := range s.cfg.Keys {
		if subtle.ConstantTimeCompare(sum[:], s.cfg.Keys[i].Hash[:]) == 1 {
			found = &s.cfg.Keys[i]
		}
	}
	if found == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("unknown API key"))
	}
	return found, nil
}

func (s *Server) authorize(ctx context.Context, procedure string, h http.Header) (context.Context, error) {
	key, err := s.authenticate(h)
	if err != nil {
		return ctx, err
	}
	need, ok := procedureScopes[procedure]
	if !ok {
		need = ScopeAdmin
	}
	if key.Scope < need {
		return ctx, connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("key %q has scope %s; %s needs %s", key.Name, key.Scope, procedure, need))
	}
	return context.WithValue(ctx, authKey{}, key), nil
}

// interceptor authenticates and authorizes every call.
type interceptor struct{ s *Server }

func (i interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, err := i.s.authorize(ctx, req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (i interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := i.s.authorize(ctx, conn.Spec().Procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}

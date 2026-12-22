package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"indyzai/finance/internal/platform/authsvc"
)

// Tenant is one of the user's organizations and their role in it.
type Tenant struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// Session is a validated auth-service session.
type Session struct {
	User    string
	Tenants []Tenant
}

// ErrUnauthenticated is a missing, expired or revoked access token.
var ErrUnauthenticated = errors.New("invalid token")

// Authenticator validates an auth access token.
type Authenticator interface {
	Session(ctx context.Context, token string) (Session, error)
}

// DefaultRoles may use the finance API: it shows the whole books, so cashiers and plain members may not.
var DefaultRoles = []string{"OWNER", "ADMIN", "SUPER_ADMIN", "TENANT_ADMIN", "MANAGER", "ACCOUNTANT", "FINANCE_ADMIN", "FINANCE_MANAGER"}

func normalizeRole(role string) string {
	return strings.NewReplacer(" ", "_", "-", "_").Replace(strings.ToUpper(strings.TrimSpace(role)))
}

// Roles parses a comma list (FINANCE_ROLES); empty means DefaultRoles.
func Roles(list string) []string {
	out := []string{}
	for _, r := range strings.Split(list, ",") {
		if r = normalizeRole(r); r != "" {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return DefaultRoles
	}
	return out
}

func allowed(t Tenant, roles []string) bool { return slices.Contains(roles, normalizeRole(t.Role)) }

const (
	sessionTTL      = 15 * time.Second
	sessionCacheMax = 1024
)

type cached struct {
	session Session
	until   time.Time
}

type grpcAuth struct {
	client authsvc.SessionServiceClient
	mu     sync.Mutex
	cache  map[[32]byte]cached
}

// NewAuth validates tokens with the auth service's gRPC ValidateSession. The connection is lazy, so a
// stopped auth service never blocks startup.
func NewAuth(addr string) (Authenticator, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	return &grpcAuth{client: authsvc.NewSessionServiceClient(conn), cache: map[[32]byte]cached{}}, nil
}

func (a *grpcAuth) Session(ctx context.Context, token string) (Session, error) {
	key := sha256.Sum256([]byte(token))
	a.mu.Lock()
	c, ok := a.cache[key]
	a.mu.Unlock()
	if ok && time.Now().Before(c.until) {
		return c.session, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	res, err := a.client.ValidateSession(ctx, &authsvc.ValidateSessionRequest{AccessToken: token})
	if code := status.Code(err); code == codes.Unauthenticated || code == codes.InvalidArgument {
		return Session{}, ErrUnauthenticated
	}
	if err != nil {
		return Session{}, err
	}
	if !res.Valid || res.UserId == "" {
		return Session{}, ErrUnauthenticated
	}
	s := Session{User: res.UserId}
	for _, t := range res.Tenants {
		if t.Id != "" {
			s.Tenants = append(s.Tenants, Tenant{ID: t.Id, Name: t.Name, Role: t.Role})
		}
	}
	a.mu.Lock()
	if len(a.cache) >= sessionCacheMax {
		a.cache = map[[32]byte]cached{}
	}
	a.cache[key] = cached{session: s, until: time.Now().Add(sessionTTL)}
	a.mu.Unlock()
	return s, nil
}

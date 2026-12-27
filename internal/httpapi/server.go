// Package httpapi is the finance REST API. Callers send an auth-service access token and name the
// organization in X-Tenant-Id.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"indyzai/finance/internal/ledger"
	"indyzai/finance/internal/platform/accesslog"
)

// Server serves the API.
type Server struct {
	Auth         Authenticator
	Entitlements Entitlements
	Ledger       *ledger.Ledger
	Roles        []string
	Origins      []string
	Ping         func(context.Context) error
}

type actorKey struct{}

func actor(r *http.Request) ledger.Actor {
	a, _ := r.Context().Value(actorKey{}).(ledger.Actor)
	return a
}

// logged records a successful change that the ledger does not record itself.
func (s *Server) logged(r *http.Request, o ledger.Organization, action, entity, id string, v any, err error) (any, error) {
	if err == nil && s.Ledger.Keys != nil {
		err = s.Ledger.Record(r.Context(), o, actor(r), action, entity, id, v)
	}
	return v, err
}

// body decodes the request into a T.
func body[T any](r *http.Request) (T, error) {
	var v T
	return v, decode(r, &v)
}

// handler answers one request with a JSON value, or an error.
type handler func(r *http.Request, org ledger.Organization) (any, error)

var errBadJSON = ledger.Invalid("invalid JSON body")

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errBadJSON
	}
	return nil
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write response", "error", err)
	}
}

func fail(w http.ResponseWriter, status int, detail string) {
	reply(w, status, map[string]string{"detail": detail})
}

func failError(w http.ResponseWriter, err error) {
	var invalid ledger.Invalid
	switch {
	case errors.As(err, &invalid):
		fail(w, http.StatusBadRequest, invalid.Error())
	case errors.Is(err, ledger.ErrForbidden):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ledger.ErrNotFound):
		fail(w, http.StatusNotFound, "not found")
	default:
		slog.Error("request failed", "error", err)
		fail(w, http.StatusServiceUnavailable, "service unavailable")
	}
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) (Session, string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		fail(w, http.StatusUnauthorized, "bearer token required")
		return Session{}, "", false
	}
	session, err := s.Auth.Session(r.Context(), token)
	if errors.Is(err, ErrUnauthenticated) {
		fail(w, http.StatusUnauthorized, "invalid token")
		return session, "", false
	}
	if err != nil {
		slog.Error("validate session", "error", err)
		fail(w, http.StatusServiceUnavailable, "sign-in service unavailable")
		return session, "", false
	}
	return session, token, true
}

func (s *Server) features(ctx context.Context, token, tenant string) ([]string, error) {
	if s.Entitlements == nil {
		return nil, nil
	}
	return s.Entitlements.Features(ctx, token, tenant)
}

// scoped checks the caller's role and entitlements in the organization and opens its ledger.
func (s *Server) scoped(pattern string, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, token, ok := s.session(w, r)
		if !ok {
			return
		}
		want := r.Header.Get("X-Tenant-Id")
		i := slices.IndexFunc(session.Tenants, func(t Tenant) bool { return t.ID == want && allowed(t, s.Roles) })
		if i < 0 {
			fail(w, http.StatusForbidden, "no finance access to this organization")
			return
		}
		granted, err := s.features(r.Context(), token, want)
		if err != nil {
			failError(w, err)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), featureKey{}, granted))
		if !has(r, routeFeatures[pattern]...) {
			fail(w, http.StatusForbidden, "your organization's subscription or your role does not include this")
			return
		}
		org, err := s.Ledger.Organization(r.Context(), want, session.Tenants[i].Name, "")
		if err != nil {
			failError(w, err)
			return
		}
		actor := ledger.Actor{ID: session.User, Role: normalizeRole(session.Tenants[i].Role)}
		v, err := h(r.WithContext(context.WithValue(r.Context(), actorKey{}, actor)), org)
		if err != nil {
			failError(w, err)
			return
		}
		reply(w, http.StatusOK, v)
	}
}

// tenants lists the organizations whose books the caller may open, with what they may see in each.
// memberships counts every organization, so a person with none is offered personal finance.
func (s *Server) tenants(w http.ResponseWriter, r *http.Request) {
	session, token, ok := s.session(w, r)
	if !ok {
		return
	}
	type entitledTenant struct {
		Tenant
		Features []string `json:"features"`
	}
	items := []entitledTenant{}
	for _, t := range session.Tenants {
		if !allowed(t, s.Roles) {
			continue
		}
		granted, err := s.features(r.Context(), token, t.ID)
		if err != nil {
			failError(w, err)
			return
		}
		if len(granted) > 0 {
			items = append(items, entitledTenant{t, granted})
		}
	}
	reply(w, http.StatusOK, map[string]any{"items": items, "memberships": len(session.Tenants)})
}

func number(r *http.Request, name string, fallback, low, high int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < low || n > high {
		return 0, ledger.Invalid("invalid " + name)
	}
	return n, nil
}

func span(r *http.Request) ledger.Range {
	return ledger.Range{From: r.URL.Query().Get("from"), To: r.URL.Query().Get("to")}
}

func items(v any, err error) (any, error) { return map[string]any{"items": v}, err }

// Handler routes the API.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if s.Ping != nil && s.Ping(ctx) != nil {
			fail(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		reply(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	m.HandleFunc("GET /api/v1/tenants", s.tenants)

	s.personalRoutes(m)

	l := s.Ledger
	routes := map[string]handler{
		"GET /api/v1/organization": func(r *http.Request, o ledger.Organization) (any, error) { return o, nil },
		"PUT /api/v1/organization": func(r *http.Request, o ledger.Organization) (any, error) {
			var in struct {
				Currency string `json:"currency"`
			}
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			v, err := l.SetCurrency(r.Context(), o.TenantID, in.Currency)
			return s.logged(r, o, "currency", "organization", o.ID, v, err)
		},
		"GET /api/v1/currencies": func(r *http.Request, _ ledger.Organization) (any, error) {
			return items(l.Currencies(r.Context()))
		},
		"GET /api/v1/accounts": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.Accounts(r.Context(), o))
		},
		"POST /api/v1/accounts": func(r *http.Request, o ledger.Organization) (any, error) {
			var in ledger.Account
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			v, err := l.CreateAccount(r.Context(), o, in)
			return s.logged(r, o, "create", "account", v.ID, v, err)
		},
		"PUT /api/v1/accounts/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			var in ledger.Account
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			v, err := l.UpdateAccount(r.Context(), o, r.PathValue("id"), in)
			return s.logged(r, o, "update", "account", v.ID, v, err)
		},
		"DELETE /api/v1/accounts/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			id := r.PathValue("id")
			return s.logged(r, o, "delete", "account", id, map[string]bool{"deleted": true}, l.DeleteAccount(r.Context(), o, id))
		},
		"GET /api/v1/periods": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.Periods(r.Context(), o))
		},
		"POST /api/v1/periods": func(r *http.Request, o ledger.Organization) (any, error) {
			var in ledger.Period
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			v, err := l.SavePeriod(r.Context(), o, "", in)
			return s.logged(r, o, "create", "period", v.ID, v, err)
		},
		"PUT /api/v1/periods/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			var in ledger.Period
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			id := r.PathValue("id")
			if !ledger.ValidUUID(id) {
				return nil, ledger.ErrNotFound
			}
			v, err := l.SavePeriod(r.Context(), o, id, in)
			return s.logged(r, o, "update", "period", v.ID, v, err)
		},
		"GET /api/v1/mappings": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.Mappings(r.Context(), o))
		},
		"PUT /api/v1/mappings": func(r *http.Request, o ledger.Organization) (any, error) {
			var in ledger.Mapping
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			err := l.SetMapping(r.Context(), o, in)
			return s.logged(r, o, "update", "mapping", in.EventType, in, err)
		},
		"GET /api/v1/journals": func(r *http.Request, o ledger.Organization) (any, error) {
			limit, err := number(r, "limit", 50, 1, 500)
			if err != nil {
				return nil, err
			}
			offset, err := number(r, "offset", 0, 0, 1_000_000)
			if err != nil {
				return nil, err
			}
			entries, total, err := l.Journals(r.Context(), o, span(r), limit, offset)
			return map[string]any{"items": entries, "total": total}, err
		},
		"GET /api/v1/journals/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.Journal(r.Context(), o, r.PathValue("id"))
		},
		"POST /api/v1/journals": func(r *http.Request, o ledger.Organization) (any, error) {
			var in ledger.Journal
			if err := decode(r, &in); err != nil {
				return nil, err
			}
			id, err := l.PostManual(r.Context(), o, actor(r), in)
			return map[string]string{"id": id}, err
		},
		"GET /api/v1/documents/{id}/journal": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.DocumentLines(r.Context(), o, r.PathValue("id"))
		},
		"GET /api/v1/reports/trial-balance": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.TrialBalance(r.Context(), o, span(r)))
		},
	}
	maps.Copy(routes, s.bookRoutes())
	for pattern, h := range routes {
		m.HandleFunc(pattern, s.scoped(pattern, h))
	}
	return s.cors(http.MaxBytesHandler(accesslog.Routes(m), 3<<20))
}

// originAllowed matches an exact origin, "host:port" or "*.domain".
func originAllowed(list []string, origin string) bool {
	_, host, ok := strings.Cut(origin, "://")
	if !ok {
		return false
	}
	for _, allowed := range list {
		if allowed == origin || allowed == host {
			return true
		}
		if suffix, wild := strings.CutPrefix(allowed, "*"); wild && strings.HasPrefix(suffix, ".") && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && originAllowed(s.Origins, origin) {
			h := w.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", origin)
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Tenant-Id")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

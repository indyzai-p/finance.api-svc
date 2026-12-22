package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"indyzai/finance/internal/ledger"
)

type fakeAuth struct{}

func (fakeAuth) Session(_ context.Context, token string) (Session, error) {
	if token != "good" {
		return Session{}, ErrUnauthenticated
	}
	return Session{User: "u", Tenants: []Tenant{{ID: "mine", Name: "Mine", Role: "owner"}, {ID: "till", Name: "Till", Role: "cashier"}}}, nil
}

// Requests are refused before the ledger (nil store here) is reached.
func TestAccessControl(t *testing.T) {
	h := (&Server{Auth: fakeAuth{}, Ledger: &ledger.Ledger{}, Roles: Roles(""), Origins: []string{"*.indyzai.local"}}).Handler()
	do := func(method, token, tenant, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1/accounts", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-Tenant-Id", tenant)
		r.Header.Set("Origin", origin)
		if method == http.MethodOptions {
			r.Header.Set("Access-Control-Request-Method", "GET")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		token, tenant string
		want          int
	}{{"", "mine", 401}, {"bad", "mine", 401}, {"good", "", 403}, {"good", "theirs", 403}, {"good", "till", 403}} {
		if got := do("GET", c.token, c.tenant, "").Code; got != c.want {
			t.Errorf("token=%q tenant=%q: %d, want %d", c.token, c.tenant, got, c.want)
		}
	}
	if w := do("OPTIONS", "", "", "https://finance.indyzai.local"); w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("preflight: %d", w.Code)
	}
	if w := do("OPTIONS", "", "", "https://evil.example"); w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unknown origin allowed")
	}
}

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"indyzai/finance/internal/ledger"
)

type fixed []string

func (f fixed) Features(context.Context, string, string) ([]string, error) { return f, nil }

// Every organization route names the features it needs, and a route is refused without them.
func TestEveryRouteNeedsAFeature(t *testing.T) {
	s := &Server{Auth: fakeAuth{}, Ledger: &ledger.Ledger{}, Roles: Roles(""), Entitlements: fixed{}}
	h := s.Handler()
	routes := s.bookRoutes()
	for pattern := range routes {
		if len(routeFeatures[pattern]) == 0 {
			t.Errorf("no feature listed for %s", pattern)
		}
	}
	for pattern := range routeFeatures {
		method, path, _ := strings.Cut(pattern, " ")
		path = strings.ReplaceAll(path, "{id}", "x")
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer good")
		r.Header.Set("X-Tenant-Id", "mine")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s without features: %d", pattern, w.Code)
		}
	}
}

func TestSides(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), featureKey{}, []string{Sales}))
	for kind, want := range map[string]bool{"INVOICE": true, "receipt": true, "CUSTOMER": true, "BOTH": true, "BILL": false, "PAYMENT": false, "VENDOR": false, "": false} {
		if got := sideAllowed(r, kind); got != want {
			t.Errorf("sales only, %q: %v", kind, got)
		}
	}
}

func TestEntitlementsFromAuth(t *testing.T) {
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/tenants/t1/applications/app/entitlements" || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte(`[{"feature":"sales","limit":null},{"feature":"books","limit":0},{"feature":"reports","limit":5},{"feature":"unknown"}]`))
	}))
	defer auth.Close()
	e := NewEntitlements(auth.URL, "app")
	got, err := e.Features(context.Background(), "tok", "t1")
	if err != nil || !slices.Equal(got, []string{Sales, Reports}) {
		t.Fatalf("%v %v", got, err)
	}
	if got, err = e.Features(context.Background(), "tok", "other"); err != nil || len(got) != 0 {
		t.Fatalf("another organization: %v %v", got, err)
	}
	if got, _ = NewEntitlements(auth.URL, "").Features(context.Background(), "tok", "t1"); len(got) != 0 {
		t.Fatalf("without an application id: %v", got)
	}
}

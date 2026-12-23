package httpapi

// What an organization member sees is decided by the features of the organization's Finance
// subscription in the auth service (which also applies the features limited to roles). Routes are
// denied unless listed here.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"indyzai/finance/internal/ledger"
)

// The finance features an organization can be entitled to.
const (
	Sales     = "sales"
	Purchases = "purchases"
	Banking   = "banking"
	Books     = "books"
	Reports   = "reports"
	AuditLog  = "audit"
)

var allFeatures = []string{Sales, Purchases, Banking, Books, Reports, AuditLog}

// Entitlements says which finance features the caller has in one organization.
type Entitlements interface {
	Features(ctx context.Context, token, tenant string) ([]string, error)
}

type restEntitlements struct {
	base, app string
	client    *http.Client
	mu        sync.Mutex
	cache     map[[32]byte]entitled
}

type entitled struct {
	features []string
	until    time.Time
}

// NewEntitlements reads features from the auth REST API. Without the application id nobody has any.
func NewEntitlements(base, application string) Entitlements {
	return &restEntitlements{base: strings.TrimRight(base, "/"), app: application, client: &http.Client{Timeout: 3 * time.Second}, cache: map[[32]byte]entitled{}}
}

func (e *restEntitlements) Features(ctx context.Context, token, tenant string) ([]string, error) {
	if e.app == "" {
		return nil, nil
	}
	key := sha256.Sum256([]byte(tenant + "\x00" + token))
	e.mu.Lock()
	c, ok := e.cache[key]
	e.mu.Unlock()
	if ok && time.Now().Before(c.until) {
		return c.features, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+"/api/v2/tenants/"+url.PathEscape(tenant)+"/applications/"+url.PathEscape(e.app)+"/entitlements", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var rows []struct {
		Feature string `json:"feature"`
		Limit   *int64 `json:"limit"`
	}
	switch res.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&rows); err != nil {
			return nil, fmt.Errorf("entitlements: %w", err)
		}
	case http.StatusForbidden:
	default:
		return nil, fmt.Errorf("entitlements: auth answered %d", res.StatusCode)
	}
	features := []string{}
	for _, r := range rows {
		// A limit of zero switches the feature off.
		if slices.Contains(allFeatures, r.Feature) && (r.Limit == nil || *r.Limit != 0) {
			features = append(features, r.Feature)
		}
	}
	e.mu.Lock()
	if len(e.cache) >= sessionCacheMax {
		e.cache = map[[32]byte]entitled{}
	}
	e.cache[key] = entitled{features: features, until: time.Now().Add(sessionTTL)}
	e.mu.Unlock()
	return features, nil
}

// routeFeatures lists, per route, the features of which the caller needs at least one. Routes about a
// particular invoice, payment or party are narrowed further by sideAllowed.
var routeFeatures = func() map[string][]string {
	out := map[string][]string{}
	add := func(features []string, patterns ...string) {
		for _, p := range patterns {
			out[p] = features
		}
	}
	trade := []string{Sales, Purchases}
	add(allFeatures, "GET /api/v1/organization", "GET /api/v1/currencies", "GET /api/v1/countries", "GET /api/v1/profile", "GET /api/v1/rules")
	add([]string{Books}, "PUT /api/v1/organization", "PUT /api/v1/profile", "PUT /api/v1/rules",
		"POST /api/v1/accounts", "PUT /api/v1/accounts/{id}", "DELETE /api/v1/accounts/{id}",
		"GET /api/v1/periods", "POST /api/v1/periods", "PUT /api/v1/periods/{id}", "GET /api/v1/mappings", "PUT /api/v1/mappings",
		"GET /api/v1/journals", "GET /api/v1/journals/{id}", "POST /api/v1/journals", "POST /api/v1/journals/{id}/reverse",
		"GET /api/v1/documents/{id}/journal")
	add([]string{Books, Sales, Purchases, Banking, Reports}, "GET /api/v1/accounts")
	add([]string{Sales, Purchases, Banking}, "GET /api/v1/records")
	add(allFeatures, "GET /api/v1/source")
	add(trade, "GET /api/v1/parties", "GET /api/v1/parties/{id}", "POST /api/v1/parties", "PUT /api/v1/parties/{id}",
		"GET /api/v1/documents", "GET /api/v1/documents/{id}", "GET /api/v1/documents/suggestions", "POST /api/v1/documents/preview", "POST /api/v1/documents",
		"PUT /api/v1/documents/{id}", "DELETE /api/v1/documents/{id}", "POST /api/v1/documents/{id}/approve", "POST /api/v1/documents/{id}/void",
		"GET /api/v1/payments", "POST /api/v1/payments", "POST /api/v1/payments/{id}/void",
		"GET /api/v1/attachments", "POST /api/v1/attachments", "GET /api/v1/attachments/{id}")
	add([]string{Banking}, "GET /api/v1/bank-accounts", "POST /api/v1/bank-accounts", "GET /api/v1/bank-accounts/{id}/reconciliation",
		"POST /api/v1/bank-accounts/{id}/statements", "PUT /api/v1/bank-accounts/{id}/matches")
	add([]string{Reports}, "GET /api/v1/reports/trial-balance", "GET /api/v1/reports/monthly", "GET /api/v1/reports/ageing", "GET /api/v1/reports/tax",
		"GET /api/v1/reports/ledger", "GET /api/v1/reports/cash-flow", "GET /api/v1/gst", "GET /api/v1/gst/filings", "POST /api/v1/gst/reconcile", "GET /api/v1/gst/due")
	// Filing and paying tax change the books.
	add([]string{Books}, "POST /api/v1/gst/filings", "DELETE /api/v1/gst/filings/{id}", "POST /api/v1/gst/payments", "PUT /api/v1/gst/settings", "POST /api/v1/gst/file")
	add([]string{AuditLog}, "GET /api/v1/audit")
	return out
}()

type featureKey struct{}

func features(r *http.Request) []string {
	f, _ := r.Context().Value(featureKey{}).([]string)
	return f
}

func has(r *http.Request, any ...string) bool {
	return slices.ContainsFunc(features(r), func(f string) bool { return slices.Contains(any, f) })
}

// sideAllowed checks a document, payment or party kind against the caller's sales and purchases features.
func sideAllowed(r *http.Request, kind string) bool {
	switch strings.ToUpper(strings.TrimSpace(kind)) {
	case ledger.Invoice, ledger.CreditNote, ledger.Receipt, "CUSTOMER":
		return has(r, Sales)
	case ledger.Bill, ledger.DebitNote, ledger.Outflow, "VENDOR":
		return has(r, Purchases)
	case "BOTH":
		return has(r, Sales, Purchases)
	}
	return has(r, Sales) && has(r, Purchases)
}

// permit refuses a kind the caller's features do not cover.
func permit(r *http.Request, kind string) error {
	if !sideAllowed(r, kind) {
		return ledger.ErrForbidden
	}
	return nil
}

// permitRecord refuses an existing record of a kind the caller's features do not cover.
func (s *Server) permitRecord(r *http.Request, o ledger.Organization, id string) error {
	kind, err := s.Ledger.Subject(r.Context(), o, id)
	if err != nil {
		return err
	}
	return permit(r, kind)
}

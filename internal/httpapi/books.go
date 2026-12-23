package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"indyzai/finance/internal/ledger"
	"indyzai/finance/internal/rules"
)

// bookRoutes are the company profile, parties, documents, payments, banking, reports and audit.
func (s *Server) bookRoutes() map[string]handler {
	l := s.Ledger
	paged := func(r *http.Request) (int, int, error) {
		limit, err := number(r, "limit", 50, 1, 500)
		if err != nil {
			return 0, 0, err
		}
		offset, err := number(r, "offset", 0, 0, 1_000_000)
		return limit, offset, err
	}
	id := func(r *http.Request) string { return r.PathValue("id") }
	ok := map[string]bool{"ok": true}
	type dated struct {
		Date string `json:"date"`
	}
	saveParty := func(r *http.Request, o ledger.Organization) (any, error) {
		in, err := body[ledger.Party](r)
		if err != nil {
			return nil, err
		}
		if err := permit(r, in.Kind); err != nil {
			return nil, err
		}
		if id(r) != "" {
			if err := s.permitRecord(r, o, id(r)); err != nil {
				return nil, err
			}
		}
		return l.SaveParty(r.Context(), o, actor(r), id(r), in)
	}
	saveDocument := func(r *http.Request, o ledger.Organization) (any, error) {
		in, err := body[ledger.DocumentInput](r)
		if err != nil {
			return nil, err
		}
		if err := permit(r, in.Kind); err != nil {
			return nil, err
		}
		if id(r) != "" {
			if err := s.permitRecord(r, o, id(r)); err != nil {
				return nil, err
			}
		}
		return l.SaveDocument(r.Context(), o, actor(r), id(r), in)
	}
	voiding := func(f func(context.Context, ledger.Organization, ledger.Actor, string, string) (any, error)) handler {
		return func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[dated](r)
			if err != nil {
				return nil, err
			}
			// Journal reversals are a books feature, already checked by the route.
			if !strings.HasPrefix(r.URL.Path, "/api/v1/journals/") {
				if err := s.permitRecord(r, o, id(r)); err != nil {
					return nil, err
				}
			}
			return f(r.Context(), o, actor(r), id(r), in.Date)
		}
	}
	routes := map[string]handler{
		"GET /api/v1/countries": func(*http.Request, ledger.Organization) (any, error) {
			return items(rules.Countries(), nil)
		},
		"GET /api/v1/profile": func(r *http.Request, o ledger.Organization) (any, error) { return l.Profile(r.Context(), o) },
		"PUT /api/v1/profile": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.Profile](r)
			if err != nil {
				return nil, err
			}
			return l.SaveProfile(r.Context(), o, actor(r), in)
		},
		"GET /api/v1/rules": func(r *http.Request, o ledger.Organization) (any, error) { return l.Rules(r.Context(), o) },
		"PUT /api/v1/rules": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[rules.Override](r)
			if err != nil {
				return nil, err
			}
			return l.SaveRules(r.Context(), o, actor(r), in)
		},

		"GET /api/v1/parties": func(r *http.Request, o ledger.Organization) (any, error) {
			all, err := l.Parties(r.Context(), o)
			return items(slices.DeleteFunc(all, func(p ledger.Party) bool { return !sideAllowed(r, p.Kind) }), err)
		},
		"GET /api/v1/parties/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			if err := s.permitRecord(r, o, id(r)); err != nil {
				return nil, err
			}
			return l.Party(r.Context(), o, actor(r), id(r), r.URL.Query().Get("reveal") == "1")
		},
		"POST /api/v1/parties":     saveParty,
		"PUT /api/v1/parties/{id}": saveParty,

		// Sales, purchases and payments are recorded in the POS; this lists what it sent.
		"GET /api/v1/records": func(r *http.Request, o ledger.Organization) (any, error) {
			limit, offset, err := paged(r)
			if err != nil {
				return nil, err
			}
			list, total, err := l.Records(r.Context(), o, recordKinds(r), limit, offset)
			return map[string]any{"items": list, "total": total}, err
		},
		"GET /api/v1/documents": func(r *http.Request, o ledger.Organization) (any, error) {
			limit, offset, err := paged(r)
			if err != nil {
				return nil, err
			}
			kind := r.URL.Query().Get("kind")
			if err := permit(r, kind); err != nil {
				return nil, err
			}
			list, total, err := l.Documents(r.Context(), o, kind, limit, offset)
			return map[string]any{"items": list, "total": total}, err
		},
		"GET /api/v1/documents/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			if err := s.permitRecord(r, o, id(r)); err != nil {
				return nil, err
			}
			return l.Document(r.Context(), o, id(r))
		},
		"POST /api/v1/documents/preview": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.DocumentInput](r)
			if err != nil {
				return nil, err
			}
			if err := permit(r, in.Kind); err != nil {
				return nil, err
			}
			return l.Preview(r.Context(), o, in)
		},
		"POST /api/v1/documents":     saveDocument,
		"PUT /api/v1/documents/{id}": saveDocument,
		"DELETE /api/v1/documents/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			if err := s.permitRecord(r, o, id(r)); err != nil {
				return nil, err
			}
			return ok, l.DeleteDraft(r.Context(), o, actor(r), id(r))
		},
		"POST /api/v1/documents/{id}/approve": func(r *http.Request, o ledger.Organization) (any, error) {
			if err := s.permitRecord(r, o, id(r)); err != nil {
				return nil, err
			}
			return l.Approve(r.Context(), o, actor(r), id(r))
		},
		"POST /api/v1/documents/{id}/void": voiding(func(ctx context.Context, o ledger.Organization, a ledger.Actor, id, date string) (any, error) {
			return l.VoidDocument(ctx, o, a, id, date)
		}),

		"GET /api/v1/payments": func(r *http.Request, o ledger.Organization) (any, error) {
			limit, offset, err := paged(r)
			if err != nil {
				return nil, err
			}
			kind := ""
			if !has(r, Sales) {
				kind = ledger.Outflow
			} else if !has(r, Purchases) {
				kind = ledger.Receipt
			}
			list, total, err := l.Payments(r.Context(), o, kind, limit, offset)
			return map[string]any{"items": list, "total": total}, err
		},
		"POST /api/v1/payments": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.Payment](r)
			if err != nil {
				return nil, err
			}
			if err := permit(r, in.Kind); err != nil {
				return nil, err
			}
			return l.SavePayment(r.Context(), o, actor(r), in)
		},
		"POST /api/v1/payments/{id}/void": voiding(func(ctx context.Context, o ledger.Organization, a ledger.Actor, id, date string) (any, error) {
			return ok, l.VoidPayment(ctx, o, a, id, date)
		}),
		"POST /api/v1/journals/{id}/reverse": voiding(func(ctx context.Context, o ledger.Organization, a ledger.Actor, id, date string) (any, error) {
			v, err := l.ReverseJournal(ctx, o, a, id, date)
			return map[string]string{"id": v}, err
		}),

		"GET /api/v1/bank-accounts": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.BankAccounts(r.Context(), o))
		},
		"POST /api/v1/bank-accounts": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.Banking](r)
			if err != nil {
				return nil, err
			}
			return l.CreateBankAccount(r.Context(), o, actor(r), in)
		},
		"GET /api/v1/bank-accounts/{id}/reconciliation": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.Reconciliation(r.Context(), o, id(r))
		},
		"POST /api/v1/bank-accounts/{id}/statements": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[struct {
				Lines []ledger.StatementLine `json:"lines"`
			}](r)
			if err != nil {
				return nil, err
			}
			return l.ImportStatement(r.Context(), o, actor(r), id(r), in.Lines)
		},
		"PUT /api/v1/bank-accounts/{id}/matches": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[struct {
				StatementLineID string `json:"statementLineId"`
				JournalLineID   string `json:"journalLineId"`
			}](r)
			if err != nil {
				return nil, err
			}
			return ok, l.Match(r.Context(), o, actor(r), id(r), in.StatementLineID, in.JournalLineID)
		},

		"GET /api/v1/attachments": func(r *http.Request, o ledger.Organization) (any, error) {
			owner := r.URL.Query().Get("owner")
			if err := s.permitRecord(r, o, owner); err != nil {
				return nil, err
			}
			return items(l.Attachments(r.Context(), o, owner))
		},
		"POST /api/v1/attachments": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.Attachment](r)
			if err != nil {
				return nil, err
			}
			if err := s.permitRecord(r, o, in.OwnerID); err != nil {
				return nil, err
			}
			return l.Attach(r.Context(), o, actor(r), in)
		},
		"GET /api/v1/attachments/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			owner, err := l.AttachmentOwner(r.Context(), o, id(r))
			if err != nil {
				return nil, err
			}
			if err := s.permitRecord(r, o, owner); err != nil {
				return nil, err
			}
			return l.Download(r.Context(), o, actor(r), id(r))
		},

		"GET /api/v1/reports/ageing": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.Ageing(r.Context(), o, r.URL.Query().Get("kind")))
		},
		"GET /api/v1/reports/tax": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.TaxReport(r.Context(), o, span(r))
		},
		"GET /api/v1/reports/ledger": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.AccountLedger(r.Context(), o, r.URL.Query().Get("account"), span(r))
		},
		"GET /api/v1/reports/cash-flow": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.CashFlow(r.Context(), o, span(r))
		},
		"GET /api/v1/gst": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.GST(r.Context(), o, r.URL.Query().Get("month"))
		},
		"GET /api/v1/gst/filings": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.Filings(r.Context(), o))
		},
		"POST /api/v1/gst/filings": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.Filing](r)
			if err != nil {
				return nil, err
			}
			return l.MarkFiled(r.Context(), o, actor(r), in)
		},
		"DELETE /api/v1/gst/filings/{id}": func(r *http.Request, o ledger.Organization) (any, error) {
			return ok, l.RemoveFiling(r.Context(), o, actor(r), id(r))
		},
		"POST /api/v1/gst/payments": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.GSTPayment](r)
			if err != nil {
				return nil, err
			}
			journal, err := l.PayGST(r.Context(), o, actor(r), in)
			return map[string]string{"id": journal}, err
		},
		"POST /api/v1/gst/reconcile": func(r *http.Request, o ledger.Organization) (any, error) {
			// The portal file has many fields that are not compared, so unknown ones are accepted.
			var in ledger.GSTR2B
			if json.NewDecoder(r.Body).Decode(&in) != nil {
				return nil, ledger.Invalid("this is not a GSTR-2B JSON file")
			}
			return items(l.Reconcile(r.Context(), o, r.URL.Query().Get("month"), in))
		},
		"GET /api/v1/gst/due": func(r *http.Request, o ledger.Organization) (any, error) {
			return l.GSTDue(r.Context(), o, time.Now())
		},
		"PUT /api/v1/gst/settings": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[struct {
				AutoPrepare bool `json:"autoPrepare"`
			}](r)
			if err != nil {
				return nil, err
			}
			return ok, l.SetAutoPrepare(r.Context(), o, actor(r), in.AutoPrepare)
		},
		"POST /api/v1/gst/file": func(r *http.Request, o ledger.Organization) (any, error) {
			in, err := body[ledger.Filing](r)
			if err != nil {
				return nil, err
			}
			return l.FileReturn(r.Context(), o, actor(r), in)
		},
		"GET /api/v1/documents/suggestions": func(r *http.Request, o ledger.Organization) (any, error) {
			kind := r.URL.Query().Get("kind")
			if err := permit(r, kind); err != nil {
				return nil, err
			}
			return items(l.Suggestions(r.Context(), o, kind))
		},
		"GET /api/v1/source": func(r *http.Request, o ledger.Organization) (any, error) {
			linked, err := l.POSLinked(r.Context(), o)
			return map[string]bool{"posLinked": linked}, err
		},
		"GET /api/v1/reports/monthly": func(r *http.Request, o ledger.Organization) (any, error) {
			return items(l.Monthly(r.Context(), o))
		},
		"GET /api/v1/audit": func(r *http.Request, o ledger.Organization) (any, error) {
			limit, offset, err := paged(r)
			if err != nil {
				return nil, err
			}
			return l.Audit(r.Context(), o, actor(r), limit, offset)
		},
	}
	// Once a point of sale feeds the organization, its sales, purchases, payments and parties are
	// recorded there; only corrections (voids, adjustment journals) are made here.
	for _, pattern := range manualEntry {
		next := routes[pattern]
		routes[pattern] = func(r *http.Request, o ledger.Organization) (any, error) {
			linked, err := l.POSLinked(r.Context(), o)
			if err != nil {
				return nil, err
			}
			if linked {
				return nil, ledger.Invalid("this organization is linked to a point of sale: record it there, or post an adjustment journal")
			}
			return next(r, o)
		}
	}
	return routes
}

var manualEntry = []string{
	"POST /api/v1/parties", "PUT /api/v1/parties/{id}", "POST /api/v1/documents", "PUT /api/v1/documents/{id}",
	"POST /api/v1/documents/{id}/approve", "POST /api/v1/payments", "POST /api/v1/bank-accounts",
}

// recordKinds is what the caller asked for, narrowed to what their features cover.
func recordKinds(r *http.Request) []string {
	sets := map[string][]string{
		"sales":     {ledger.RecordSale, ledger.RecordRefund},
		"purchases": {ledger.RecordPurchase},
		"payments":  {ledger.RecordPayment, ledger.RecordSettlement, ledger.RecordCash},
		"methods":   {ledger.RecordMethod},
	}
	view := r.URL.Query().Get("view")
	allowed := map[string]bool{"sales": has(r, Sales), "purchases": has(r, Purchases), "payments": has(r, Sales, Purchases, Banking), "methods": has(r, Banking)}
	if !allowed[view] {
		return nil
	}
	return sets[view]
}

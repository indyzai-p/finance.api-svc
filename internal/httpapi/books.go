package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strings"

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
	return map[string]handler{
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
}

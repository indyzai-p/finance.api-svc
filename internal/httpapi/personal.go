package httpapi

import (
	"net/http"

	"indyzai/finance/internal/ledger"
)

// personalRoutes are one person's own income and expenses. They need a signed-in user and nothing else:
// no organization, role or entitlement.
func (s *Server) personalRoutes(m *http.ServeMux) {
	l := s.Ledger
	handle := func(pattern string, h func(r *http.Request, user string) (any, error)) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			session, _, ok := s.session(w, r)
			if !ok {
				return
			}
			v, err := h(r, session.User)
			if err != nil {
				failError(w, err)
				return
			}
			reply(w, http.StatusOK, v)
		})
	}
	handle("GET /api/v1/personal/profile", func(r *http.Request, user string) (any, error) {
		return l.PersonalProfile(r.Context(), user)
	})
	handle("PUT /api/v1/personal/profile", func(r *http.Request, user string) (any, error) {
		in, err := body[struct {
			Currency string `json:"currency"`
		}](r)
		if err != nil {
			return nil, err
		}
		return l.SetPersonalCurrency(r.Context(), user, in.Currency)
	})
	handle("GET /api/v1/personal/currencies", func(r *http.Request, _ string) (any, error) {
		return items(l.Currencies(r.Context()))
	})
	handle("GET /api/v1/personal/entries", func(r *http.Request, user string) (any, error) {
		return items(l.PersonalEntries(r.Context(), user, span(r)))
	})
	save := func(r *http.Request, user string) (any, error) {
		in, err := body[ledger.PersonalEntry](r)
		if err != nil {
			return nil, err
		}
		return l.SavePersonalEntry(r.Context(), user, r.PathValue("id"), in)
	}
	handle("POST /api/v1/personal/entries", save)
	handle("PUT /api/v1/personal/entries/{id}", save)
	handle("DELETE /api/v1/personal/entries/{id}", func(r *http.Request, user string) (any, error) {
		return map[string]bool{"ok": true}, l.DeletePersonalEntry(r.Context(), user, r.PathValue("id"))
	})
}

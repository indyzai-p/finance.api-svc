package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"indyzai/finance/internal/ledger"
)

func personal(t *testing.T, l *ledger.Ledger) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	me, other := fmt.Sprintf("me-%d", time.Now().UnixNano()), "someone-else"
	if p := must[ledger.PersonalProfile](t)(l.PersonalProfile(ctx, me)); p.Currency != "INR" || p.HasData {
		t.Fatalf("new profile %+v", p)
	}
	must[ledger.PersonalProfile](t)(l.SetPersonalCurrency(ctx, me, "usd"))
	in := ledger.PersonalEntry{Kind: "expense", Date: "2026-03-04", Amount: 1250, Category: "Food", Payee: "Corner Cafe", Method: "card", Note: "lunch"}
	entry := must[ledger.PersonalEntry](t)(l.SavePersonalEntry(ctx, me, "", in))
	_, err := l.SetPersonalCurrency(ctx, me, "INR")
	refused(t, err, "a currency change with entries")
	span := ledger.Range{From: "2026-03-01", To: "2026-03-31"}
	got := must[[]ledger.PersonalEntry](t)(l.PersonalEntries(ctx, me, span))
	if len(got) != 1 || got[0].Payee != "Corner Cafe" || got[0].Amount != 1250 || got[0].Date != "2026-03-04" {
		t.Fatalf("entries %+v", got)
	}
	var sealed string
	if err := l.Store.QueryRowContext(ctx, l.Store.SQL("SELECT sealed FROM fin_personal_entries WHERE entry_id=?"), entry.ID).Scan(&sealed); err != nil || strings.Contains(sealed, "Corner") {
		t.Fatalf("stored in clear: %v", err)
	}
	// Another user can neither see, change nor delete it.
	if list := must[[]ledger.PersonalEntry](t)(l.PersonalEntries(ctx, other, span)); len(list) != 0 {
		t.Fatalf("leaked %+v", list)
	}
	if _, err := l.SavePersonalEntry(ctx, other, entry.ID, in); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("changed by another user: %v", err)
	}
	if err := l.DeletePersonalEntry(ctx, other, entry.ID); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("deleted by another user: %v", err)
	}
	in.Amount = 2000
	must[ledger.PersonalEntry](t)(l.SavePersonalEntry(ctx, me, entry.ID, in))
	if got = must[[]ledger.PersonalEntry](t)(l.PersonalEntries(ctx, me, span)); got[0].Amount != 2000 {
		t.Fatalf("not updated %+v", got)
	}
	if err := l.DeletePersonalEntry(ctx, me, entry.ID); err != nil {
		t.Fatal(err)
	}
}

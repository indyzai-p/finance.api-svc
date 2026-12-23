package ledger_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"indyzai/finance/internal/ledger"
)

// A point of sale's bank account becomes one of finance's, linked to the methods that pay into it.
func posBanks(t *testing.T, l *ledger.Ledger) {
	ctx := context.Background()
	run := time.Now().UnixNano() % 1e12
	tenant := fmt.Sprint("bank-", run)
	id := func(n int) string { return fmt.Sprintf("%08d-0000-7000-8000-%012d", n, run) }
	account, method := id(1), id(2)
	send := func(n int, records ...ledger.EventRecord) {
		t.Helper()
		must[string](t)(l.Apply(ctx, ledger.Event{ID: id(n), Type: ledger.RecordSaved, Version: ledger.EventVersion, TenantID: tenant, TenantName: "Acme", Currency: "INR", MinorUnits: 2,
			DocumentID: account, PostingDate: "2026-03-05", Records: records}))
	}
	bank := ledger.EventRecord{Kind: ledger.RecordBank, ID: account, Date: "2026-03-05", Bank: &ledger.EventBankIn{AccountName: "Counter", BankName: "HDFC", Holder: "Acme", AccountNumber: "501000123456", Active: true}}
	upi := ledger.EventRecord{Kind: ledger.RecordMethod, ID: method, Date: "2026-03-05", Method: "UPI", MethodKind: "CARD", Account: "bank", BankAccountIDs: []string{account}, DefaultBankAccountID: account}
	send(3, bank, upi)
	bank.Bank.BankName = "HDFC Bank"
	send(4, bank, upi) // saving again changes nothing but the details
	org, err := l.Organization(ctx, tenant, "Acme", "INR")
	if err != nil {
		t.Fatal(err)
	}
	banks := must[[]ledger.BankAccount](t)(l.BankAccounts(ctx, org))
	if len(banks) != 1 || banks[0].ID != account || banks[0].Banking.BankName != "HDFC Bank" || banks[0].Banking.AccountNumber != "••••3456" {
		t.Fatalf("bank accounts %+v", banks)
	}
	records, _, err := l.Records(ctx, org, []string{ledger.RecordBank, ledger.RecordMethod}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(records, func(r ledger.SourceRecord) bool { return r.Bank != nil && r.Bank.AccountNumber == "••••3456" }) {
		t.Fatalf("the stored record must hide the number %+v", records)
	}
}

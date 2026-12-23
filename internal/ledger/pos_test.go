package ledger_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"indyzai/finance/internal/ledger"
)

// A point-of-sale sale and refund reach GSTR-1, GSTR-3B and the set-off.
func posGST(t *testing.T, l *ledger.Ledger) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	owner := ledger.Actor{ID: "owner", Role: "OWNER"}
	tenant := fmt.Sprintf("pos-gst-%d", time.Now().UnixNano())
	org := must[ledger.Organization](t)(l.Organization(ctx, tenant, "Shop", "INR"))
	must[ledger.Profile](t)(l.SaveProfile(ctx, org, owner, ledger.Profile{Country: "IN", Region: "29", LegalName: "Shop", TaxScheme: "REGISTERED", FiscalStartMonth: 4,
		Contact: ledger.Contact{TaxID: "29AAGCB7383J1Z4"}}))

	sequence := time.Now().UnixNano() % 1e9
	id := func() string {
		sequence++
		return fmt.Sprintf("00000000-0000-7000-8000-%012d", sequence)
	}
	// Each unit is rice at 100.00 plus 5% tax.
	bill := func(kind, date, number, gstin string, units int64) ledger.Event {
		taxable, half := units*10000, units*250
		g := &ledger.EventGST{DocumentType: kind, DocumentNumber: number, BuyerGSTIN: gstin, Value: taxable + 2*half,
			Lines: []ledger.EventGSTLine{{HSN: "1006", Description: "Rice", Unit: "kg", QuantityMilli: units * 1000, RateBP: 500, Taxable: taxable, CGST: half, SGST: half}}}
		journal := []ledger.EventLine{{Account: "cash", AccountType: "ASSET", Debit: g.Value}, {Account: "sales", AccountType: "INCOME", Credit: taxable},
			{Account: "sales-tax", AccountType: "LIABILITY", Credit: 2 * half}}
		if kind == ledger.POSCreditNote {
			g.OriginalNumber, g.OriginalDate, g.OriginalValue = "BILL-2026-0001", "2026-06-05", 105000
			for i := range journal {
				journal[i].Debit, journal[i].Credit = journal[i].Credit, journal[i].Debit
			}
		}
		return ledger.Event{ID: id(), DocumentID: id(), Type: ledger.RetailSettled, Version: ledger.EventVersion, TenantID: tenant, Currency: "INR", MinorUnits: 2,
			PostingDate: date, Memo: "Retail " + number, Lines: journal, GST: g}
	}
	apply := func(e ledger.Event, want string) {
		t.Helper()
		// The worker reads the event from JSON and has no encryption keys.
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var sent ledger.Event
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Fatal(err)
		}
		worker := &ledger.Ledger{Store: l.Store, DefaultCurrency: l.DefaultCurrency}
		if got := must[string](t)(worker.Apply(ctx, sent)); got != want {
			t.Fatalf("%s: %s, want %s", e.Memo, got, want)
		}
	}
	sale := bill(ledger.POSInvoice, "2026-06-05", "BILL-2026-0001", "", 10) // 1,000.00 + 25 + 25
	apply(sale, "posted")
	apply(sale, "duplicate")
	again := sale
	again.ID = id()
	apply(again, "duplicate")                                                                      // the same bill published a second time
	apply(bill(ledger.POSInvoice, "2026-06-06", "BILL-2026-0002", "27AAPFU0939F1ZV", 4), "posted") // 400.00 + 10 + 10
	apply(bill(ledger.POSCreditNote, "2026-06-07", "RET-2026-0001", "", 2), "posted")              // -200.00 - 5 - 5

	r := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-06"))
	one, three := r.GSTR1, r.GSTR3B
	if len(one.B2CS) != 1 || one.B2CS[0].Taxable != 80000 || one.B2CS[0].CGST != 2000 || one.B2CS[0].SGST != 2000 || one.B2CS[0].Place != "29" || one.B2CS[0].Rate != 5 {
		t.Fatalf("b2cs %+v", one.B2CS)
	}
	if len(one.B2B) != 1 || one.B2B[0].CTIN != "27AAPFU0939F1ZV" || one.B2B[0].Invoices[0].Number != "BILL-2026-0002" {
		t.Fatalf("b2b %+v", one.B2B)
	}
	if len(one.HSN.B2C) != 1 || one.HSN.B2C[0].Code != "1006" || one.HSN.B2C[0].Unit != "KGS" || one.HSN.B2C[0].Quantity != 8 || one.HSN.B2C[0].Taxable != 80000 || len(one.HSN.B2B) != 1 {
		t.Fatalf("hsn %+v", one.HSN)
	}
	docs := one.Documents.Details
	if len(docs) != 2 || docs[0].Series[0].From != "BILL-2026-0001" || docs[0].Series[0].To != "BILL-2026-0002" || docs[1].Nature != 5 || docs[1].Series[0].Total != 1 {
		t.Fatalf("documents %+v", docs)
	}
	if got := three.Supplies.Taxable; got.Taxable != 120000 || got.CGST != 3000 || got.SGST != 3000 || got.IGST != 0 {
		t.Fatalf("gstr3b %+v", got)
	}
	if r.SetOff.Liability.CGST != 3000 || r.SetOff.Liability.SGST != 3000 || r.SetOff.CashTotal != 6000 {
		t.Fatalf("set-off %+v", r.SetOff)
	}
	if slices.ContainsFunc(r.Issues, func(i ledger.Issue) bool { return i.Severity == "error" }) {
		t.Fatalf("issues %+v", r.Issues)
	}

	// An old event, without the detail, still posts to sales tax and is pointed out.
	old := bill(ledger.POSInvoice, "2026-07-02", "BILL-2026-0003", "", 1)
	old.Version, old.GST = 2, nil
	apply(old, "posted")
	july := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-07"))
	if len(july.GSTR1.B2CS) != 0 || !slices.ContainsFunc(july.Issues, func(i ledger.Issue) bool { return i.Severity == "error" }) {
		t.Fatalf("old event %+v %+v", july.GSTR1.B2CS, july.Issues)
	}

	// A bill that syncs after its month is filed is reported in the next open month.
	must[ledger.Filing](t)(l.MarkFiled(ctx, org, owner, ledger.Filing{Type: "GSTR1", Month: "2026-06", ARN: "AA290626123456X"}))
	apply(bill(ledger.POSInvoice, "2026-06-30", "BILL-2026-0004", "", 2), "posted")
	june := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-06"))
	july = must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-07"))
	if june.GSTR3B.Supplies.Taxable.Taxable != 120000 || july.GSTR3B.Supplies.Taxable.Taxable != 20000 {
		t.Fatalf("late bill: june %+v july %+v", june.GSTR3B.Supplies.Taxable, july.GSTR3B.Supplies.Taxable)
	}

	bad := bill(ledger.POSInvoice, "2026-07-03", "BILL-2026-0005", "", 1)
	bad.GST.Lines[0].CGST++
	_, err := l.Apply(ctx, bad)
	refused(t, err, "GST detail that does not add up")
}

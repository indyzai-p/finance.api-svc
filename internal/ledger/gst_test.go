package ledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"indyzai/finance/internal/ledger"
)

func gst(t *testing.T, l *ledger.Ledger) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	owner := ledger.Actor{ID: "owner", Role: "OWNER"}
	clerk := ledger.Actor{ID: "clerk", Role: "MANAGER"}
	org := must[ledger.Organization](t)(l.Organization(ctx, fmt.Sprintf("gst-%d", time.Now().UnixNano()), "GST Co", "INR"))
	must[ledger.Profile](t)(l.SaveProfile(ctx, org, owner, ledger.Profile{Country: "IN", Region: "29", LegalName: "GST Co", TaxScheme: "REGISTERED", FiscalStartMonth: 4,
		Contact: ledger.Contact{TaxID: "29AAGCB7383J1Z4"}}))
	party := func(kind, region, gstin string) ledger.Party {
		return must[ledger.Party](t)(l.SaveParty(ctx, org, owner, "", ledger.Party{Kind: kind, Name: kind + region + gstin, Country: "IN", Region: region, Contact: ledger.Contact{TaxID: gstin}}))
	}
	registered := party("CUSTOMER", "27", "27AAPFU0939F1ZV")
	consumer := party("CUSTOMER", "33", "")
	vendor := party("VENDOR", "29", "29AAGCB7383J1Z4")

	document := func(kind, partyID, origin, reference, code string, price int64) ledger.Document {
		d := must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, "", ledger.DocumentInput{Kind: kind, PartyID: partyID, IssueDate: "2026-05-10", OriginID: origin, Reference: reference,
			Lines: []ledger.DocumentLine{{Description: "Work", ItemCode: "998311", QuantityMilli: 1000, UnitPrice: price, TaxCode: code}}}))
		return must[ledger.Document](t)(l.Approve(ctx, org, owner, d.ID))
	}
	invoice := document(ledger.Invoice, registered.ID, "", "", "GST18", 1000000) // IGST 1,800
	document(ledger.CreditNote, registered.ID, invoice.ID, "", "GST18", 100000)  // IGST -180
	document(ledger.Invoice, consumer.ID, "", "", "GST18", 200000)               // IGST 360, small
	document(ledger.Invoice, consumer.ID, "", "", "GST18", 20000000)             // IGST 36,000, large
	document(ledger.Invoice, registered.ID, "", "", "EXEMPT", 50000)
	document(ledger.Bill, vendor.ID, "", "V-001", "GST18", 400000) // CGST 360 + SGST 360

	r := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-05"))
	one, three := r.GSTR1, r.GSTR3B
	if len(one.B2B) != 1 || len(one.B2B[0].Invoices) != 1 || len(one.CDNR) != 1 || len(one.B2CL) != 1 || len(one.B2CS) != 1 {
		t.Fatalf("gstr1 tables %+v", one)
	}
	if one.Nil.Rows[0].Exempt != 50000 || one.Documents.Details[0].Series[0].Total != 4 || len(one.HSN.B2B) != 2 {
		t.Fatalf("gstr1 nil, documents or hsn %+v %+v %+v", one.Nil, one.Documents, one.HSN)
	}
	// 1,800 - 180 + 360 + 36,000 = 37,980
	if got := three.Supplies.Taxable.IGST; got != 3798000 {
		t.Fatalf("outward IGST %d", got)
	}
	if three.Credit.Net.CGST != 36000 || three.Credit.Net.SGST != 36000 {
		t.Fatalf("credit %+v", three.Credit.Net)
	}
	// Central and state credit pay integrated tax once their own heads are clear.
	if r.SetOff.CashTotal != 3798000-72000 {
		t.Fatalf("cash %+v", r.SetOff)
	}
	raw, err := json.Marshal(one)
	if err != nil || !strings.Contains(string(raw), `"fp":"052026"`) || !strings.Contains(string(raw), `"idt":"10-05-2026"`) || !strings.Contains(string(raw), `"iamt":1800.00`) {
		t.Fatalf("portal file %v %s", err, raw)
	}

	var statement ledger.GSTR2B
	if err := json.Unmarshal([]byte(`{"data":{"docdata":{"b2b":[{"ctin":"29AAGCB7383J1Z4","trdnm":"Vendor","inv":[{"inum":"v/001","dt":"10-05-2026","cgst":360,"sgst":360},{"inum":"V-9","cgst":1,"sgst":1}]}]}}}`), &statement); err != nil {
		t.Fatal(err)
	}
	found := must[[]ledger.Mismatch](t)(l.Reconcile(ctx, org, "2026-05", statement))
	if len(found) != 2 || found[0].Status != "MISSING_IN_BOOKS" || found[1].Status != "MATCHED" {
		t.Fatalf("reconciliation %+v", found)
	}

	cash := must[[]ledger.Account](t)(l.Accounts(ctx, org))[0]
	for _, a := range must[[]ledger.Account](t)(l.Accounts(ctx, org)) {
		if a.Code == "cash" {
			cash = a
		}
	}
	payment := ledger.GSTPayment{Month: "2026-05", AccountID: cash.ID, Date: "2026-06-18"}
	if _, err := l.PayGST(ctx, org, clerk, payment); !errors.Is(err, ledger.ErrForbidden) {
		t.Fatalf("a manager paid tax: %v", err)
	}
	must[string](t)(l.PayGST(ctx, org, owner, payment))
	_, err = l.PayGST(ctx, org, owner, payment)
	refused(t, err, "a second tax payment")
	after := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-05"))
	if !after.SetOff.Paid || after.SetOff.CashTotal != 0 || after.SetOff.Credit.CGST != 0 {
		t.Fatalf("after payment %+v", after.SetOff)
	}

	journal := must[string](t)(l.ReverseJournal(ctx, org, owner, must[string](t)(paymentJournal(ctx, l, org)), "2026-06-19"))
	if reopened := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-05")); reopened.SetOff.Paid || reopened.SetOff.CashTotal != 3726000 {
		t.Fatalf("after reversing %s: %+v", journal, reopened.SetOff)
	}
	must[string](t)(l.PayGST(ctx, org, owner, payment))

	flow := must[ledger.CashFlow](t)(l.CashFlow(ctx, org, ledger.Range{From: "2026-04-01", To: "2027-03-31"}))
	if flow.Closing != -3726000 || flow.Sections[0].Total != -3726000 {
		t.Fatalf("cash flow %+v", flow)
	}
	book := must[ledger.AccountLedger](t)(l.AccountLedger(ctx, org, cash.ID, ledger.Range{From: "2026-07-01", To: "2026-07-31"}))
	if book.Opening != -3726000 || book.Closing != -3726000 || len(book.Lines) != 0 {
		t.Fatalf("account ledger %+v", book)
	}

	assist(ctx, t, l, org, owner, clerk)
	fromPOS(ctx, t, l, org, owner)

	filed := must[ledger.Filing](t)(l.MarkFiled(ctx, org, owner, ledger.Filing{Type: "GSTR1", Month: "2026-05", ARN: "AA290526123456X"}))
	_, err = l.VoidDocument(ctx, org, owner, invoice.ID, "")
	refused(t, err, "voiding in a filed month")
	late := must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, "", ledger.DocumentInput{Kind: ledger.Invoice, PartyID: consumer.ID, IssueDate: "2026-05-20",
		Lines: []ledger.DocumentLine{{Description: "Late", ItemCode: "998311", QuantityMilli: 1000, UnitPrice: 100, TaxCode: "GST18"}}}))
	_, err = l.Approve(ctx, org, owner, late.ID)
	refused(t, err, "approving into a filed month")
	if err := l.RemoveFiling(ctx, org, owner, filed.ID); err != nil {
		t.Fatal(err)
	}
	must[ledger.Document](t)(l.Approve(ctx, org, owner, late.ID))
}

func paymentJournal(ctx context.Context, l *ledger.Ledger, org ledger.Organization) (string, error) {
	entries, _, err := l.Journals(ctx, org, ledger.Range{}, 100, 0)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.Memo == "GST payment 2026-05" {
			return e.ID, nil
		}
	}
	return "", ledger.ErrNotFound
}

func assist(ctx context.Context, t *testing.T, l *ledger.Ledger, org ledger.Organization, owner, clerk ledger.Actor) {
	t.Helper()
	// June 2026: May is the month to file and is already paid.
	now := time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)
	due := must[ledger.Due](t)(l.GSTDue(ctx, org, now))
	if due.Total != 0 || !due.Last.Paid || due.Last.Month != "2026-05" || due.Last.GSTR3BDue != "2026-06-20" || due.AutoPrepare || due.CanFile {
		t.Fatalf("due %+v", due)
	}
	if err := l.SetAutoPrepare(ctx, org, clerk, true); !errors.Is(err, ledger.ErrForbidden) {
		t.Fatalf("a manager changed the switch: %v", err)
	}
	if err := l.SetAutoPrepare(ctx, org, owner, true); err != nil {
		t.Fatal(err)
	}
	// Saving the company profile must not turn it off.
	p := must[ledger.Profile](t)(l.Profile(ctx, org))
	p.AutoPrepareGST = false
	must[ledger.Profile](t)(l.SaveProfile(ctx, org, owner, p))
	if kept := must[ledger.Profile](t)(l.Profile(ctx, org)); !kept.AutoPrepareGST || kept.Contact.TaxID == "" {
		t.Fatalf("profile %+v", kept)
	}

	found := must[[]ledger.Suggestion](t)(l.Suggestions(ctx, org, ledger.CreditNote))
	if len(found) == 0 || found[0].Description != "Work" || found[0].ItemCode != "998311" || found[0].TaxCode == "" {
		t.Fatalf("suggestions %+v", found)
	}

	sent := ""
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Type, GSTIN, Period string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		sent = in.Type + " " + in.Period + " " + r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"arn":"AA290526999999Z"}`))
	}))
	defer provider.Close()
	if _, err := ledger.NewGSP("http://gsp.example.com", "x"); err == nil {
		t.Fatal("a plain http provider was accepted")
	}
	gsp, err := ledger.NewGSP(provider.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	l.GSP = gsp
	defer func() { l.GSP = nil }()
	filing := ledger.Filing{Type: ledger.GSTR3B, Month: "2026-05"}
	if _, err := l.FileReturn(ctx, org, clerk, filing); !errors.Is(err, ledger.ErrForbidden) {
		t.Fatalf("a manager filed: %v", err)
	}
	done := must[ledger.Filing](t)(l.FileReturn(ctx, org, owner, filing))
	if done.ARN != "AA290526999999Z" || sent != "GSTR3B 052026 Bearer secret" {
		t.Fatalf("filed %+v, sent %q", done, sent)
	}
	_, err = l.FileReturn(ctx, org, owner, filing)
	refused(t, err, "filing twice")
	if err := l.RemoveFiling(ctx, org, owner, done.ID); err != nil {
		t.Fatal(err)
	}
}

func fromPOS(ctx context.Context, t *testing.T, l *ledger.Ledger, org ledger.Organization, owner ledger.Actor) {
	t.Helper()
	id := func(n int) string {
		return fmt.Sprintf("00000000-0000-4000-8000-%012d", time.Now().UnixNano()%1_000_000*100+int64(n))
	}
	supplier, sale, method := id(1), id(2), id(3)
	if linked, err := l.POSLinked(ctx, org); err != nil || linked {
		t.Fatalf("linked before anything arrived: %v %v", linked, err)
	}
	event := func(records ...ledger.EventRecord) ledger.Event {
		return ledger.Event{ID: id(9), Type: ledger.RecordSaved, Version: 3, TenantID: org.TenantID, Currency: "INR", MinorUnits: 2, DocumentID: records[0].ID, PostingDate: "2026-07-01", Records: records}
	}
	party := ledger.EventRecord{Kind: ledger.RecordParty, ID: supplier, Date: "2026-07-01", Party: &ledger.EventPartyIn{Name: "POS Supplier", Roles: []string{"SUPPLIER"}, GSTIN: "27AAPFU0939F1ZV", Phone: "99999", Active: true}}
	bill := ledger.EventRecord{Kind: ledger.RecordSale, ID: sale, PartyID: supplier, Number: "A/1", Date: "2026-07-01", AmountMinor: 1180, Lines: []ledger.RecordLine{{Name: "Rice", QuantityMilli: 1000, TotalMinor: 1180}}}
	card := ledger.EventRecord{Kind: ledger.RecordMethod, ID: method, Date: "2026-07-01", Method: "UPI", MethodKind: "CARD", Account: "upi", AccountType: "ASSET"}
	for range 2 {
		if got := must[string](t)(l.Apply(ctx, event(party, bill, card))); got != "recorded" {
			t.Fatalf("outcome %q", got)
		}
	}
	bill.AmountMinor = 2360
	must[string](t)(l.Apply(ctx, event(bill)))
	if linked, err := l.POSLinked(ctx, org); err != nil || !linked {
		t.Fatalf("not linked after records: %v %v", linked, err)
	}
	list, total, err := l.Records(ctx, org, []string{ledger.RecordSale}, 10, 0)
	if err != nil || total != 1 || list[0].AmountMinor != 2360 || list[0].PartyName != "POS Supplier" || len(list[0].Lines) != 1 {
		t.Fatalf("records %v %d %+v", err, total, list)
	}
	found := 0
	for _, p := range must[[]ledger.Party](t)(l.Parties(ctx, org)) {
		if p.ID == supplier && p.Kind == "VENDOR" && p.Region == "27" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("party mirrored %d times", found)
	}
	banks := must[[]ledger.BankAccount](t)(l.BankAccounts(ctx, org))
	if len(banks) != 1 || banks[0].Code != "upi" {
		t.Fatalf("banks %+v", banks)
	}
	// Input credit entered as an adjustment shows in GSTR-3B.
	accounts := map[string]string{}
	for _, a := range must[[]ledger.Account](t)(l.Accounts(ctx, org)) {
		accounts[a.Code] = a.ID
	}
	before := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-07")).GSTR3B.Credit.Net.CGST
	must[string](t)(l.PostManual(ctx, org, owner, ledger.Journal{EventID: id(8), Description: "Input tax on POS purchase", Date: "2026-07-05",
		Lines: []ledger.Line{{AccountID: accounts["input-cgst"], Debit: 900}, {AccountID: accounts["cash"], Credit: 900}}}))
	if after := must[ledger.GSTReturns](t)(l.GST(ctx, org, "2026-07")).GSTR3B.Credit.Net.CGST; after-before != 900 {
		t.Fatalf("adjusted credit %d", after-before)
	}
}

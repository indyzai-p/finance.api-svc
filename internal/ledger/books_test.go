package ledger_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"indyzai/finance/internal/ledger"
	"indyzai/finance/internal/secure"
)

func testKeys(t *testing.T) *secure.Keyring {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	k, err := secure.New(`{"t":"`+key+`"}`, "t", key)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func books(t *testing.T, l *ledger.Ledger) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	run := fmt.Sprint(time.Now().UnixNano())
	owner := ledger.Actor{ID: "owner", Role: "OWNER"}
	clerk := ledger.Actor{ID: "clerk", Role: "MANAGER"}
	org := must[ledger.Organization](t)(l.Organization(ctx, "books-"+run, "Books Co", "INR"))

	profile := ledger.Profile{Country: "IN", Region: "29", LegalName: "Books Co Pvt Ltd", TaxScheme: "REGISTERED", FiscalStartMonth: 4,
		Contact: ledger.Contact{Address: "1 MG Road", Email: "a@b.test"}}
	if _, err := l.SaveProfile(ctx, org, clerk, profile); !errors.Is(err, ledger.ErrForbidden) {
		t.Fatalf("a manager changed the profile: %v", err)
	}
	must[ledger.Profile](t)(l.SaveProfile(ctx, org, owner, profile))
	if got := must[ledger.Profile](t)(l.Profile(ctx, org)); got.Contact.Address != "1 MG Road" || !got.Configured {
		t.Fatalf("profile %+v", got)
	}

	customer := must[ledger.Party](t)(l.SaveParty(ctx, org, owner, "", ledger.Party{Kind: "CUSTOMER", Name: "Acme", Country: "IN", Region: "27", PaymentTerms: 30,
		Contact: ledger.Contact{TaxID: "27AAPFU0939F1ZV", Email: "pay@acme.test"}, Banking: ledger.Banking{AccountNumber: "123456789012"}}))
	if customer.Banking.AccountNumber != "••••9012" {
		t.Fatalf("not masked: %s", customer.Banking.AccountNumber)
	}
	// Nothing private is readable in the table.
	var sealed string
	if err := l.Store.QueryRowContext(ctx, l.Store.SQL("SELECT sealed FROM fin_parties WHERE party_id=?"), customer.ID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"27AAPFU0939F1ZV", "123456789012", "acme.test"} {
		if strings.Contains(sealed, secret) {
			t.Fatal("stored in clear: " + secret)
		}
	}
	// Saving the masked number back keeps the real one.
	must[ledger.Party](t)(l.SaveParty(ctx, org, owner, customer.ID, customer))
	if got := must[ledger.Party](t)(l.Party(ctx, org, owner, customer.ID, true)); got.Banking.AccountNumber != "123456789012" {
		t.Fatalf("account number %s", got.Banking.AccountNumber)
	}
	_, err := l.SaveParty(ctx, org, owner, "", ledger.Party{Kind: "CUSTOMER", Name: "Twin", Country: "IN", Region: "27", Contact: ledger.Contact{TaxID: "27AAPFU0939F1ZV"}})
	refused(t, err, "a duplicate GSTIN")
	vendor := must[ledger.Party](t)(l.SaveParty(ctx, org, owner, "", ledger.Party{Kind: "VENDOR", Name: "Builder", Country: "IN", Region: "29"}))

	input := ledger.DocumentInput{Kind: ledger.Invoice, PartyID: customer.ID, IssueDate: "2026-06-10",
		Lines: []ledger.DocumentLine{{Description: "Consulting", ItemCode: "998311", QuantityMilli: 2000, UnitPrice: 500000, TaxCode: "GST18"}}}
	draft := must[ledger.Document](t)(l.SaveDocument(ctx, org, clerk, "", input))
	if draft.SupplyType != "INTER_STATE" || draft.Total != 1180000 || draft.Number != "INV/26-27/00001" || draft.DueDate != "2026-07-10" {
		t.Fatalf("draft %+v", draft)
	}
	invoice := must[ledger.Document](t)(l.Approve(ctx, org, owner, draft.ID))
	if invoice.Status != ledger.Approved || invoice.Open != 1180000 || len(invoice.Taxes) != 1 || invoice.Taxes[0].Component != "IGST" {
		t.Fatalf("invoice %+v", invoice)
	}
	_, err = l.SaveDocument(ctx, org, owner, invoice.ID, input)
	refused(t, err, "editing an approved document")
	_, err = l.ReverseJournal(ctx, org, owner, invoice.JournalID, "")
	refused(t, err, "reversing a document's journal")

	bill := must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, "", ledger.DocumentInput{Kind: ledger.Bill, PartyID: vendor.ID, IssueDate: "2026-06-11", WithholdingCode: "CONTRACT",
		Lines: []ledger.DocumentLine{{Description: "Fit-out", QuantityMilli: 1000, UnitPrice: 4000000, TaxCode: "GST18"}}}))
	bill = must[ledger.Document](t)(l.Approve(ctx, org, owner, bill.ID))
	// 2% of 40 000 excluding GST; intra-state so CGST and SGST.
	if bill.Withholding != 80000 || bill.Open != 4720000-80000 || len(bill.Taxes) != 2 {
		t.Fatalf("bill %+v", bill)
	}

	bank := must[ledger.BankAccount](t)(l.CreateBankAccount(ctx, org, owner, ledger.Banking{BankName: "HDFC", AccountNumber: "50100012345678", IFSC: "HDFC0001234", Holder: "Books Co"}))
	receipt := must[ledger.Payment](t)(l.SavePayment(ctx, org, owner, ledger.Payment{Kind: ledger.Receipt, PartyID: customer.ID, AccountID: bank.AccountID, Date: "2026-06-20", Amount: 500000, Method: "UPI",
		Allocations: []ledger.Allocation{{DocumentID: invoice.ID, Amount: 500000}}}))
	if got := must[ledger.Document](t)(l.Document(ctx, org, invoice.ID)); got.Status != ledger.Partial || got.Open != 680000 {
		t.Fatalf("after receipt %+v", got)
	}
	_, err = l.SavePayment(ctx, org, owner, ledger.Payment{Kind: ledger.Receipt, PartyID: customer.ID, AccountID: bank.AccountID, Amount: 9000000, Method: "UPI",
		Allocations: []ledger.Allocation{{DocumentID: invoice.ID, Amount: 9000000}}})
	refused(t, err, "over-allocating")
	_, err = l.VoidDocument(ctx, org, owner, invoice.ID, "")
	refused(t, err, "voiding a paid invoice")

	credit := must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, "", ledger.DocumentInput{Kind: ledger.CreditNote, PartyID: customer.ID, IssueDate: "2026-06-21", OriginID: invoice.ID,
		Lines: []ledger.DocumentLine{{Description: "Discount", QuantityMilli: 1000, UnitPrice: 100000, TaxCode: "GST18"}}}))
	must[ledger.Document](t)(l.Approve(ctx, org, owner, credit.ID))
	if got := must[ledger.Document](t)(l.Document(ctx, org, invoice.ID)); got.Open != 680000-118000 {
		t.Fatalf("after credit note %+v", got)
	}

	more := must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, "", ledger.DocumentInput{Kind: ledger.CreditNote, PartyID: customer.ID, IssueDate: "2026-06-21", OriginID: invoice.ID,
		Lines: []ledger.DocumentLine{{Description: "Too much", QuantityMilli: 1000, UnitPrice: 950000, TaxCode: "GST18"}}}))
	_, err = l.Approve(ctx, org, owner, more.ID)
	refused(t, err, "credit notes adding up to more than the invoice")

	statement := []ledger.StatementLine{{Date: "2026-06-22", Amount: 500000, Description: "UPI Acme"}, {Date: "2026-06-23", Amount: -999, Description: "Charges"}}
	got := must[map[string]int](t)(l.ImportStatement(ctx, org, owner, bank.ID, statement))
	if got["matched"] != 1 {
		t.Fatalf("matched %+v", got)
	}
	_, err = l.ImportStatement(ctx, org, owner, bank.ID, statement)
	refused(t, err, "the same statement twice")
	refused(t, l.VoidPayment(ctx, org, owner, receipt.ID, ""), "voiding a reconciled receipt")
	rec := must[ledger.Reconciliation](t)(l.Reconciliation(ctx, org, bank.ID))
	for _, line := range rec.Lines {
		if line.JournalLineID != "" {
			if err := l.Match(ctx, org, owner, bank.ID, line.ID, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := l.VoidPayment(ctx, org, owner, receipt.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := must[ledger.Document](t)(l.Document(ctx, org, invoice.ID)); got.Open != 1180000-118000 {
		t.Fatalf("after void %+v", got)
	}
	payments, total, err := l.Payments(ctx, org, "", 10, 0)
	if err != nil || total != 1 || payments[0].Status != "VOID" {
		t.Fatalf("payments %+v %v", payments, err)
	}
	must[[]ledger.BankAccount](t)(l.BankAccounts(ctx, org))

	report := must[ledger.TaxReport](t)(l.TaxReport(ctx, org, ledger.Range{From: "2026-06-01", To: "2026-06-30"}))
	if report.Output != 180000-18000 || report.Input != 720000 || len(report.Withholding) != 1 {
		t.Fatalf("tax report %+v", report)
	}
	ageing := must[[]ledger.Ageing](t)(l.Ageing(ctx, org, ledger.Bill))
	if len(ageing) != 1 || ageing[0].Total != 4640000 {
		t.Fatalf("ageing %+v", ageing)
	}
	must[[]ledger.Month](t)(l.Monthly(ctx, org))

	file := ledger.Attachment{OwnerType: "document", OwnerID: invoice.ID, FileName: "po.pdf", Data: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 test"))}
	stored := must[ledger.Attachment](t)(l.Attach(ctx, org, owner, file))
	if back := must[ledger.Attachment](t)(l.Download(ctx, org, owner, stored.ID)); back.Data != file.Data || back.ContentType != "application/pdf" {
		t.Fatalf("attachment %+v", back)
	}
	file.Data = base64.StdEncoding.EncodeToString([]byte("<html><script>"))
	_, err = l.Attach(ctx, org, owner, file)
	refused(t, err, "an HTML attachment")

	var debit, creditSum int64
	for _, b := range must[[]ledger.Balance](t)(l.TrialBalance(ctx, org, ledger.Range{})) {
		debit, creditSum = debit+b.DebitMinor, creditSum+b.CreditMinor
	}
	if debit != creditSum {
		t.Fatalf("trial balance %d / %d", debit, creditSum)
	}

	// Segregation of duties.
	profile.RequireApproval = true
	must[ledger.Profile](t)(l.SaveProfile(ctx, org, owner, profile))
	own := must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, "", input))
	_, err = l.Approve(ctx, org, owner, own.ID)
	refused(t, err, "approving one's own document")
	other := must[ledger.Document](t)(l.SaveDocument(ctx, org, clerk, "", input))
	must[ledger.Document](t)(l.SaveDocument(ctx, org, owner, other.ID, input))
	_, err = l.Approve(ctx, org, owner, other.ID)
	refused(t, err, "approving one's own edit")

	log := must[ledger.AuditLog](t)(l.Audit(ctx, org, owner, 500, 0))
	if !log.Intact || log.Total < 15 {
		t.Fatalf("audit %+v", log)
	}
	if _, err := l.Store.ExecContext(ctx, l.Store.SQL("UPDATE fin_audit_log SET actor='someone-else' WHERE organization_id=? AND seq=3"), org.ID); err != nil {
		t.Fatal(err)
	}
	if log = must[ledger.AuditLog](t)(l.Audit(ctx, org, owner, 500, 0)); log.Intact || log.BrokenAt != 3 {
		t.Fatalf("tampering went unnoticed: %+v", log.BrokenAt)
	}
}

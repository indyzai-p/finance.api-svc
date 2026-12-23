package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"indyzai/finance/internal/rules"
)

// Document kinds.
const (
	Invoice    = "INVOICE"
	Bill       = "BILL"
	CreditNote = "CREDIT_NOTE" // lowers what a customer owes
	DebitNote  = "DEBIT_NOTE"  // lowers what is owed to a vendor
)

// Document statuses.
const (
	Draft    = "DRAFT"
	Approved = "APPROVED"
	Partial  = "PARTIAL"
	Paid     = "PAID"
	Void     = "VOID"
)

var prefixes = map[string]string{Invoice: "INV", Bill: "BIL", CreditNote: "CRN", DebitNote: "DBN"}

func purchase(kind string) bool { return kind == Bill || kind == DebitNote }
func note(kind string) bool     { return kind == CreditNote || kind == DebitNote }

// DocumentLine is one item. Quantity is in thousandths, amounts in minor units.
type DocumentLine struct {
	Description   string `json:"description"`
	ItemCode      string `json:"itemCode"`
	QuantityMilli int64  `json:"quantityMilli"`
	UnitPrice     int64  `json:"unitPrice"`
	Discount      int64  `json:"discount"`
	TaxCode       string `json:"taxCode"`
	AccountID     string `json:"accountId"`
	Net           int64  `json:"net"`
	Tax           int64  `json:"tax"`
}

// TaxAmount is one tax component of one line.
type TaxAmount struct {
	Line          int    `json:"line"`
	Component     string `json:"component"`
	RateBP        int64  `json:"rateBp"`
	Taxable       int64  `json:"taxable"`
	Amount        int64  `json:"amount"`
	ReverseCharge bool   `json:"reverseCharge"`
}

// DocumentInput is what a user enters; everything else is calculated from the rules.
type DocumentInput struct {
	Kind            string         `json:"kind"`
	PartyID         string         `json:"partyId"`
	IssueDate       string         `json:"issueDate"`
	DueDate         string         `json:"dueDate"`
	SupplyRegion    string         `json:"supplyRegion"`
	ReverseCharge   bool           `json:"reverseCharge"`
	WithholdingCode string         `json:"withholdingCode"`
	Reference       string         `json:"reference"`
	Notes           string         `json:"notes"`
	OriginID        string         `json:"originId"`
	Lines           []DocumentLine `json:"lines"`
}

// Document is an invoice, bill or note with its calculated amounts.
type Document struct {
	DocumentInput
	ID              string      `json:"id"`
	Number          string      `json:"number"`
	PartyName       string      `json:"partyName"`
	Status          string      `json:"status"`
	SupplyCountry   string      `json:"supplyCountry"`
	SupplyType      string      `json:"supplyType"`
	Currency        string      `json:"currency"`
	Subtotal        int64       `json:"subtotal"`
	TaxTotal        int64       `json:"taxTotal"`
	Total           int64       `json:"total"`
	WithholdingRate int64       `json:"withholdingRate"`
	Withholding     int64       `json:"withholding"`
	Settled         int64       `json:"settled"`
	Open            int64       `json:"open"`
	JournalID       string      `json:"journalId"`
	CreatedBy       string      `json:"createdBy"`
	ApprovedBy      string      `json:"approvedBy"`
	Taxes           []TaxAmount `json:"taxes"`
}

// due is what has to be paid.
func (d Document) due() int64 { return d.Total - d.Withholding }

// yearStart is the first day of the financial year that holds date.
func yearStart(date string, month int) time.Time {
	t, _ := time.Parse(time.DateOnly, date)
	year := t.Year()
	if int(t.Month()) < month {
		year--
	}
	return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
}

func yearLabel(date string, month int) string {
	y := yearStart(date, month).Year()
	if month == 1 {
		return fmt.Sprintf("%d", y)
	}
	return fmt.Sprintf("%02d-%02d", y%100, (y+1)%100)
}

// compute validates an input and calculates it. exclude is the document's own id.
func (l *Ledger) compute(ctx context.Context, r reader, org Organization, in DocumentInput, exclude string) (Document, Profile, error) {
	d := Document{DocumentInput: in, Currency: org.Currency, Status: Draft, Taxes: []TaxAmount{}}
	d.Lines = slices.Clone(in.Lines)
	d.Kind = strings.ToUpper(d.Kind)
	profile, err := l.profile(ctx, r, org)
	if err != nil {
		return d, profile, err
	}
	if !profile.Configured {
		return d, profile, Invalid("save your company profile (country and tax registration) first")
	}
	if prefixes[d.Kind] == "" {
		return d, profile, Invalid("unknown document type")
	}
	if d.IssueDate, err = parseDate(d.IssueDate, "issue date"); err != nil {
		return d, profile, err
	}
	party, err := l.party(ctx, r, org, d.PartyID)
	if err != nil {
		return d, profile, Invalid("choose a customer or vendor")
	}
	if purchase(d.Kind) && party.Kind == "CUSTOMER" || !purchase(d.Kind) && party.Kind == "VENDOR" {
		return d, profile, Invalid(party.Name + " is not set up for this kind of document")
	}
	d.PartyID, d.PartyName = party.ID, party.Name
	if d.DueDate == "" {
		t, _ := time.Parse(time.DateOnly, d.IssueDate)
		d.DueDate = t.AddDate(0, 0, party.PaymentTerms).Format(time.DateOnly)
	}
	if d.DueDate, err = parseDate(d.DueDate, "due date"); err != nil {
		return d, profile, err
	}
	if d.DueDate < d.IssueDate {
		return d, profile, Invalid("the due date is before the issue date")
	}
	if err := text(&d.Reference, "reference", 80); err != nil {
		return d, profile, err
	}
	if err := text(&d.Notes, "notes", 500); err != nil {
		return d, profile, err
	}
	pack, err := l.pack(ctx, r, org, profile.Country)
	if err != nil {
		return d, profile, err
	}
	if d.SupplyRegion != "" && party.Country == profile.Country && !pack.HasRegion(d.SupplyRegion) {
		return d, profile, Invalid("unknown place of supply")
	}
	treatment := pack.Treat(rules.Supply{
		Purchase: purchase(d.Kind), HomeCountry: profile.Country, HomeRegion: profile.Region,
		PartyCountry: party.Country, PartyRegion: party.Region, PartyHasTaxID: party.Contact.TaxID != "",
		PlaceRegion: d.SupplyRegion, ReverseCharge: d.ReverseCharge,
	})
	// A business that is not registered charges no tax on what it sells.
	if profile.TaxScheme == "UNREGISTERED" && !purchase(d.Kind) {
		treatment.Zero = true
	}
	d.SupplyType, d.ReverseCharge, d.SupplyCountry = treatment.Type, treatment.Reverse, profile.Country
	if !purchase(d.Kind) {
		d.SupplyCountry = party.Country
		if d.SupplyRegion == "" {
			d.SupplyRegion = party.Region
		}
	} else {
		d.SupplyRegion = profile.Region
	}

	if len(d.Lines) == 0 || len(d.Lines) > 100 {
		return d, profile, Invalid("enter 1 to 100 lines")
	}
	fallback := "sales"
	if purchase(d.Kind) {
		fallback = "purchases"
	}
	for i := range d.Lines {
		line := &d.Lines[i]
		if err := text(&line.Description, "description", 250); err != nil {
			return d, profile, err
		}
		if err := text(&line.ItemCode, "item code", 20); err != nil {
			return d, profile, err
		}
		if line.Description == "" || line.QuantityMilli <= 0 || line.QuantityMilli > 1e12 || line.UnitPrice < 0 || line.UnitPrice > maxAmount || line.Discount < 0 {
			return d, profile, Invalid(fmt.Sprintf("line %d needs a description, a quantity and a price", i+1))
		}
		if float64(line.QuantityMilli)/1000*float64(line.UnitPrice) > maxAmount {
			return d, profile, Invalid("the amount is too large")
		}
		gross := rules.MulDiv(line.QuantityMilli, line.UnitPrice, 1000)
		if line.Discount > gross {
			return d, profile, Invalid(fmt.Sprintf("line %d: the discount is more than the amount", i+1))
		}
		line.Net = gross - line.Discount
		j := slices.IndexFunc(pack.TaxCodes, func(c rules.Code) bool { return c.Code == line.TaxCode })
		if j < 0 {
			return d, profile, Invalid(fmt.Sprintf("line %d: choose a tax code", i+1))
		}
		rate, ok := rules.RateOn(pack.TaxCodes[j].Rates, d.IssueDate)
		if !ok {
			return d, profile, Invalid(line.TaxCode + " was not in force on " + d.IssueDate)
		}
		line.Tax = 0
		for _, part := range treatment.Split(line.Net, rate) {
			if part.RateBP == 0 {
				continue
			}
			d.Taxes = append(d.Taxes, TaxAmount{Line: i + 1, Component: part.Component, RateBP: part.RateBP, Taxable: line.Net, Amount: part.Amount, ReverseCharge: d.ReverseCharge})
			if !d.ReverseCharge {
				line.Tax += part.Amount
			}
		}
		if line.AccountID == "" {
			// The default account may not exist yet; it is created when the document is saved.
			line.AccountID = stableID(org.ID, "account/"+fallback)
			var existing string
			if r.QueryRowContext(ctx, l.Store.SQL("SELECT account_id FROM fin_accounts WHERE organization_id=? AND account_code=?"), org.ID, fallback).Scan(&existing) == nil {
				line.AccountID = existing
			}
		}
		d.Subtotal += line.Net
		d.TaxTotal += line.Tax
	}
	d.Total = d.Subtotal + d.TaxTotal
	if d.Total <= 0 || d.Total > maxAmount {
		return d, profile, Invalid("the total must be above zero")
	}

	d.Withholding, d.WithholdingRate = 0, 0
	if d.WithholdingCode != "" {
		if note(d.Kind) {
			return d, profile, Invalid("notes do not carry withholding")
		}
		i := slices.IndexFunc(pack.Withholding, func(w rules.Withholding) bool { return w.Code == d.WithholdingCode })
		if i < 0 {
			return d, profile, Invalid("unknown withholding code")
		}
		w := pack.Withholding[i]
		rate, ok := rules.RateOn(w.Rates, d.IssueDate)
		if !ok {
			return d, profile, Invalid(w.Code + " was not in force on " + d.IssueDate)
		}
		if org.Currency != pack.Currency {
			return d, profile, Invalid("withholding thresholds are in " + pack.Currency + ", which is not your ledger currency")
		}
		from := yearStart(d.IssueDate, profile.FiscalStartMonth)
		to := from.AddDate(1, 0, -1)
		if w.Period == "month" {
			t, _ := time.Parse(time.DateOnly, d.IssueDate)
			from = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
			to = from.AddDate(0, 1, -1)
		}
		var billed, withheld int64
		err := r.QueryRowContext(ctx, l.Store.SQL("SELECT COALESCE(SUM(subtotal),0),COALESCE(SUM(withholding),0) FROM fin_documents WHERE organization_id=? AND party_id=? AND kind=? AND withholding_code=? AND status IN ('APPROVED','PARTIAL','PAID') AND document_id<>? AND issue_date>=DATE(?) AND issue_date<=DATE(?)"),
			org.ID, party.ID, d.Kind, w.Code, exclude, from.Format(time.DateOnly), to.Format(time.DateOnly)).Scan(&billed, &withheld)
		if err != nil {
			return d, profile, err
		}
		d.WithholdingRate = rate
		d.Withholding = w.Due(d.Subtotal, billed, withheld, rate, factor(org.Precision))
	}
	d.Open = d.due()
	return d, profile, nil
}

// Preview calculates a document without saving it.
func (l *Ledger) Preview(ctx context.Context, org Organization, in DocumentInput) (Document, error) {
	d, _, err := l.compute(ctx, l.Store, org, in, "")
	return d, err
}

// writeLines stores the lines and taxes of a document.
func (l *Ledger) writeLines(ctx context.Context, tx *sql.Tx, org Organization, d *Document) error {
	for _, table := range []string{"fin_document_lines", "fin_document_taxes"} {
		if err := l.exec(ctx, tx, "DELETE FROM "+table+" WHERE organization_id=? AND document_id=?", org.ID, d.ID); err != nil {
			return err
		}
	}
	fallback := "sales"
	if purchase(d.Kind) {
		fallback = "purchases"
	}
	for i := range d.Lines {
		line := &d.Lines[i]
		if line.AccountID == stableID(org.ID, "account/"+fallback) {
			id, err := l.system(ctx, tx, org, fallback)
			if err != nil {
				return err
			}
			line.AccountID = id
		}
		account, err := l.findAccount(ctx, tx, org.ID, line.AccountID)
		if err != nil {
			return err
		}
		line.AccountID = account
		if err := l.exec(ctx, tx, "INSERT INTO fin_document_lines(line_id,organization_id,document_id,line_no,description,item_code,quantity_milli,unit_price,discount,tax_code,account_id,net,tax) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
			newID(), org.ID, d.ID, i+1, line.Description, nullable(line.ItemCode), line.QuantityMilli, line.UnitPrice, line.Discount, line.TaxCode, account, line.Net, line.Tax); err != nil {
			return err
		}
	}
	for _, t := range d.Taxes {
		if err := l.exec(ctx, tx, "INSERT INTO fin_document_taxes(document_tax_id,organization_id,document_id,line_no,component,rate_bp,taxable,amount,reverse_charge) VALUES(?,?,?,?,?,?,?,?,?)",
			newID(), org.ID, d.ID, t.Line, t.Component, t.RateBP, t.Taxable, t.Amount, flag(t.ReverseCharge)); err != nil {
			return err
		}
	}
	return nil
}

func (l *Ledger) storeTotals(ctx context.Context, tx *sql.Tx, org Organization, d Document) error {
	return l.exec(ctx, tx, "UPDATE fin_documents SET party_id=?,issue_date=DATE(?),due_date=DATE(?),supply_country=?,supply_region=?,supply_type=?,reverse_charge=?,subtotal=?,tax_total=?,total=?,withholding_code=?,withholding_rate=?,withholding=?,reference=?,notes=?,origin_id=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND document_id=?",
		d.PartyID, d.IssueDate, d.DueDate, d.SupplyCountry, nullable(d.SupplyRegion), d.SupplyType, flag(d.ReverseCharge), d.Subtotal, d.TaxTotal, d.Total,
		nullable(d.WithholdingCode), d.WithholdingRate, d.Withholding, nullable(d.Reference), nullable(d.Notes), nullable(d.OriginID), org.ID, d.ID)
}

// SaveDocument creates a draft (empty id) or changes one.
func (l *Ledger) SaveDocument(ctx context.Context, org Organization, a Actor, id string, in DocumentInput) (Document, error) {
	var out Document
	err := l.change(ctx, org, func(tx *sql.Tx) error {
		var old Document
		var err error
		if id != "" {
			if old, err = l.document(ctx, tx, org, id); err != nil {
				return err
			}
			if old.Status != Draft {
				return Invalid("only drafts can be changed")
			}
			if !strings.EqualFold(in.Kind, old.Kind) {
				return Invalid("the document type cannot change")
			}
		}
		d, profile, err := l.compute(ctx, tx, org, in, id)
		if err != nil {
			return err
		}
		if note(d.Kind) {
			origin, err := l.document(ctx, tx, org, d.OriginID)
			if err != nil || origin.PartyID != d.PartyID || purchase(origin.Kind) != purchase(d.Kind) || note(origin.Kind) || origin.Status == Draft || origin.Status == Void {
				return Invalid("choose the approved document of this party that the note corrects")
			}
		} else {
			d.OriginID = ""
		}
		d.ID, d.CreatedBy = old.ID, a.ID
		d.Number = old.Number
		if id == "" {
			d.ID = newID()
			year := yearLabel(d.IssueDate, profile.FiscalStartMonth)
			n, err := l.next(ctx, tx, org, d.Kind+"/"+year)
			if err != nil {
				return err
			}
			d.Number = fmt.Sprintf("%s/%s/%05d", prefixes[d.Kind], year, n)
			if err := l.exec(ctx, tx, "INSERT INTO fin_documents(document_id,organization_id,kind,number,party_id,issue_date,due_date,status,supply_country,supply_type,reverse_charge,currency_code,subtotal,tax_total,total,withholding_rate,withholding,settled,created_by) VALUES(?,?,?,?,?,DATE(?),DATE(?),'DRAFT',?,?,0,?,0,0,0,0,0,0,?)",
				d.ID, org.ID, d.Kind, d.Number, d.PartyID, d.IssueDate, d.DueDate, d.SupplyCountry, d.SupplyType, org.Currency, a.ID); err != nil {
				return err
			}
		} else if err := l.exec(ctx, tx, "UPDATE fin_documents SET created_by=? WHERE organization_id=? AND document_id=?", a.ID, org.ID, d.ID); err != nil {
			// Whoever last changed a draft counts as its author, so nobody approves their own entry.
			return err
		}
		if err := l.writeLines(ctx, tx, org, &d); err != nil {
			return err
		}
		if err := l.storeTotals(ctx, tx, org, d); err != nil {
			return err
		}
		out = d
		action, before := "create", any(nil)
		if id != "" {
			action, before = "update", old
		}
		return l.audit(ctx, tx, org, a, action, "document", d.ID, before, d)
	})
	return out, err
}

// DeleteDraft removes a draft. Its number is not reused; the audit log keeps the content.
func (l *Ledger) DeleteDraft(ctx context.Context, org Organization, a Actor, id string) error {
	return l.change(ctx, org, func(tx *sql.Tx) error {
		d, err := l.document(ctx, tx, org, id)
		if err != nil {
			return err
		}
		// Issued numbers must stay in sequence, so sales documents are voided, never removed.
		if d.Status != Draft || !purchase(d.Kind) {
			return Invalid("only draft bills and debit notes can be deleted; void sales documents")
		}
		for _, table := range []string{"fin_document_lines", "fin_document_taxes", "fin_documents"} {
			if err := l.exec(ctx, tx, "DELETE FROM "+table+" WHERE organization_id=? AND document_id=?", org.ID, d.ID); err != nil {
				return err
			}
		}
		return l.audit(ctx, tx, org, a, "delete", "document", d.ID, d, nil)
	})
}

// postingsFor is the journal a document makes.
func (l *Ledger) postingsFor(ctx context.Context, tx *sql.Tx, org Organization, d Document) (postings, error) {
	var p postings
	buy := purchase(d.Kind)
	// sign is +1 where the document's natural side is a debit of the party account.
	sign := int64(1)
	if note(d.Kind) {
		sign = -1
	}
	control, withheld := "accounts-receivable", "tds-receivable"
	if buy {
		control, withheld = "payables", "tds-payable"
		sign = -sign
	}
	account, err := l.system(ctx, tx, org, control)
	if err != nil {
		return p, err
	}
	p.add(account, sign*d.due())
	if d.Withholding != 0 {
		id, err := l.system(ctx, tx, org, withheld)
		if err != nil {
			return p, err
		}
		p.add(id, sign*d.Withholding)
	}
	for _, line := range d.Lines {
		p.add(line.AccountID, -sign*line.Net)
	}
	for _, t := range d.Taxes {
		// A seller posts nothing for tax the buyer accounts for.
		if t.ReverseCharge && !buy {
			continue
		}
		code, name, kind := "output-"+strings.ToLower(t.Component), "Output "+t.Component, "LIABILITY"
		if buy {
			code, name, kind = "input-"+strings.ToLower(t.Component), "Input "+t.Component, "ASSET"
		}
		id, err := l.account(ctx, tx, org, code, name, kind)
		if err != nil {
			return p, err
		}
		p.add(id, -sign*t.Amount)
		if t.ReverseCharge {
			owed, err := l.account(ctx, tx, org, "rcm-"+strings.ToLower(t.Component), "Reverse charge "+t.Component+" payable", "LIABILITY")
			if err != nil {
				return p, err
			}
			p.add(owed, sign*t.Amount)
		}
	}
	return p, nil
}

func status(d Document) string {
	switch {
	case d.Settled >= d.due():
		return Paid
	case d.Settled > 0:
		return Partial
	}
	return Approved
}

func (l *Ledger) settle(ctx context.Context, tx *sql.Tx, org Organization, d Document, amount int64) error {
	d.Settled += amount
	return l.exec(ctx, tx, "UPDATE fin_documents SET settled=?,status=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND document_id=?", d.Settled, status(d), org.ID, d.ID)
}

// Approve recalculates a draft, posts it to the ledger and locks it.
func (l *Ledger) Approve(ctx context.Context, org Organization, a Actor, id string) (Document, error) {
	err := l.change(ctx, org, func(tx *sql.Tx) error {
		stored, err := l.document(ctx, tx, org, id)
		if err != nil {
			return err
		}
		if stored.Status != Draft {
			return Invalid("the document is not a draft")
		}
		if err := l.unfiled(ctx, tx, org, stored.Kind, stored.IssueDate); err != nil {
			return err
		}
		d, profile, err := l.compute(ctx, tx, org, stored.DocumentInput, stored.ID)
		if err != nil {
			return err
		}
		if profile.RequireApproval {
			if !a.Admin() {
				return ErrForbidden
			}
			if stored.CreatedBy == a.ID {
				return Invalid("someone other than the person who entered the document must approve it")
			}
		}
		d.ID, d.Number = stored.ID, stored.Number
		if err := l.writeLines(ctx, tx, org, &d); err != nil {
			return err
		}
		if err := l.storeTotals(ctx, tx, org, d); err != nil {
			return err
		}
		p, err := l.postingsFor(ctx, tx, org, d)
		if err != nil {
			return err
		}
		journal, err := l.post(ctx, tx, org, "doc-"+d.ID, d.IssueDate, d.Number+" "+d.PartyName, p)
		if err != nil {
			return err
		}
		applied := int64(0)
		if note(d.Kind) {
			origin, err := l.document(ctx, tx, org, d.OriginID)
			if err != nil || origin.Status == Void {
				return Invalid("the corrected document is no longer open")
			}
			var noted int64
			if err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT COALESCE(SUM(total),0) FROM fin_documents WHERE organization_id=? AND origin_id=? AND status IN ('APPROVED','PARTIAL','PAID')"), org.ID, origin.ID).Scan(&noted); err != nil {
				return err
			}
			if noted+d.Total > origin.Total {
				return Invalid("the notes would be larger than the document they correct")
			}
			applied = max(0, min(d.Total, origin.due()-origin.Settled))
			if err := l.settle(ctx, tx, org, origin, applied); err != nil {
				return err
			}
		}
		d.Settled = applied
		if err := l.exec(ctx, tx, "UPDATE fin_documents SET status=?,settled=?,journal_id=?,approved_by=? WHERE organization_id=? AND document_id=?", status(d), applied, journal, a.ID, org.ID, d.ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "approve", "document", d.ID, nil, map[string]any{"number": d.Number, "total": d.Total, "journal": journal})
	})
	if err != nil {
		return Document{}, err
	}
	return l.Document(ctx, org, id)
}

// VoidDocument cancels a document with a reversing journal; a draft is just marked void.
func (l *Ledger) VoidDocument(ctx context.Context, org Organization, a Actor, id, date string) (Document, error) {
	date, err := postingDate(date)
	if err != nil {
		return Document{}, err
	}
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		d, err := l.document(ctx, tx, org, id)
		if err != nil {
			return err
		}
		if d.Status == Void {
			return nil
		}
		journal := ""
		if d.Status != Draft {
			if err := l.unfiled(ctx, tx, org, d.Kind, d.IssueDate); err != nil {
				return err
			}
			paid, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_allocations a JOIN fin_payments p ON p.payment_id=a.payment_id WHERE a.organization_id=? AND a.document_id=? AND p.status='POSTED'", org.ID, d.ID)
			if err != nil {
				return err
			}
			notes, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_documents WHERE organization_id=? AND origin_id=? AND status IN ('APPROVED','PARTIAL','PAID')", org.ID, d.ID)
			if err != nil {
				return err
			}
			if paid+notes > 0 {
				return Invalid("void its payments and notes first")
			}
			if journal, err = l.reverse(ctx, tx, org, d.JournalID, "void-doc-"+d.ID, date, "Void "+d.Number); err != nil {
				return err
			}
			if note(d.Kind) {
				origin, err := l.document(ctx, tx, org, d.OriginID)
				if err != nil {
					return err
				}
				if err := l.settle(ctx, tx, org, origin, -d.Settled); err != nil {
					return err
				}
			}
		}
		if err := l.exec(ctx, tx, "UPDATE fin_documents SET status='VOID',settled=0,void_journal_id=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND document_id=?", nullable(journal), org.ID, d.ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "void", "document", d.ID, map[string]any{"status": d.Status}, map[string]any{"number": d.Number, "date": date})
	})
	if err != nil {
		return Document{}, err
	}
	return l.Document(ctx, org, id)
}

const documentColumns = "d.document_id,d.kind,d.number,d.party_id,p.name,d.issue_date,d.due_date,d.status,d.supply_country,d.supply_region,d.supply_type,d.reverse_charge,d.currency_code,d.subtotal,d.tax_total,d.total,d.withholding_code,d.withholding_rate,d.withholding,d.settled,d.reference,d.notes,d.origin_id,d.journal_id,d.created_by,d.approved_by"

func (l *Ledger) documents(ctx context.Context, r reader, org Organization, tail string, args ...any) ([]Document, error) {
	out := []Document{}
	err := l.query(ctx, r, "SELECT "+documentColumns+" FROM fin_documents d JOIN fin_parties p ON p.party_id=d.party_id WHERE d.organization_id=?"+tail, append([]any{org.ID}, args...), func(rows *sql.Rows) error {
		var d Document
		var issue, due time.Time
		var region, code, reference, notes, origin, journal, approved sql.NullString
		var reverse int
		if err := rows.Scan(&d.ID, &d.Kind, &d.Number, &d.PartyID, &d.PartyName, &issue, &due, &d.Status, &d.SupplyCountry, &region, &d.SupplyType, &reverse,
			&d.Currency, &d.Subtotal, &d.TaxTotal, &d.Total, &code, &d.WithholdingRate, &d.Withholding, &d.Settled, &reference, &notes, &origin, &journal, &d.CreatedBy, &approved); err != nil {
			return err
		}
		d.IssueDate, d.DueDate, d.ReverseCharge = issue.Format(time.DateOnly), due.Format(time.DateOnly), reverse == 1
		d.SupplyRegion, d.WithholdingCode, d.Reference, d.Notes = region.String, code.String, reference.String, notes.String
		d.OriginID, d.JournalID, d.ApprovedBy = origin.String, journal.String, approved.String
		if d.Status != Void {
			d.Open = d.due() - d.Settled
			if note(d.Kind) && d.Status != Draft {
				d.Open = d.Total - d.Settled
			}
		}
		d.Lines, d.Taxes = []DocumentLine{}, []TaxAmount{}
		out = append(out, d)
		return nil
	})
	return out, err
}

func (l *Ledger) document(ctx context.Context, r reader, org Organization, id string) (Document, error) {
	list, err := l.documents(ctx, r, org, " AND d.document_id=?", strings.ToLower(id))
	if err != nil || len(list) == 0 {
		if err == nil {
			err = ErrNotFound
		}
		return Document{}, err
	}
	d := list[0]
	err = l.query(ctx, r, "SELECT description,item_code,quantity_milli,unit_price,discount,tax_code,account_id,net,tax FROM fin_document_lines WHERE organization_id=? AND document_id=? ORDER BY line_no", []any{org.ID, d.ID}, func(rows *sql.Rows) error {
		var v DocumentLine
		var item sql.NullString
		err := rows.Scan(&v.Description, &item, &v.QuantityMilli, &v.UnitPrice, &v.Discount, &v.TaxCode, &v.AccountID, &v.Net, &v.Tax)
		v.ItemCode = item.String
		d.Lines = append(d.Lines, v)
		return err
	})
	if err != nil {
		return d, err
	}
	err = l.query(ctx, r, "SELECT line_no,component,rate_bp,taxable,amount,reverse_charge FROM fin_document_taxes WHERE organization_id=? AND document_id=? ORDER BY line_no,component", []any{org.ID, d.ID}, func(rows *sql.Rows) error {
		var t TaxAmount
		var reverse int
		err := rows.Scan(&t.Line, &t.Component, &t.RateBP, &t.Taxable, &t.Amount, &reverse)
		t.ReverseCharge = reverse == 1
		d.Taxes = append(d.Taxes, t)
		return err
	})
	return d, err
}

// Document is one document with its lines and taxes.
func (l *Ledger) Document(ctx context.Context, org Organization, id string) (Document, error) {
	return l.document(ctx, l.Store, org, id)
}

// Documents lists documents of one kind, or all, newest first.
func (l *Ledger) Documents(ctx context.Context, org Organization, kind string, limit, offset int) ([]Document, int, error) {
	where, args := "", []any{}
	if kind != "" {
		where, args = " AND d.kind=?", []any{strings.ToUpper(kind)}
	}
	total, err := l.count(ctx, l.Store, "SELECT COUNT(*) FROM fin_documents d WHERE d.organization_id=?"+where, append([]any{org.ID}, args...)...)
	if err != nil {
		return nil, 0, err
	}
	out, err := l.documents(ctx, l.Store, org, where+" ORDER BY d.issue_date DESC,d.number DESC"+l.Store.Page(limit, offset), args...)
	return out, total, err
}

package ledger

// Point-of-sale bills and refunds as the GST returns need them. The POS sends the detail with the
// accounting event; it is kept here because finance cannot read POS records.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"indyzai/finance/internal/rules"
)

// Document types of an event's GST detail.
const (
	POSInvoice    = "INVOICE"
	POSCreditNote = "CREDIT_NOTE"
)

// EventGST describes a retail sale or refund. Amounts are in minor units.
type EventGST struct {
	DocumentType   string `json:"documentType"`
	DocumentNumber string `json:"documentNumber"`
	// The bill a credit note returns goods of.
	OriginalNumber string `json:"originalNumber,omitempty"`
	OriginalDate   string `json:"originalDate,omitempty"`
	OriginalValue  int64  `json:"originalValue,omitempty"`
	BuyerGSTIN     string `json:"buyerGstin,omitempty"`
	// PlaceOfSupply is a GST state code; empty is the seller's own state (a sale over the counter).
	PlaceOfSupply string         `json:"placeOfSupply,omitempty"`
	Value         int64          `json:"value"`
	Lines         []EventGSTLine `json:"lines"`
}

// EventGSTLine is one billed item.
type EventGSTLine struct {
	HSN           string `json:"hsn,omitempty"`
	Description   string `json:"description"`
	Unit          string `json:"unit,omitempty"`
	QuantityMilli int64  `json:"quantityMilli"`
	RateBP        int64  `json:"rateBp"`
	Taxable       int64  `json:"taxable"`
	CGST          int64  `json:"cgst"`
	SGST          int64  `json:"sgst"`
	IGST          int64  `json:"igst"`
}

// validateGST checks the detail against the journal: its tax is what the journal credits to sales tax.
func (e Event) validateGST() error {
	g := e.GST
	bad := Invalid("invalid GST detail in accounting event")
	if e.Version < 3 || (g.DocumentType != POSInvoice && g.DocumentType != POSCreditNote) || g.DocumentNumber == "" || len(g.DocumentNumber) > 40 || len(g.Lines) == 0 || len(g.Lines) > 500 || g.Value < 0 {
		return bad
	}
	if g.OriginalDate != "" {
		if _, err := parseDate(g.OriginalDate, "originalDate"); err != nil {
			return err
		}
	}
	var tax int64
	for _, l := range g.Lines {
		if l.RateBP < 0 || l.RateBP > 10000 || l.Taxable < 0 || l.CGST < 0 || l.SGST < 0 || l.IGST < 0 || l.QuantityMilli < 0 {
			return bad
		}
		tax += l.CGST + l.SGST + l.IGST
	}
	var posted int64
	for _, l := range e.Lines {
		if l.Account == "sales-tax" {
			posted += l.Credit - l.Debit
		}
	}
	if g.DocumentType == POSCreditNote {
		posted = -posted
	}
	if tax != posted {
		return Invalid("the GST detail does not add up to the sales tax of the event")
	}
	return nil
}

// recordPOSSale keeps the detail of a GST-registered Indian ledger and splits the event's sales tax
// into the output account of each head. It reports false for a bill that is already recorded.
func (l *Ledger) recordPOSSale(ctx context.Context, tx *sql.Tx, org Organization, e *Event) (bool, error) {
	// The profile's country and scheme are stored in the clear; the worker has no encryption keys.
	var country, scheme string
	err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT country,tax_scheme FROM fin_org_profiles WHERE organization_id=?"), org.ID).Scan(&country, &scheme)
	if err == sql.ErrNoRows {
		country, scheme, err = currencyCountry[org.Currency], "REGISTERED", nil
	}
	if err != nil || org.Currency != "INR" || country != "IN" || scheme != "REGISTERED" {
		return true, err
	}
	document := strings.ToLower(e.DocumentID)
	n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_pos_sales WHERE organization_id=? AND document_id=?", org.ID, document)
	if err != nil || n > 0 {
		return false, err
	}

	var cgst, sgst, igst int64
	for _, line := range e.GST.Lines {
		cgst, sgst, igst = cgst+line.CGST, sgst+line.SGST, igst+line.IGST
	}
	lines := make([]EventLine, 0, len(e.Lines)+2)
	for _, line := range e.Lines {
		if line.Account != "sales-tax" {
			lines = append(lines, line)
		}
	}
	for _, head := range []struct {
		component string
		amount    int64
	}{{"CGST", cgst}, {"SGST", sgst}, {"IGST", igst}} {
		if head.amount == 0 {
			continue
		}
		code := "output-" + strings.ToLower(head.component)
		if _, err := l.account(ctx, tx, org, code, "Output "+head.component, "LIABILITY"); err != nil {
			return false, err
		}
		line := EventLine{Account: code, AccountType: "LIABILITY", Credit: head.amount}
		if e.GST.DocumentType == POSCreditNote {
			line.Debit, line.Credit = head.amount, 0
		}
		lines = append(lines, line)
	}
	e.Lines = lines

	// A bill that arrives after its month is filed is reported in the next month that is not.
	report := e.PostingDate
	for range 120 {
		filed, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_tax_filings WHERE organization_id=? AND tax_type IN (?,?) AND status='FILED' AND period_from<=DATE(?) AND period_to>=DATE(?)",
			org.ID, GSTR1, GSTR3B, report, report)
		if err != nil {
			return false, err
		}
		if filed == 0 {
			break
		}
		t, err := time.Parse(time.DateOnly, report)
		if err != nil {
			return false, err
		}
		report = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	}
	detail, err := json.Marshal(e.GST)
	if err != nil {
		return false, err
	}
	return true, l.exec(ctx, tx, "INSERT INTO fin_pos_sales(organization_id,document_id,posting_date,report_date,detail) VALUES(?,?,DATE(?),DATE(?),?)",
		org.ID, document, e.PostingDate, report, string(detail))
}

// posMonth is a month's point-of-sale bills in the shape of documents, with what documents do not say.
type posMonth struct {
	docs    []Document
	gstins  map[string]string   // by party id
	series  map[string]string   // number prefix by document id
	units   map[string]string   // unit quantity code by document id and line index
	origins map[string]Document // the bill a credit note returns, by the note's id
	late    int                 // bills of an earlier, filed month
	offRate int                 // lines whose tax is not their rate on their taxable value
}

// unitCodes maps the POS unit codes that have a different unit quantity code on the portal.
var unitCodes = map[string]string{
	"KG": "KGS", "KGS": "KGS", "G": "GMS", "GM": "GMS", "GMS": "GMS", "L": "LTR", "LTR": "LTR", "ML": "MLT",
	"M": "MTR", "MTR": "MTR", "PC": "PCS", "PCS": "PCS", "BOX": "BOX", "DOZ": "DOZ", "PKT": "PAC", "PAC": "PAC",
}

// numberBefore orders numbers of one series, whose sequence widens past its padding.
func numberBefore(a, b string) bool { return len(a) < len(b) || len(a) == len(b) && a < b }

func (l *Ledger) posSales(ctx context.Context, org Organization, region, from, to string) (posMonth, error) {
	out := posMonth{gstins: map[string]string{}, series: map[string]string{}, units: map[string]string{}, origins: map[string]Document{}}
	err := l.query(ctx, l.Store, "SELECT document_id,posting_date,detail FROM fin_pos_sales WHERE organization_id=? AND report_date>=DATE(?) AND report_date<=DATE(?) ORDER BY posting_date,document_id",
		[]any{org.ID, from, to}, func(rows *sql.Rows) error {
			var id, detail string
			var posted time.Time
			if err := rows.Scan(&id, &posted, &detail); err != nil {
				return err
			}
			var g EventGST
			if err := json.Unmarshal([]byte(detail), &g); err != nil {
				return err
			}
			id = "pos:" + id
			date := posted.Format(time.DateOnly)
			if date < from {
				out.late++
			}
			d := Document{ID: id, Number: g.DocumentNumber, Status: Approved, Total: g.Value}
			d.Kind, d.IssueDate, d.PartyID = Invoice, date, id
			if g.DocumentType == POSCreditNote {
				d.Kind = CreditNote
				out.origins[id] = Document{Total: g.OriginalValue, DocumentInput: DocumentInput{IssueDate: g.OriginalDate}}
			}
			out.gstins[id] = g.BuyerGSTIN
			if i := strings.LastIndex(g.DocumentNumber, "-"); i >= 0 {
				out.series[id] = g.DocumentNumber[:i+1]
			} else {
				out.series[id] = "POS"
			}
			d.SupplyRegion, d.SupplyType = g.PlaceOfSupply, rules.IntraState
			if d.SupplyRegion == "" {
				d.SupplyRegion = region
			}
			for i, line := range g.Lines {
				if line.IGST > 0 || d.SupplyRegion != region {
					d.SupplyType = rules.InterState
				}
				d.Lines = append(d.Lines, DocumentLine{Description: line.Description, ItemCode: line.HSN, QuantityMilli: line.QuantityMilli, Net: line.Taxable})
				if unit, ok := unitCodes[strings.ToUpper(line.Unit)]; ok {
					out.units[id+"/"+strconv.Itoa(i)] = unit
				}
				if line.RateBP == 0 {
					continue
				}
				// Allow a rupee for rounding.
				if diff := line.CGST + line.SGST + line.IGST - (line.Taxable*line.RateBP+5000)/10000; diff > 100 || diff < -100 {
					out.offRate++
				}
				add := func(component string, rate, amount int64) {
					d.Taxes = append(d.Taxes, TaxAmount{Line: i + 1, Component: component, RateBP: rate, Taxable: line.Taxable, Amount: amount})
				}
				if d.SupplyType == rules.InterState {
					add("IGST", line.RateBP, line.IGST)
				} else {
					add("CGST", line.RateBP/2, line.CGST)
					add("SGST", line.RateBP-line.RateBP/2, line.SGST)
				}
			}
			out.docs = append(out.docs, d)
			return nil
		})
	return out, err
}

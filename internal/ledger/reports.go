package ledger

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"
)

// Ageing is what one party still owes, or is owed, by days overdue.
type Ageing struct {
	PartyID string `json:"partyId"`
	Party   string `json:"party"`
	// Buckets are not yet due, then 1–30, 31–60, 61–90 and over 90 days late.
	Buckets [5]int64 `json:"buckets"`
	Total   int64    `json:"total"`
}

func bucket(days int) int {
	switch {
	case days <= 0:
		return 0
	case days <= 30:
		return 1
	case days <= 60:
		return 2
	case days <= 90:
		return 3
	}
	return 4
}

// Ageing totals the open invoices (or bills) by party as of today.
func (l *Ledger) Ageing(ctx context.Context, org Organization, kind string) ([]Ageing, error) {
	kind = strings.ToUpper(kind)
	if kind != Bill {
		kind = Invoice
	}
	docs, err := l.documents(ctx, l.Store, org, " AND d.kind=? AND d.status IN ('APPROVED','PARTIAL') ORDER BY p.name", kind)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(24 * time.Hour)
	out := []Ageing{}
	at := map[string]int{}
	for _, d := range docs {
		i, ok := at[d.PartyID]
		if !ok {
			i = len(out)
			at[d.PartyID] = i
			out = append(out, Ageing{PartyID: d.PartyID, Party: d.PartyName})
		}
		due, _ := time.Parse(time.DateOnly, d.DueDate)
		out[i].Buckets[bucket(int(now.Sub(due).Hours()/24))] += d.Open
		out[i].Total += d.Open
	}
	return out, nil
}

// TaxRow totals one tax component. Notes count negatively.
type TaxRow struct {
	Direction     string `json:"direction"` // OUTPUT or INPUT
	SupplyType    string `json:"supplyType"`
	Component     string `json:"component"`
	RateBP        int64  `json:"rateBp"`
	ReverseCharge bool   `json:"reverseCharge"`
	Taxable       int64  `json:"taxable"`
	Amount        int64  `json:"amount"`
}

// TaxDocument is a sale or purchase as a return lists it.
type TaxDocument struct {
	Number     string `json:"number"`
	Kind       string `json:"kind"`
	Date       string `json:"date"`
	Party      string `json:"party"`
	TaxID      string `json:"taxId"`
	Place      string `json:"place"`
	SupplyType string `json:"supplyType"`
	Taxable    int64  `json:"taxable"`
	Tax        int64  `json:"tax"`
	Total      int64  `json:"total"`
}

// Box is one figure of a return form.
type Box struct {
	Code   string `json:"code"`
	Label  string `json:"label"`
	Amount int64  `json:"amount"`
}

// Withheld is one line of the withholding register.
type Withheld struct {
	Kind   string `json:"kind"`
	Number string `json:"number"`
	Date   string `json:"date"`
	Party  string `json:"party"`
	TaxID  string `json:"taxId"`
	Code   string `json:"code"`
	RateBP int64  `json:"rateBp"`
	Base   int64  `json:"base"`
	Amount int64  `json:"amount"`
}

// TaxReport summarizes the tax of approved documents over a period.
type TaxReport struct {
	Country     string        `json:"country"`
	Output      int64         `json:"output"`
	Input       int64         `json:"input"`
	Reverse     int64         `json:"reverseCharge"`
	Payable     int64         `json:"payable"`
	Rows        []TaxRow      `json:"rows"`
	Boxes       []Box         `json:"boxes"`
	Documents   []TaxDocument `json:"documents"`
	Withholding []Withheld    `json:"withholding"`
}

// TaxReport builds the figures a return needs. It is a working paper, not a filed return.
func (l *Ledger) TaxReport(ctx context.Context, org Organization, span Range) (TaxReport, error) {
	out := TaxReport{Rows: []TaxRow{}, Boxes: []Box{}, Documents: []TaxDocument{}, Withholding: []Withheld{}}
	profile, err := l.profile(ctx, l.Store, org)
	if err != nil {
		return out, err
	}
	out.Country = profile.Country
	where, args, err := span.clause("d.issue_date")
	if err != nil {
		return out, err
	}
	docs, err := l.documents(ctx, l.Store, org, where+" AND d.status IN ('APPROVED','PARTIAL','PAID') ORDER BY d.issue_date,d.number", args...)
	if err != nil {
		return out, err
	}
	taxes := map[string][]TaxAmount{}
	err = l.query(ctx, l.Store, "SELECT t.document_id,t.component,t.rate_bp,t.taxable,t.amount,t.reverse_charge FROM fin_document_taxes t JOIN fin_documents d ON d.document_id=t.document_id WHERE d.organization_id=?"+where+" AND d.status IN ('APPROVED','PARTIAL','PAID')", append([]any{org.ID}, args...), func(rows *sql.Rows) error {
		var id string
		var t TaxAmount
		var reverse int
		err := rows.Scan(&id, &t.Component, &t.RateBP, &t.Taxable, &t.Amount, &reverse)
		t.ReverseCharge = reverse == 1
		taxes[id] = append(taxes[id], t)
		return err
	})
	if err != nil {
		return out, err
	}
	parties, err := l.parties(ctx, l.Store, org, "")
	if err != nil {
		return out, err
	}
	taxID := map[string]string{}
	for _, p := range parties {
		taxID[p.ID] = p.Contact.TaxID
	}

	// Totals of the taxable value and tax of documents, for the boxes.
	var sales, salesTax, zeroSales, purchases, inwardReverse, inwardReverseTax, inputTax int64
	rows := map[TaxRow]*TaxRow{}
	for _, d := range docs {
		sign := int64(1)
		if note(d.Kind) {
			sign = -1
		}
		direction := "OUTPUT"
		if purchase(d.Kind) {
			direction = "INPUT"
		}
		var tax int64
		for _, t := range taxes[d.ID] {
			key := TaxRow{Direction: direction, SupplyType: d.SupplyType, Component: t.Component, RateBP: t.RateBP, ReverseCharge: t.ReverseCharge}
			row := rows[key]
			if row == nil {
				v := key
				row = &v
				rows[key] = row
			}
			row.Taxable += sign * t.Taxable
			row.Amount += sign * t.Amount
			tax += sign * t.Amount
			switch {
			case direction == "OUTPUT" && !t.ReverseCharge:
				out.Output += sign * t.Amount
			case direction == "INPUT":
				out.Input += sign * t.Amount
				if t.ReverseCharge {
					out.Reverse += sign * t.Amount
				}
			}
		}
		net := sign * d.Subtotal
		if direction == "OUTPUT" {
			sales += net
			if d.ReverseCharge {
				tax = 0
			}
			salesTax += tax
			if tax == 0 {
				zeroSales += net
			}
		} else {
			purchases += net
			inputTax += tax
			if d.ReverseCharge {
				inwardReverse += net
				inwardReverseTax += tax
			}
		}
		out.Documents = append(out.Documents, TaxDocument{Number: d.Number, Kind: d.Kind, Date: d.IssueDate, Party: d.PartyName, TaxID: taxID[d.PartyID], Place: d.SupplyRegion, SupplyType: d.SupplyType, Taxable: net, Tax: tax, Total: sign * d.Total})
		if d.Withholding != 0 {
			out.Withholding = append(out.Withholding, Withheld{Kind: d.Kind, Number: d.Number, Date: d.IssueDate, Party: d.PartyName, TaxID: taxID[d.PartyID], Code: d.WithholdingCode, RateBP: d.WithholdingRate, Base: d.Subtotal, Amount: d.Withholding})
		}
	}
	out.Payable = out.Output + out.Reverse - out.Input
	for _, r := range rows {
		out.Rows = append(out.Rows, *r)
	}
	slices.SortFunc(out.Rows, func(a, b TaxRow) int {
		return strings.Compare(a.Direction+a.SupplyType+a.Component+string(rune(a.RateBP)), b.Direction+b.SupplyType+b.Component+string(rune(b.RateBP)))
	})
	switch profile.Country {
	case "IN": // GSTR-3B
		out.Boxes = []Box{
			{"3.1(a)", "Outward taxable supplies: value", sales - zeroSales}, {"3.1(a) tax", "Outward taxable supplies: tax", salesTax},
			{"3.1(b)", "Zero rated, nil rated and exempt outward supplies", zeroSales},
			{"3.1(d)", "Inward supplies liable to reverse charge: value", inwardReverse}, {"3.1(d) tax", "Reverse charge tax", inwardReverseTax},
			{"4(A)", "Input tax credit available", inputTax},
		}
	case "GB": // VAT return
		due := salesTax + inwardReverseTax
		out.Boxes = []Box{{"1", "VAT due on sales and reverse charges", due}, {"3", "Total VAT due", due}, {"4", "VAT reclaimed on purchases", inputTax},
			{"5", "Net VAT (negative is a refund)", due - inputTax}, {"6", "Sales excluding VAT", sales}, {"7", "Purchases excluding VAT", purchases}}
	default:
		out.Boxes = []Box{{"Sales", "Sales excluding tax", sales}, {"Zero", "of which zero rated or exempt", zeroSales}, {"Output", "Tax on sales", salesTax},
			{"RC", "Tax due under reverse charge", inwardReverseTax}, {"Purchases", "Purchases excluding tax", purchases}, {"Input", "Recoverable tax on purchases", inputTax}}
	}
	return out, nil
}

// Month is the income and expense of one calendar month.
type Month struct {
	Month   string `json:"month"`
	Income  int64  `json:"income"`
	Expense int64  `json:"expense"`
}

// Monthly totals income and expense for the last twelve months.
func (l *Ledger) Monthly(ctx context.Context, org Organization) ([]Month, error) {
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month()-11, 1, 0, 0, 0, 0, time.UTC)
	out := make([]Month, 12)
	at := map[string]*Month{}
	for i := range out {
		out[i].Month = first.AddDate(0, i, 0).Format("2006-01")
		at[out[i].Month] = &out[i]
	}
	err := l.query(ctx, l.Store, "SELECT j.posting_date,a.account_type,SUM(l.debit),SUM(l.credit) FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=? AND j.posting_date>=DATE(?) AND a.account_type IN ('INCOME','EXPENSE') GROUP BY j.posting_date,a.account_type", []any{org.ID, first.Format(time.DateOnly)}, func(rows *sql.Rows) error {
		var date time.Time
		var kind, debit, credit string
		if err := rows.Scan(&date, &kind, &debit, &credit); err != nil {
			return err
		}
		d, err := minorUnits(debit, org.Precision)
		if err != nil {
			return err
		}
		c, err := minorUnits(credit, org.Precision)
		if m := at[date.Format("2006-01")]; m != nil {
			if kind == "INCOME" {
				m.Income += c - d
			} else {
				m.Expense += d - c
			}
		}
		return err
	})
	return out, err
}

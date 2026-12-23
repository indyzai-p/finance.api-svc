package ledger

// Indian GST returns built from approved invoices, bills and notes, and point-of-sale bills and refunds. The files follow the layout of the
// GST portal's offline tools; uploading them and filing happen on the portal, and the acknowledgement
// number is recorded here, which locks the period.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"indyzai/finance/internal/rules"
)

// GST return types.
const (
	GSTR1  = "GSTR1"
	GSTR3B = "GSTR3B"
)

// Money is an amount that a portal file writes in rupees.
type Money int64

// MarshalJSON writes paise as a decimal number without floating point.
func (m Money) MarshalJSON() ([]byte, error) {
	sign, v := "", int64(m)
	if v < 0 {
		sign, v = "-", -v
	}
	return fmt.Appendf(nil, "%s%d.%02d", sign, v/100, v%100), nil
}

// Heads are the tax of one figure by GST head. SGST includes UTGST.
type Heads struct {
	Taxable Money `json:"txval"`
	IGST    Money `json:"iamt"`
	CGST    Money `json:"camt"`
	SGST    Money `json:"samt"`
	Cess    Money `json:"csamt"`
}

func (h *Heads) add(o Heads, sign int64) {
	s := Money(sign)
	h.Taxable += s * o.Taxable
	h.IGST += s * o.IGST
	h.CGST += s * o.CGST
	h.SGST += s * o.SGST
}

func (h *Heads) tax(component string, amount int64) {
	switch component {
	case "IGST":
		h.IGST += Money(amount)
	case "CGST":
		h.CGST += Money(amount)
	default:
		h.SGST += Money(amount)
	}
}

func (h Heads) total() Money { return h.IGST + h.CGST + h.SGST }

type rateItem struct {
	Num    int `json:"num"`
	Detail struct {
		Heads
		Rate float64 `json:"rt"`
	} `json:"itm_det"`
}

type gstInvoice struct {
	Number  string     `json:"inum,omitempty"`
	Date    string     `json:"idt,omitempty"`
	NoteTy  string     `json:"ntty,omitempty"`
	NoteNum string     `json:"nt_num,omitempty"`
	NoteDt  string     `json:"nt_dt,omitempty"`
	Type    string     `json:"typ,omitempty"`
	Value   Money      `json:"val"`
	Place   string     `json:"pos,omitempty"`
	Reverse string     `json:"rchrg,omitempty"`
	InvType string     `json:"inv_typ,omitempty"`
	Items   []rateItem `json:"itms"`
}

type gstB2B struct {
	CTIN     string       `json:"ctin"`
	Invoices []gstInvoice `json:"inv,omitempty"`
	Notes    []gstInvoice `json:"nt,omitempty"`
}

type gstB2CL struct {
	Place    string       `json:"pos"`
	Invoices []gstInvoice `json:"inv"`
}

type gstB2CS struct {
	Supply string  `json:"sply_ty"`
	Place  string  `json:"pos"`
	Type   string  `json:"typ"`
	Rate   float64 `json:"rt"`
	Heads
}

type gstExport struct {
	Type     string       `json:"exp_typ"`
	Invoices []gstInvoice `json:"inv"`
}

type gstNil struct {
	Supply string `json:"sply_ty"`
	Nil    Money  `json:"nil_amt"`
	Exempt Money  `json:"expt_amt"`
	NonGST Money  `json:"ngsup_amt"`
}

type gstHSN struct {
	Num         int     `json:"num"`
	Code        string  `json:"hsn_sc"`
	Description string  `json:"desc"`
	Unit        string  `json:"uqc"`
	Quantity    float64 `json:"qty"`
	Rate        float64 `json:"rt"`
	Heads
}

type gstSeries struct {
	Num       int    `json:"num"`
	From      string `json:"from"`
	To        string `json:"to"`
	Total     int    `json:"totnum"`
	Cancelled int    `json:"cancel"`
	Net       int    `json:"net_issue"`
}

type gstDocDetail struct {
	Nature int         `json:"doc_num"`
	Series []gstSeries `json:"docs"`
}

// GSTR1File is the outward supplies return.
type GSTR1File struct {
	GSTIN  string       `json:"gstin"`
	Period string       `json:"fp"`
	B2B    []gstB2B     `json:"b2b"`
	B2CL   []gstB2CL    `json:"b2cl"`
	B2CS   []gstB2CS    `json:"b2cs"`
	Export []gstExport  `json:"exp"`
	CDNR   []gstB2B     `json:"cdnr"`
	CDNUR  []gstInvoice `json:"cdnur"`
	Nil    struct {
		Rows []gstNil `json:"inv"`
	} `json:"nil"`
	HSN struct {
		B2B []gstHSN `json:"hsn_b2b"`
		B2C []gstHSN `json:"hsn_b2c"`
	} `json:"hsn"`
	Documents struct {
		Details []gstDocDetail `json:"doc_det"`
	} `json:"doc_issue"`
}

type placeSupply struct {
	Place   string `json:"pos"`
	Taxable Money  `json:"txval"`
	IGST    Money  `json:"iamt"`
}

type itcRow struct {
	Type string `json:"ty"`
	Heads
}

// GSTR3BFile is the summary return.
type GSTR3BFile struct {
	GSTIN    string `json:"gstin"`
	Period   string `json:"ret_period"`
	Supplies struct {
		Taxable Heads `json:"osup_det"`
		Zero    Heads `json:"osup_zero"`
		Exempt  Heads `json:"osup_nil_exmp"`
		Reverse Heads `json:"isup_rev"`
		NonGST  Heads `json:"osup_nongst"`
	} `json:"sup_details"`
	InterState struct {
		Unregistered []placeSupply `json:"unreg_details"`
	} `json:"inter_sup"`
	Credit struct {
		Available []itcRow `json:"itc_avl"`
		Net       Heads    `json:"itc_net"`
	} `json:"itc_elg"`
}

// SetOff is how the tax due up to the end of a period is paid: input credit first, then cash.
type SetOff struct {
	// Liability and Credit are the unpaid balances of the output and input accounts.
	Liability Heads `json:"liability"`
	Credit    Heads `json:"credit"`
	Used      Heads `json:"used"`
	// Reverse charge can only be paid in cash.
	Reverse      Heads `json:"reverseCharge"`
	Cash         Heads `json:"cash"`
	CashTotal    Money `json:"cashTotal"`
	CarryForward Heads `json:"carryForward"`
	Paid         bool  `json:"paid"`
}

// Filing is a return the organization recorded as filed.
type Filing struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Month   string `json:"month"`
	ARN     string `json:"arn"`
	FiledOn string `json:"filedOn"`
}

// Issue is something to look at before filing.
type Issue struct {
	Severity string `json:"severity"` // error or warning
	Message  string `json:"message"`
}

// GSTReturns are the returns of one month.
type GSTReturns struct {
	Month   string     `json:"month"`
	GSTR1   GSTR1File  `json:"gstr1"`
	GSTR3B  GSTR3BFile `json:"gstr3b"`
	SetOff  SetOff     `json:"setOff"`
	Filings []Filing   `json:"filings"`
	Issues  []Issue    `json:"issues"`
}

func monthSpan(month string) (from, to string, err error) {
	t, err := time.Parse("2006-01", month)
	if err != nil || t.Year() < 2017 || t.Year() > 9999 {
		return "", "", Invalid("choose a month (YYYY-MM) from July 2017")
	}
	return t.Format(time.DateOnly), t.AddDate(0, 1, -1).Format(time.DateOnly), nil
}

func portalDate(date string) string {
	t, _ := time.Parse(time.DateOnly, date)
	return t.Format("02-01-2006")
}

// gstDocs loads every non-draft, and with drafts counted separately, document of a month with its lines and taxes.
func (l *Ledger) gstDocs(ctx context.Context, org Organization, from, to string) ([]Document, error) {
	docs, err := l.documents(ctx, l.Store, org, " AND d.issue_date>=DATE(?) AND d.issue_date<=DATE(?) ORDER BY d.kind,d.number", from, to)
	if err != nil {
		return nil, err
	}
	at := map[string]*Document{}
	for i := range docs {
		at[docs[i].ID] = &docs[i]
	}
	join := " JOIN fin_documents d ON d.document_id=t.document_id WHERE d.organization_id=? AND d.issue_date>=DATE(?) AND d.issue_date<=DATE(?)"
	args := []any{org.ID, from, to}
	err = l.query(ctx, l.Store, "SELECT t.document_id,t.description,t.item_code,t.quantity_milli,t.tax_code,t.net FROM fin_document_lines t"+join+" ORDER BY t.document_id,t.line_no", args, func(rows *sql.Rows) error {
		var id string
		var v DocumentLine
		var item sql.NullString
		err := rows.Scan(&id, &v.Description, &item, &v.QuantityMilli, &v.TaxCode, &v.Net)
		v.ItemCode = item.String
		if d := at[id]; d != nil {
			d.Lines = append(d.Lines, v)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	err = l.query(ctx, l.Store, "SELECT t.document_id,t.line_no,t.component,t.rate_bp,t.taxable,t.amount FROM fin_document_taxes t"+join, args, func(rows *sql.Rows) error {
		var id string
		var t TaxAmount
		err := rows.Scan(&id, &t.Line, &t.Component, &t.RateBP, &t.Taxable, &t.Amount)
		if d := at[id]; d != nil {
			d.Taxes = append(d.Taxes, t)
		}
		return err
	})
	return docs, err
}

// lineTax is one line with its total rate and tax by head.
type lineTax struct {
	DocumentLine
	rate int64
	Heads
}

func splitLines(d Document) []lineTax {
	out := make([]lineTax, len(d.Lines))
	for i, line := range d.Lines {
		out[i] = lineTax{DocumentLine: line, Heads: Heads{Taxable: Money(line.Net)}}
	}
	for _, t := range d.Taxes {
		if t.Line >= 1 && t.Line <= len(out) {
			out[t.Line-1].rate += t.RateBP
			out[t.Line-1].tax(t.Component, t.Amount)
		}
	}
	return out
}

// rateItems totals the taxed lines of a document by rate.
func rateItems(lines []lineTax) []rateItem {
	sums := map[int64]*Heads{}
	for _, line := range lines {
		if line.rate == 0 {
			continue
		}
		if sums[line.rate] == nil {
			sums[line.rate] = &Heads{}
		}
		sums[line.rate].add(line.Heads, 1)
	}
	rates := make([]int64, 0, len(sums))
	for r := range sums {
		rates = append(rates, r)
	}
	slices.Sort(rates)
	out := []rateItem{}
	for i, r := range rates {
		item := rateItem{Num: i + 1}
		item.Detail.Heads, item.Detail.Rate = *sums[r], float64(r)/100
		out = append(out, item)
	}
	return out
}

// b2cLarge reports an inter-state sale to an unregistered person above the invoice-wise limit.
func b2cLarge(supply, date string, total int64) bool {
	limit := int64(100000_00)
	if date < "2024-08-01" {
		limit = 250000_00
	}
	return supply == rules.InterState && total > limit
}

// GST builds the returns of one month.
func (l *Ledger) GST(ctx context.Context, org Organization, month string) (GSTReturns, error) {
	out := GSTReturns{Month: month, Filings: []Filing{}, Issues: []Issue{}}
	from, to, err := monthSpan(month)
	if err != nil {
		return out, err
	}
	profile, err := l.profile(ctx, l.Store, org)
	if err != nil {
		return out, err
	}
	if profile.Country != "IN" || !profile.Configured || profile.TaxScheme != "REGISTERED" {
		return out, Invalid("GST returns are for a company set up in India as GST registered")
	}
	gstin := profile.Contact.TaxID
	issue := func(severity, format string, args ...any) {
		out.Issues = append(out.Issues, Issue{severity, fmt.Sprintf(format, args...)})
	}
	if gstin == "" {
		issue("error", "Add your GSTIN in Settings.")
	}
	period := from[5:7] + from[0:4]
	r1, r3 := &out.GSTR1, &out.GSTR3B
	r1.GSTIN, r1.Period, r3.GSTIN, r3.Period = gstin, period, gstin, period
	r1.B2B, r1.B2CL, r1.B2CS, r1.Export, r1.CDNR, r1.CDNUR = []gstB2B{}, []gstB2CL{}, []gstB2CS{}, []gstExport{}, []gstB2B{}, []gstInvoice{}

	docs, err := l.gstDocs(ctx, org, from, to)
	if err != nil {
		return out, err
	}
	parties, err := l.parties(ctx, l.Store, org, "")
	if err != nil {
		return out, err
	}
	gstins := map[string]string{}
	for _, p := range parties {
		gstins[p.ID] = p.Contact.TaxID
	}
	pos, err := l.posSales(ctx, org, profile.Region, from, to)
	if err != nil {
		return out, err
	}
	docs = append(docs, pos.docs...)
	maps.Copy(gstins, pos.gstins)

	b2b, cdnr := map[string][]gstInvoice{}, map[string][]gstInvoice{}
	b2cl, unregistered := map[string][]gstInvoice{}, map[string]*placeSupply{}
	b2cs := map[string]*gstB2CS{}
	exports := []gstInvoice{}
	nils := map[string]*gstNil{}
	type hsnKey struct {
		b2b  bool
		code string
		rate int64
		unit string
	}
	hsn := map[hsnKey]*gstHSN{}
	series := map[string]*gstSeries{}
	var otherITC, reverseITC, importITC Heads
	drafts, missingHSN := 0, 0

	for _, d := range docs {
		if d.Status == Draft {
			drafts++
			continue
		}
		if !purchase(d.Kind) {
			// Point-of-sale bills are numbered in their own series, one per prefix.
			key := d.Kind + "/" + pos.series[d.ID]
			s := series[key]
			if s == nil {
				s = &gstSeries{From: d.Number, To: d.Number}
				series[key] = s
			}
			if numberBefore(d.Number, s.From) {
				s.From = d.Number
			}
			if numberBefore(s.To, d.Number) {
				s.To = d.Number
			}
			s.Total++
			if d.Status == Void {
				s.Cancelled++
			}
		}
		if d.Status == Void {
			continue
		}
		sign := int64(1)
		if note(d.Kind) {
			sign = -1
		}
		lines := splitLines(d)
		if purchase(d.Kind) {
			var all Heads
			for _, line := range lines {
				if line.rate != 0 {
					all.add(line.Heads, 1)
				}
			}
			switch {
			case d.SupplyType == rules.Import:
				importITC.add(all, sign)
				r3.Supplies.Reverse.add(all, sign)
			case d.ReverseCharge:
				reverseITC.add(all, sign)
				r3.Supplies.Reverse.add(all, sign)
			default:
				otherITC.add(all, sign)
			}
			continue
		}

		ctin := gstins[d.PartyID]
		large := false
		if ctin == "" && d.SupplyType != rules.Export {
			total, date := d.Total, d.IssueDate
			if note(d.Kind) {
				// A note follows the table its invoice was reported in.
				origin, ok := pos.origins[d.ID]
				if !ok {
					if origin, err = l.document(ctx, l.Store, org, d.OriginID); err != nil {
						return out, err
					}
				}
				total, date = origin.Total, origin.IssueDate
			}
			large = b2cLarge(d.SupplyType, date, total)
		}
		reverse := "N"
		if d.ReverseCharge {
			reverse = "Y"
		}
		entry := gstInvoice{Value: Money(d.Total), Place: d.SupplyRegion, Items: rateItems(lines)}
		if note(d.Kind) {
			entry.NoteTy, entry.NoteNum, entry.NoteDt = "C", d.Number, portalDate(d.IssueDate)
		} else {
			entry.Number, entry.Date = d.Number, portalDate(d.IssueDate)
		}

		// Untaxed lines go to the nil, exempt and non-GST table.
		for i, line := range lines {
			if line.ItemCode == "" {
				missingHSN++
			}
			unit := cmp.Or(pos.units[d.ID+"/"+strconv.Itoa(i)], "NOS")
			// Services (SAC codes start with 99) carry no unit or quantity.
			if strings.HasPrefix(line.ItemCode, "99") {
				unit = "NA"
			}
			key := hsnKey{ctin != "", line.ItemCode, line.rate, unit}
			h := hsn[key]
			if h == nil {
				h = &gstHSN{Code: line.ItemCode, Description: line.Description, Unit: unit, Rate: float64(line.rate) / 100}
				hsn[key] = h
			}
			if h.Unit != "NA" {
				h.Quantity += float64(sign*line.QuantityMilli) / 1000
			}
			h.Heads.add(line.Heads, sign)

			switch {
			case d.SupplyType == rules.Export:
				r3.Supplies.Zero.add(line.Heads, sign)
			case line.rate == 0:
				supply := "INTRA"
				if d.SupplyType == rules.InterState {
					supply = "INTR"
				}
				if ctin != "" {
					supply += "B2B"
				} else {
					supply += "B2C"
				}
				n := nils[supply]
				if n == nil {
					n = &gstNil{Supply: supply}
					nils[supply] = n
				}
				amount := Money(sign * line.Net)
				switch line.TaxCode {
				case "EXEMPT":
					n.Exempt += amount
					r3.Supplies.Exempt.Taxable += amount
				case "NONE":
					n.NonGST += amount
					r3.Supplies.NonGST.Taxable += amount
				default:
					n.Nil += amount
					r3.Supplies.Exempt.Taxable += amount
				}
			case !d.ReverseCharge:
				r3.Supplies.Taxable.add(line.Heads, sign)
				if ctin == "" && d.SupplyType == rules.InterState {
					p := unregistered[d.SupplyRegion]
					if p == nil {
						p = &placeSupply{Place: d.SupplyRegion}
						unregistered[d.SupplyRegion] = p
					}
					p.Taxable += Money(sign) * line.Taxable
					p.IGST += Money(sign) * line.IGST
				}
			}
		}

		switch {
		case d.SupplyType == rules.Export:
			for _, line := range lines {
				item := rateItem{Num: len(entry.Items) + 1}
				item.Detail.Heads = line.Heads
				entry.Items = append(entry.Items, item)
			}
			if note(d.Kind) {
				entry.Type, entry.Place = "EXPWOP", ""
				r1.CDNUR = append(r1.CDNUR, entry)
			} else {
				entry.Place = ""
				exports = append(exports, entry)
			}
		case len(entry.Items) == 0:
		case ctin != "":
			entry.Reverse, entry.InvType = reverse, "R"
			if note(d.Kind) {
				cdnr[ctin] = append(cdnr[ctin], entry)
			} else {
				b2b[ctin] = append(b2b[ctin], entry)
			}
		case large && note(d.Kind):
			entry.Type = "B2CL"
			r1.CDNUR = append(r1.CDNUR, entry)
		case large:
			b2cl[d.SupplyRegion] = append(b2cl[d.SupplyRegion], entry)
		default:
			supply := "INTRA"
			if d.SupplyType == rules.InterState {
				supply = "INTER"
			}
			for _, item := range entry.Items {
				key := fmt.Sprintf("%s/%s/%g", supply, d.SupplyRegion, item.Detail.Rate)
				row := b2cs[key]
				if row == nil {
					row = &gstB2CS{Supply: supply, Place: d.SupplyRegion, Type: "OE", Rate: item.Detail.Rate}
					b2cs[key] = row
				}
				row.Heads.add(item.Detail.Heads, sign)
			}
		}
	}

	for _, k := range sortedKeys(b2b) {
		r1.B2B = append(r1.B2B, gstB2B{CTIN: k, Invoices: b2b[k]})
	}
	for _, k := range sortedKeys(cdnr) {
		r1.CDNR = append(r1.CDNR, gstB2B{CTIN: k, Notes: cdnr[k]})
	}
	for _, k := range sortedKeys(b2cl) {
		r1.B2CL = append(r1.B2CL, gstB2CL{Place: k, Invoices: b2cl[k]})
	}
	for _, k := range sortedKeys(b2cs) {
		r1.B2CS = append(r1.B2CS, *b2cs[k])
	}
	if len(exports) > 0 {
		r1.Export = []gstExport{{Type: "WOPAY", Invoices: exports}}
	}
	r1.Nil.Rows = []gstNil{}
	for _, k := range sortedKeys(nils) {
		r1.Nil.Rows = append(r1.Nil.Rows, *nils[k])
	}
	r1.HSN.B2B, r1.HSN.B2C = []gstHSN{}, []gstHSN{}
	keys := make([]hsnKey, 0, len(hsn))
	for k := range hsn {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b hsnKey) int {
		return cmp.Or(strings.Compare(a.code, b.code), cmp.Compare(a.rate, b.rate), strings.Compare(a.unit, b.unit))
	})
	for _, k := range keys {
		table := &r1.HSN.B2C
		if k.b2b {
			table = &r1.HSN.B2B
		}
		row := *hsn[k]
		row.Num = len(*table) + 1
		*table = append(*table, row)
	}
	r1.Documents.Details = []gstDocDetail{}
	for _, nature := range []struct {
		kind string
		num  int
	}{{Invoice, 1}, {CreditNote, 5}} {
		detail := gstDocDetail{Nature: nature.num}
		for _, k := range sortedKeys(series) {
			if !strings.HasPrefix(k, nature.kind+"/") {
				continue
			}
			row := *series[k]
			row.Num, row.Net = len(detail.Series)+1, row.Total-row.Cancelled
			detail.Series = append(detail.Series, row)
		}
		if len(detail.Series) > 0 {
			r1.Documents.Details = append(r1.Documents.Details, detail)
		}
	}

	r3.InterState.Unregistered = []placeSupply{}
	for _, k := range sortedKeys(unregistered) {
		r3.InterState.Unregistered = append(r3.InterState.Unregistered, *unregistered[k])
	}
	adjusted, err := l.adjustedCredit(ctx, org, from, to)
	if err != nil {
		return out, err
	}
	otherITC.add(adjusted, 1)
	r3.Credit.Available = []itcRow{{Type: "IMPG"}, {"IMPS", importITC}, {"ISRC", reverseITC}, {Type: "ISD"}, {"OTH", otherITC}}
	for _, row := range r3.Credit.Available {
		r3.Credit.Net.add(row.Heads, 1)
	}

	if drafts > 0 {
		issue("warning", "%d draft document(s) dated in this month are not included. Approve or delete them.", drafts)
	}
	if missingHSN > 0 {
		issue("error", "%d sales line(s) have no HSN or SAC code.", missingHSN)
	}
	if pos.late > 0 {
		issue("warning", "%d point-of-sale bill(s) of an earlier month arrived after it was filed and are included here.", pos.late)
	}
	if pos.offRate > 0 {
		issue("warning", "%d point-of-sale line(s) have tax that does not match the rate on their taxable value, as after a bill discount. Check them before filing.", pos.offRate)
	}
	// Point-of-sale events without GST detail post their tax to one account.
	untracked, err := l.accountNet(ctx, org, "sales-tax", from, to)
	if err != nil {
		return out, err
	}
	if untracked != 0 {
		issue("error", "Point-of-sale tax of %s in this month is not in these returns: add those sales on the portal or raise invoices for them.", formatPaise(-untracked))
	}
	if to >= time.Now().UTC().Format(time.DateOnly) {
		issue("warning", "The month is not over yet.")
	}

	if out.SetOff, _, err = l.setOff(ctx, l.Store, org, month); err != nil {
		return out, err
	}
	if out.Filings, err = l.filings(ctx, l.Store, org, from); err != nil {
		return out, err
	}
	return out, nil
}

func formatPaise(v int64) string {
	b, _ := Money(v).MarshalJSON()
	return "₹" + string(b)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// accountNet is debits less credits of one account between two dates.
func (l *Ledger) accountNet(ctx context.Context, org Organization, code, from, to string) (int64, error) {
	var net int64
	err := l.query(ctx, l.Store, "SELECT l.debit,l.credit FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=? AND a.account_code=? AND j.posting_date>=DATE(?) AND j.posting_date<=DATE(?)",
		[]any{org.ID, code, from, to}, func(rows *sql.Rows) error {
			var debit, credit string
			if err := rows.Scan(&debit, &credit); err != nil {
				return err
			}
			d, err := minorUnits(debit, org.Precision)
			if err != nil {
				return err
			}
			c, err := minorUnits(credit, org.Precision)
			net += d - c
			return err
		})
	return net, err
}

const gstPayment = "GST payment "

// setOff works out the payment of the tax outstanding at the end of a month. Payments of earlier months
// count even when they were made later.
// adjustedCredit is input tax entered by hand: purchases recorded in the POS carry no tax, so their
// credit reaches the books only as adjustment journals.
func (l *Ledger) adjustedCredit(ctx context.Context, org Organization, from, to string) (Heads, error) {
	var out Heads
	err := l.query(ctx, l.Store, "SELECT a.account_code,l.debit,l.credit FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=? AND a.account_code IN ('input-cgst','input-sgst','input-utgst','input-igst') AND j.posting_date>=DATE(?) AND j.posting_date<=DATE(?) AND j.memo NOT LIKE '"+gstPayment+"%' AND NOT EXISTS (SELECT 1 FROM fin_documents d WHERE d.organization_id=j.organization_id AND (d.journal_id=j.journal_id OR d.void_journal_id=j.journal_id))",
		[]any{org.ID, from, to}, func(rows *sql.Rows) error {
			var code, debit, credit string
			if err := rows.Scan(&code, &debit, &credit); err != nil {
				return err
			}
			d, err := minorUnits(debit, org.Precision)
			if err != nil {
				return err
			}
			c, err := minorUnits(credit, org.Precision)
			out.tax(strings.ToUpper(strings.TrimPrefix(code, "input-")), d-c)
			return err
		})
	return out, err
}

func (l *Ledger) setOff(ctx context.Context, r reader, org Organization, month string) (SetOff, map[string]int64, error) {
	var out SetOff
	_, to, err := monthSpan(month)
	if err != nil {
		return out, nil, err
	}
	paid, reversed, err := l.gstPayments(ctx, r, org, month)
	if err != nil {
		return out, nil, err
	}
	out.Paid = paid > reversed
	balances := map[string]int64{}
	err = l.query(ctx, r, "SELECT a.account_code,l.debit,l.credit FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=? AND (j.posting_date<=DATE(?) OR (j.memo LIKE '"+gstPayment+"%' AND j.memo<=?))",
		[]any{org.ID, to, gstPayment + month + " reversed"}, func(rows *sql.Rows) error {
			var code, debit, credit string
			if err := rows.Scan(&code, &debit, &credit); err != nil {
				return err
			}
			d, err := minorUnits(debit, org.Precision)
			if err != nil {
				return err
			}
			c, err := minorUnits(credit, org.Precision)
			balances[code] += d - c
			return err
		})
	if err != nil {
		return out, nil, err
	}
	for _, head := range []string{"igst", "cgst", "sgst", "utgst"} {
		component := strings.ToUpper(head)
		out.Liability.tax(component, max(0, -balances["output-"+head]))
		out.Reverse.tax(component, max(0, -balances["rcm-"+head]))
		out.Credit.tax(component, max(0, balances["input-"+head]))
	}
	due, credit := out.Liability, out.Credit
	use := func(have, owe *Money, used *Money) {
		v := min(*have, *owe)
		*have, *owe, *used = *have-v, *owe-v, *used+v
	}
	// The order of section 49 and rule 88A: integrated credit first; central and state credit never cross.
	use(&credit.IGST, &due.IGST, &out.Used.IGST)
	use(&credit.IGST, &due.CGST, &out.Used.IGST)
	use(&credit.IGST, &due.SGST, &out.Used.IGST)
	use(&credit.CGST, &due.CGST, &out.Used.CGST)
	use(&credit.CGST, &due.IGST, &out.Used.CGST)
	use(&credit.SGST, &due.SGST, &out.Used.SGST)
	use(&credit.SGST, &due.IGST, &out.Used.SGST)
	out.CarryForward = credit
	out.Cash = due
	out.Cash.add(out.Reverse, 1)
	out.CashTotal = out.Cash.total()
	return out, balances, nil
}

// gstPayments counts the tax payments posted for a month and how many of them were reversed.
func (l *Ledger) gstPayments(ctx context.Context, r reader, org Organization, month string) (paid, reversed int, err error) {
	const count = "SELECT COUNT(*) FROM fin_journals WHERE organization_id=? AND memo=?"
	if paid, err = l.count(ctx, r, count, org.ID, gstPayment+month); err == nil {
		reversed, err = l.count(ctx, r, count, org.ID, gstPayment+month+" reversed")
	}
	return
}

// GSTPayment is the account the cash part of a month's tax was paid from.
type GSTPayment struct {
	Month     string `json:"month"`
	AccountID string `json:"accountId"`
	Date      string `json:"date"`
}

// PayGST posts the set-off and cash payment of one month, once.
func (l *Ledger) PayGST(ctx context.Context, org Organization, a Actor, in GSTPayment) (string, error) {
	if !a.Admin() {
		return "", ErrForbidden
	}
	date, err := postingDate(in.Date)
	if err != nil {
		return "", err
	}
	var id string
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		s, balances, err := l.setOff(ctx, tx, org, in.Month)
		if err != nil {
			return err
		}
		if s.Paid {
			return Invalid("the tax of this month is already paid")
		}
		bank, err := l.findAccount(ctx, tx, org.ID, in.AccountID)
		if err != nil {
			return Invalid("choose the cash or bank account")
		}
		var p postings
		var paid Money
		// Clear each head's accounts by what was worked out; state and union territory tax share a head.
		clear := func(code string, amount *Money, debit int64) error {
			v := min(*amount, Money(max(balances[code], -balances[code])))
			if v == 0 {
				return nil
			}
			account, err := l.findAccount(ctx, tx, org.ID, code)
			if err != nil {
				return err
			}
			p.add(account, debit*int64(v))
			*amount -= v
			return nil
		}
		liability, reverse, used := s.Liability, s.Reverse, s.Used
		for _, h := range []struct {
			head                     string
			liability, reverse, used *Money
		}{
			{"igst", &liability.IGST, &reverse.IGST, &used.IGST}, {"cgst", &liability.CGST, &reverse.CGST, &used.CGST},
			{"sgst", &liability.SGST, &reverse.SGST, &used.SGST}, {"utgst", &liability.SGST, &reverse.SGST, &used.SGST},
		} {
			err := errors.Join(clear("output-"+h.head, h.liability, 1), clear("rcm-"+h.head, h.reverse, 1), clear("input-"+h.head, h.used, -1))
			if err != nil {
				return err
			}
		}
		for _, v := range p.sum {
			paid += Money(v)
		}
		if len(p.order) == 0 {
			return Invalid("there is no tax to pay for this month")
		}
		if paid != s.CashTotal {
			return fmt.Errorf("gst set-off of %s does not balance", in.Month)
		}
		p.add(bank, -int64(paid))
		earlier, _, err := l.gstPayments(ctx, tx, org, in.Month)
		if err != nil {
			return err
		}
		if id, err = l.post(ctx, tx, org, fmt.Sprintf("gstpay-%s-%d", in.Month, earlier), date, gstPayment+in.Month, p); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "pay", "gst", in.Month, nil, map[string]any{"cash": s.CashTotal, "journal": id})
	})
	return id, err
}

func (l *Ledger) filings(ctx context.Context, r reader, org Organization, from string) ([]Filing, error) {
	out := []Filing{}
	tail, args := "", []any{org.ID}
	if from != "" {
		tail, args = " AND period_from=DATE(?)", append(args, from)
	}
	err := l.query(ctx, r, "SELECT tax_filing_id,tax_type,period_from,submission_ref,created_at FROM fin_tax_filings WHERE organization_id=? AND status='FILED'"+tail+" ORDER BY period_from DESC,tax_type", args, func(rows *sql.Rows) error {
		var f Filing
		var period, created time.Time
		var arn sql.NullString
		err := rows.Scan(&f.ID, &f.Type, &period, &arn, &created)
		f.Month, f.ARN, f.FiledOn = period.Format("2006-01"), arn.String, created.Format(time.DateOnly)
		out = append(out, f)
		return err
	})
	return out, err
}

// Filings lists every return recorded as filed.
func (l *Ledger) Filings(ctx context.Context, org Organization) ([]Filing, error) {
	return l.filings(ctx, l.Store, org, "")
}

// MarkFiled records that a return was filed on the portal, with its acknowledgement number. Documents
// of that month can then no longer be approved or voided.
func (l *Ledger) MarkFiled(ctx context.Context, org Organization, a Actor, in Filing) (Filing, error) {
	if !a.Admin() {
		return in, ErrForbidden
	}
	in.Type, in.ARN = strings.ToUpper(in.Type), strings.ToUpper(strings.TrimSpace(in.ARN))
	from, to, err := monthSpan(in.Month)
	if err != nil {
		return in, err
	}
	if in.Type != GSTR1 && in.Type != GSTR3B {
		return in, Invalid("choose GSTR-1 or GSTR-3B")
	}
	if len(in.ARN) < 10 || len(in.ARN) > 30 || strings.Trim(in.ARN, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
		return in, Invalid("enter the acknowledgement reference number (ARN) from the portal")
	}
	if to >= time.Now().UTC().Format(time.DateOnly) {
		return in, Invalid("a return is filed after its month ends")
	}
	returns, err := l.GST(ctx, org, in.Month)
	if err != nil {
		return in, err
	}
	var snapshot any = returns.GSTR1
	if in.Type == GSTR3B {
		snapshot = returns.GSTR3B
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return in, err
	}
	in.ID, in.FiledOn = newID(), time.Now().UTC().Format(time.DateOnly)
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_tax_filings WHERE organization_id=? AND tax_type=? AND period_from=DATE(?)", org.ID, in.Type, from)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("this return is already recorded as filed")
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_tax_filings(tax_filing_id,organization_id,tax_type,period_from,period_to,status,submission_ref,response) VALUES(?,?,?,DATE(?),DATE(?),'FILED',?,?)",
			in.ID, org.ID, in.Type, from, to, in.ARN, string(raw)); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "file", "gst", in.ID, nil, in)
	})
	return in, err
}

// RemoveFiling takes back a filing recorded by mistake.
func (l *Ledger) RemoveFiling(ctx context.Context, org Organization, a Actor, id string) error {
	if !a.Admin() {
		return ErrForbidden
	}
	return l.change(ctx, org, func(tx *sql.Tx) error {
		all, err := l.filings(ctx, tx, org, "")
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(f Filing) bool { return f.ID == strings.ToLower(id) })
		if i < 0 {
			return ErrNotFound
		}
		if err := l.exec(ctx, tx, "DELETE FROM fin_tax_filings WHERE organization_id=? AND tax_filing_id=?", org.ID, all[i].ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "unfile", "gst", all[i].ID, all[i], nil)
	})
}

// unfiled refuses a change of a document whose month is in a filed return.
func (l *Ledger) unfiled(ctx context.Context, tx *sql.Tx, org Organization, kind, date string) error {
	// Sales are reported in GSTR-1; input credit of purchases in GSTR-3B.
	types := []any{GSTR1, GSTR3B}
	if purchase(kind) {
		types = []any{GSTR3B, GSTR3B}
	}
	n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_tax_filings WHERE organization_id=? AND tax_type IN (?,?) AND status='FILED' AND period_from<=DATE(?) AND period_to>=DATE(?)",
		org.ID, types[0], types[1], date, date)
	if err != nil {
		return err
	}
	if n > 0 {
		return Invalid("the GST return of " + date[:7] + " is filed: date it in an open month, or correct it with a credit or debit note")
	}
	return nil
}

// Mismatch compares one purchase with the supplier's figures in GSTR-2B.
type Mismatch struct {
	Status   string `json:"status"` // MATCHED, AMOUNT_DIFFERS, MISSING_IN_2B or MISSING_IN_BOOKS
	GSTIN    string `json:"gstin"`
	Supplier string `json:"supplier"`
	Number   string `json:"number"`
	Date     string `json:"date"`
	Books    *Money `json:"books"` // tax in the books
	Portal   *Money `json:"portal"`
}

type portalInvoice struct {
	Number string      `json:"inum"`
	Note   string      `json:"ntnum"`
	Date   string      `json:"dt"`
	Type   string      `json:"typ"`
	IGST   json.Number `json:"igst"`
	CGST   json.Number `json:"cgst"`
	SGST   json.Number `json:"sgst"`
}

type portalSupplier struct {
	GSTIN    string          `json:"ctin"`
	Name     string          `json:"trdnm"`
	Invoices []portalInvoice `json:"inv"`
	Notes    []portalInvoice `json:"nt"`
}

// GSTR2B is the part of the portal's statement of input credit that is compared.
type GSTR2B struct {
	Data struct {
		Documents struct {
			B2B  []portalSupplier `json:"b2b"`
			CDNR []portalSupplier `json:"cdnr"`
		} `json:"docdata"`
	} `json:"data"`
}

func invoiceKey(gstin, number string) string {
	clean := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' {
			return r
		}
		return -1
	}, strings.ToUpper(number))
	return strings.ToUpper(gstin) + "/" + strings.TrimLeft(clean, "0")
}

func paise(n json.Number) int64 {
	f, _ := strconv.ParseFloat(string(n), 64)
	return int64(f*100 + 0.5)
}

// Reconcile matches the bills of a month with GSTR-2B by supplier GSTIN and invoice number (the bill's
// reference).
func (l *Ledger) Reconcile(ctx context.Context, org Organization, month string, statement GSTR2B) ([]Mismatch, error) {
	from, to, err := monthSpan(month)
	if err != nil {
		return nil, err
	}
	docs, err := l.documents(ctx, l.Store, org, " AND d.kind IN ('BILL','DEBIT_NOTE') AND d.status IN ('APPROVED','PARTIAL','PAID') ORDER BY d.issue_date,d.number")
	if err != nil {
		return nil, err
	}
	parties, err := l.parties(ctx, l.Store, org, "")
	if err != nil {
		return nil, err
	}
	gstins := map[string]string{}
	for _, p := range parties {
		gstins[p.ID] = p.Contact.TaxID
	}
	books := map[string]Document{}
	for _, d := range docs {
		if gstins[d.PartyID] != "" {
			books[invoiceKey(gstins[d.PartyID], cmp.Or(d.Reference, d.Number))] = d
		}
	}
	// Reverse-charge tax is not the supplier's, so it is not in the statement.
	taxOf := func(d Document) Money {
		if d.ReverseCharge {
			return 0
		}
		return Money(d.TaxTotal)
	}
	out := []Mismatch{}
	matched := map[string]bool{}
	supplied := append(slices.Clone(statement.Data.Documents.B2B), statement.Data.Documents.CDNR...)
	for _, s := range supplied {
		for _, inv := range append(slices.Clone(s.Invoices), s.Notes...) {
			number := cmp.Or(inv.Number, inv.Note)
			portal := Money(paise(inv.IGST) + paise(inv.CGST) + paise(inv.SGST))
			m := Mismatch{Status: "MISSING_IN_BOOKS", GSTIN: s.GSTIN, Supplier: s.Name, Number: number, Date: inv.Date, Portal: &portal}
			key := invoiceKey(s.GSTIN, number)
			if d, ok := books[key]; ok {
				matched[key] = true
				tax := taxOf(d)
				m.Books, m.Status = &tax, "MATCHED"
				// Suppliers round; a rupee of difference is not a mismatch.
				if diff := tax - portal; diff > 100 || diff < -100 {
					m.Status = "AMOUNT_DIFFERS"
				}
			}
			out = append(out, m)
		}
	}
	for _, d := range docs {
		gstin := gstins[d.PartyID]
		if d.IssueDate < from || d.IssueDate > to || taxOf(d) == 0 || gstin == "" || matched[invoiceKey(gstin, cmp.Or(d.Reference, d.Number))] {
			continue
		}
		tax := taxOf(d)
		out = append(out, Mismatch{Status: "MISSING_IN_2B", GSTIN: gstin, Supplier: d.PartyName, Number: cmp.Or(d.Reference, d.Number), Date: portalDate(d.IssueDate), Books: &tax})
	}
	order := map[string]int{"AMOUNT_DIFFERS": 0, "MISSING_IN_2B": 1, "MISSING_IN_BOOKS": 2, "MATCHED": 3}
	slices.SortStableFunc(out, func(a, b Mismatch) int { return order[a.Status] - order[b.Status] })
	return out, nil
}

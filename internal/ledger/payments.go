package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Payment kinds.
const (
	Receipt = "RECEIPT" // from a customer
	Outflow = "PAYMENT" // to a vendor
)

var paymentMethods = []string{"BANK_TRANSFER", "UPI", "CARD", "CASH", "CHEQUE", "DIRECT_DEBIT"}

// Allocation settles part of a document.
type Allocation struct {
	DocumentID string `json:"documentId"`
	Number     string `json:"number,omitempty"`
	Amount     int64  `json:"amount"`
}

// Payment is money received or paid. What is not allocated stays as an advance on the party.
type Payment struct {
	ID          string       `json:"id"`
	Number      string       `json:"number"`
	Kind        string       `json:"kind"`
	PartyID     string       `json:"partyId"`
	PartyName   string       `json:"partyName"`
	AccountID   string       `json:"accountId"`
	Date        string       `json:"date"`
	Amount      int64        `json:"amount"`
	Method      string       `json:"method"`
	Reference   string       `json:"reference"`
	Status      string       `json:"status"`
	Allocations []Allocation `json:"allocations"`
}

// SavePayment records and posts a payment.
func (l *Ledger) SavePayment(ctx context.Context, org Organization, a Actor, in Payment) (Payment, error) {
	in.Kind, in.Method = strings.ToUpper(in.Kind), strings.ToUpper(in.Method)
	var err error
	if in.Date, err = postingDate(in.Date); err != nil {
		return in, err
	}
	if err := text(&in.Reference, "reference", 80); err != nil {
		return in, err
	}
	switch {
	case in.Kind != Receipt && in.Kind != Outflow:
		return in, Invalid("choose a receipt or a payment")
	case !slices.Contains(paymentMethods, in.Method):
		return in, Invalid("unknown payment method")
	case in.Amount <= 0 || in.Amount > maxAmount:
		return in, Invalid("the amount must be above zero")
	case len(in.Allocations) > 100:
		return in, Invalid("too many allocations")
	}
	kind, control, prefix := Invoice, "accounts-receivable", "RCT"
	sign := int64(1) // money in debits the bank
	if in.Kind == Outflow {
		kind, control, prefix, sign = Bill, "payables", "PAY", -1
	}
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		party, err := l.party(ctx, tx, org, in.PartyID)
		if err != nil {
			return Invalid("choose a customer or vendor")
		}
		in.PartyID, in.PartyName = party.ID, party.Name
		account, err := l.findAccount(ctx, tx, org.ID, in.AccountID)
		if err != nil {
			return err
		}
		assets, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_accounts WHERE organization_id=? AND account_id=? AND account_type='ASSET'", org.ID, account)
		if err != nil {
			return err
		}
		if assets == 0 {
			return Invalid("pay from or into a cash or bank (asset) account")
		}
		in.AccountID = account
		year := yearLabel(in.Date, 1)
		if p, err := l.profile(ctx, tx, org); err == nil {
			year = yearLabel(in.Date, p.FiscalStartMonth)
		}
		n, err := l.next(ctx, tx, org, in.Kind+"/"+year)
		if err != nil {
			return err
		}
		in.ID, in.Number, in.Status = newID(), fmt.Sprintf("%s/%s/%05d", prefix, year, n), "POSTED"

		var total int64
		var settled []Document
		seen := map[string]bool{}
		for i := range in.Allocations {
			v := &in.Allocations[i]
			d, err := l.document(ctx, tx, org, v.DocumentID)
			if err != nil || d.PartyID != party.ID || d.Kind != kind || (d.Status != Approved && d.Status != Partial) {
				return Invalid("allocate only to open documents of this party")
			}
			if seen[d.ID] || v.Amount <= 0 || v.Amount > d.Open {
				return Invalid("the allocation to " + d.Number + " is more than what is open")
			}
			seen[d.ID] = true
			v.DocumentID, v.Number = d.ID, d.Number
			total += v.Amount
			settled = append(settled, d)
		}
		if total > in.Amount {
			return Invalid("allocations are more than the amount")
		}

		var p postings
		other, err := l.system(ctx, tx, org, control)
		if err != nil {
			return err
		}
		p.add(account, sign*in.Amount)
		p.add(other, -sign*in.Amount)
		journal, err := l.post(ctx, tx, org, "pay-"+in.ID, in.Date, in.Number+" "+party.Name, p)
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_payments(payment_id,organization_id,kind,number,party_id,account_id,pay_date,amount,method,reference,status,journal_id,created_by) VALUES(?,?,?,?,?,?,DATE(?),?,?,?,'POSTED',?,?)",
			in.ID, org.ID, in.Kind, in.Number, party.ID, account, in.Date, in.Amount, in.Method, nullable(in.Reference), journal, a.ID); err != nil {
			return err
		}
		for i, v := range in.Allocations {
			if err := l.exec(ctx, tx, "INSERT INTO fin_allocations(allocation_id,organization_id,payment_id,document_id,amount) VALUES(?,?,?,?,?)", newID(), org.ID, in.ID, v.DocumentID, v.Amount); err != nil {
				return err
			}
			if err := l.settle(ctx, tx, org, settled[i], v.Amount); err != nil {
				return err
			}
		}
		return l.audit(ctx, tx, org, a, "create", "payment", in.ID, nil, in)
	})
	return in, err
}

// VoidPayment reverses a payment and reopens what it settled.
func (l *Ledger) VoidPayment(ctx context.Context, org Organization, a Actor, id, date string) error {
	date, err := postingDate(date)
	if err != nil {
		return err
	}
	id = strings.ToLower(id)
	return l.change(ctx, org, func(tx *sql.Tx) error {
		var journal, state, number string
		err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT journal_id,status,number FROM fin_payments WHERE organization_id=? AND payment_id=?"), org.ID, id).Scan(&journal, &state, &number)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil || state == Void {
			return err
		}
		reversal, err := l.reverse(ctx, tx, org, journal, "void-pay-"+id, date, "Void "+number)
		if err != nil {
			return err
		}
		allocations, err := l.allocations(ctx, tx, org, " AND a.payment_id=?", id)
		if err != nil {
			return err
		}
		for _, v := range allocations[id] {
			d, err := l.document(ctx, tx, org, v.DocumentID)
			if err != nil {
				return err
			}
			if err := l.settle(ctx, tx, org, d, -v.Amount); err != nil {
				return err
			}
		}
		if err := l.exec(ctx, tx, "UPDATE fin_payments SET status='VOID',void_journal_id=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND payment_id=?", reversal, org.ID, id); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "void", "payment", id, nil, map[string]string{"number": number, "date": date})
	})
}

func (l *Ledger) allocations(ctx context.Context, r reader, org Organization, where string, args ...any) (map[string][]Allocation, error) {
	out := map[string][]Allocation{}
	err := l.query(ctx, r, "SELECT a.payment_id,a.document_id,d.number,a.amount FROM fin_allocations a JOIN fin_documents d ON d.document_id=a.document_id WHERE a.organization_id=?"+where, append([]any{org.ID}, args...), func(rows *sql.Rows) error {
		var payment string
		var v Allocation
		err := rows.Scan(&payment, &v.DocumentID, &v.Number, &v.Amount)
		out[payment] = append(out[payment], v)
		return err
	})
	return out, err
}

// Payments lists receipts, payments or (with an empty kind) both, newest first.
func (l *Ledger) Payments(ctx context.Context, org Organization, kind string, limit, offset int) ([]Payment, int, error) {
	where, args := "", []any{org.ID}
	if kind != "" {
		where, args = " AND y.kind=?", append(args, kind)
	}
	total, err := l.count(ctx, l.Store, "SELECT COUNT(*) FROM fin_payments y WHERE y.organization_id=?"+where, args...)
	if err != nil {
		return nil, 0, err
	}
	out := []Payment{}
	ids := []any{org.ID}
	err = l.query(ctx, l.Store, "SELECT y.payment_id,y.number,y.kind,y.party_id,p.name,y.account_id,y.pay_date,y.amount,y.method,y.reference,y.status FROM fin_payments y JOIN fin_parties p ON p.party_id=y.party_id WHERE y.organization_id=?"+where+" ORDER BY y.pay_date DESC,y.number DESC"+l.Store.Page(limit, offset), args, func(rows *sql.Rows) error {
		var p Payment
		var date time.Time
		var reference sql.NullString
		err := rows.Scan(&p.ID, &p.Number, &p.Kind, &p.PartyID, &p.PartyName, &p.AccountID, &date, &p.Amount, &p.Method, &reference, &p.Status)
		p.Date, p.Reference, p.Allocations = date.Format(time.DateOnly), reference.String, []Allocation{}
		out = append(out, p)
		ids = append(ids, p.ID)
		return err
	})
	if err != nil || len(out) == 0 {
		return out, total, err
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(out)), ",")
	allocations, err := l.allocations(ctx, l.Store, org, " AND a.payment_id IN ("+marks+")", ids[1:]...)
	if err != nil {
		return nil, 0, err
	}
	for i := range out {
		out[i].Allocations = append(out[i].Allocations, allocations[out[i].ID]...)
	}
	return out, total, nil
}

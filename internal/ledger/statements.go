package ledger

// The account ledger (general ledger of one account) and the cash flow statement.

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"
)

// LedgerLine is one posting to an account with the balance after it. Debits are positive.
type LedgerLine struct {
	JournalID string `json:"journalId"`
	Date      string `json:"date"`
	Memo      string `json:"memo"`
	Debit     int64  `json:"debit"`
	Credit    int64  `json:"credit"`
	Balance   int64  `json:"balance"`
}

// AccountLedger is every posting of one account over a period.
type AccountLedger struct {
	Account Account      `json:"account"`
	Opening int64        `json:"opening"`
	Closing int64        `json:"closing"`
	Lines   []LedgerLine `json:"lines"`
}

type posting struct {
	journal, account, code, name, kind, date, memo string
	debit, credit                                  int64
}

// postingsWhere reads journal lines in posting order.
func (l *Ledger) postingsWhere(ctx context.Context, org Organization, where string, args ...any) ([]posting, error) {
	out := []posting{}
	err := l.query(ctx, l.Store, "SELECT j.journal_id,a.account_id,a.account_code,a.name,a.account_type,j.posting_date,j.memo,l.debit,l.credit FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=?"+where+" ORDER BY j.posting_date,j.created_at,j.journal_id,l.line_no",
		append([]any{org.ID}, args...), func(rows *sql.Rows) error {
			var p posting
			var date time.Time
			var memo sql.NullString
			var debit, credit string
			if err := rows.Scan(&p.journal, &p.account, &p.code, &p.name, &p.kind, &date, &memo, &debit, &credit); err != nil {
				return err
			}
			p.date, p.memo = date.Format(time.DateOnly), memo.String
			var err error
			if p.debit, err = minorUnits(debit, org.Precision); err != nil {
				return err
			}
			p.credit, err = minorUnits(credit, org.Precision)
			out = append(out, p)
			return err
		})
	return out, err
}

func period(span Range) (from, to string, err error) {
	if from, err = parseDate(span.From, "from"); err != nil {
		return
	}
	if to, err = parseDate(span.To, "to"); err != nil {
		return
	}
	if to < from {
		err = Invalid("the period ends before it starts")
	}
	return
}

// AccountLedger lists one account's postings with a running balance.
func (l *Ledger) AccountLedger(ctx context.Context, org Organization, account string, span Range) (AccountLedger, error) {
	out := AccountLedger{Lines: []LedgerLine{}}
	from, to, err := period(span)
	if err != nil {
		return out, err
	}
	accounts, err := l.Accounts(ctx, org)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(accounts, func(a Account) bool { return a.ID == strings.ToLower(account) })
	if i < 0 {
		return out, ErrNotFound
	}
	out.Account = accounts[i]
	lines, err := l.postingsWhere(ctx, org, " AND l.account_id=? AND j.posting_date<=DATE(?)", out.Account.ID, to)
	if err != nil {
		return out, err
	}
	for _, p := range lines {
		out.Closing += p.debit - p.credit
		if p.date < from {
			out.Opening = out.Closing
			continue
		}
		out.Lines = append(out.Lines, LedgerLine{JournalID: p.journal, Date: p.date, Memo: p.memo, Debit: p.debit, Credit: p.credit, Balance: out.Closing})
	}
	return out, nil
}

// CashItem is money in (positive) or out through one account.
type CashItem struct {
	Name   string `json:"name"`
	Amount int64  `json:"amount"`
}

// CashSection is one activity of the cash flow statement.
type CashSection struct {
	Name  string     `json:"name"`
	Total int64      `json:"total"`
	Items []CashItem `json:"items"`
}

// CashFlow is the movement of cash and bank balances, by what the money was for (direct method).
type CashFlow struct {
	Opening  int64         `json:"opening"`
	Closing  int64         `json:"closing"`
	Sections []CashSection `json:"sections"`
}

// operating are accounts of day-to-day trading; other assets are investing and the rest financing.
func activity(code, kind string) int {
	trading := []string{"accounts-receivable", "payables", "inventory", "sales-tax", "tds-receivable", "tds-payable"}
	switch {
	case kind == "INCOME" || kind == "EXPENSE" || slices.Contains(trading, code) ||
		strings.HasPrefix(code, "input-") || strings.HasPrefix(code, "output-") || strings.HasPrefix(code, "rcm-"):
		return 0
	case kind == "ASSET":
		return 1
	}
	return 2
}

// CashFlow builds the statement from the journals that touch a cash or bank account.
func (l *Ledger) CashFlow(ctx context.Context, org Organization, span Range) (CashFlow, error) {
	out := CashFlow{Sections: []CashSection{{Name: "Operating activities", Items: []CashItem{}}, {Name: "Investing activities", Items: []CashItem{}}, {Name: "Financing activities", Items: []CashItem{}}}}
	from, to, err := period(span)
	if err != nil {
		return out, err
	}
	cash := map[string]bool{}
	for _, q := range []string{
		"SELECT account_id FROM fin_accounts WHERE organization_id=? AND account_type='ASSET' AND (account_code LIKE 'cash%' OR account_code LIKE 'bank%' OR LOWER(name) LIKE '%cash%')",
		"SELECT account_id FROM fin_bank_ledgers WHERE organization_id=?",
		"SELECT DISTINCT account_id FROM fin_payments WHERE organization_id=?",
	} {
		err := l.query(ctx, l.Store, q, []any{org.ID}, func(rows *sql.Rows) error {
			var id string
			err := rows.Scan(&id)
			cash[id] = true
			return err
		})
		if err != nil {
			return out, err
		}
	}
	lines, err := l.postingsWhere(ctx, org, " AND j.posting_date<=DATE(?)", to)
	if err != nil {
		return out, err
	}
	touches := map[string]bool{}
	for _, p := range lines {
		if cash[p.account] {
			touches[p.journal] = true
			out.Closing += p.debit - p.credit
			if p.date < from {
				out.Opening += p.debit - p.credit
			}
		}
	}
	at := map[string]int{}
	for _, p := range lines {
		// The other side of a cash journal says what the money was for.
		if p.date < from || cash[p.account] || !touches[p.journal] {
			continue
		}
		s := &out.Sections[activity(p.code, p.kind)]
		amount := p.credit - p.debit
		s.Total += amount
		key, name := p.account, p.name
		// A tax payment also moves credit between tax accounts, so GST reads as one figure.
		if strings.HasPrefix(p.code, "input-") || strings.HasPrefix(p.code, "output-") || strings.HasPrefix(p.code, "rcm-") {
			key, name = "gst", "GST"
		}
		i, ok := at[key]
		if !ok {
			i = len(s.Items)
			at[key] = i
			s.Items = append(s.Items, CashItem{Name: name})
		}
		s.Items[i].Amount += amount
	}
	return out, nil
}

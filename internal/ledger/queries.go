package ledger

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// PostedLine is one line of a posted journal.
type PostedLine struct {
	JournalID   string `json:"journalId"`
	EventID     string `json:"eventId"`
	Account     string `json:"account"`
	AccountName string `json:"accountName"`
	Currency    string `json:"currency"`
	DebitMinor  int64  `json:"debitMinor"`
	CreditMinor int64  `json:"creditMinor"`
}

// Entry is a posted journal.
type Entry struct {
	ID         string       `json:"id"`
	EventID    string       `json:"eventId"`
	DocumentID string       `json:"documentId,omitempty"`
	Date       string       `json:"date"`
	Memo       string       `json:"memo"`
	Currency   string       `json:"currency"`
	TotalMinor int64        `json:"totalMinor"`
	Lines      []PostedLine `json:"lines,omitempty"`
}

// Range is an inclusive span of posting dates; an empty end is unbounded.
type Range struct{ From, To string }

func (r Range) clause(column string) (string, []any, error) {
	clause, args := "", []any{}
	for _, b := range []struct{ value, op, name string }{{r.From, ">=", "from"}, {r.To, "<=", "to"}} {
		if b.value == "" {
			continue
		}
		date, err := parseDate(b.value, b.name)
		if err != nil {
			return "", nil, err
		}
		clause += " AND " + column + b.op + "DATE(?)"
		args = append(args, date)
	}
	return clause, args, nil
}

// Journals lists journals, newest first, and the number that match.
func (l *Ledger) Journals(ctx context.Context, org Organization, span Range, limit, offset int) ([]Entry, int, error) {
	where, args, err := span.clause("j.posting_date")
	if err != nil {
		return nil, 0, err
	}
	args = append([]any{org.ID}, args...)
	total, err := l.count(ctx, l.Store, "SELECT COUNT(*) FROM fin_journals j WHERE j.organization_id=?"+where, args...)
	if err != nil {
		return nil, 0, err
	}
	entries, err := l.entries(ctx, org, "SELECT j.journal_id,j.source_event_id,j.source_document_id,j.posting_date,j.memo,j.currency_code,SUM(l.debit) FROM fin_journals j JOIN fin_journal_lines l ON l.journal_id=j.journal_id WHERE j.organization_id=?"+where+
		" GROUP BY j.journal_id,j.source_event_id,j.source_document_id,j.posting_date,j.memo,j.currency_code,j.created_at ORDER BY j.posting_date DESC,j.created_at DESC,j.journal_id DESC"+l.Store.Page(limit, offset), args)
	return entries, total, err
}

func (l *Ledger) entries(ctx context.Context, org Organization, q string, args []any) ([]Entry, error) {
	out := []Entry{}
	err := l.query(ctx, l.Store, q, args, func(rows *sql.Rows) error {
		var e Entry
		var event, document, memo sql.NullString
		var date time.Time
		var total string
		if err := rows.Scan(&e.ID, &event, &document, &date, &memo, &e.Currency, &total); err != nil {
			return err
		}
		e.EventID, e.DocumentID, e.Memo, e.Date = event.String, document.String, memo.String, date.Format(time.DateOnly)
		var err error
		e.TotalMinor, err = minorUnits(total, org.Precision)
		out = append(out, e)
		return err
	})
	return out, err
}

func (l *Ledger) lines(ctx context.Context, org Organization, where string, args ...any) ([]PostedLine, error) {
	out := []PostedLine{}
	err := l.query(ctx, l.Store, "SELECT j.journal_id,j.source_event_id,a.account_code,a.name,j.currency_code,l.debit,l.credit FROM fin_journals j JOIN fin_journal_lines l ON l.journal_id=j.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=? AND "+where+" ORDER BY j.journal_id,l.line_no",
		append([]any{org.ID}, args...), func(rows *sql.Rows) error {
			var v PostedLine
			var event sql.NullString
			var debit, credit string
			if err := rows.Scan(&v.JournalID, &event, &v.Account, &v.AccountName, &v.Currency, &debit, &credit); err != nil {
				return err
			}
			v.EventID = event.String
			var err error
			if v.DebitMinor, err = minorUnits(debit, org.Precision); err != nil {
				return err
			}
			v.CreditMinor, err = minorUnits(credit, org.Precision)
			out = append(out, v)
			return err
		})
	return out, err
}

// Journal is one posted journal with its lines.
func (l *Ledger) Journal(ctx context.Context, org Organization, id string) (Entry, error) {
	id = strings.ToLower(id)
	entries, err := l.entries(ctx, org, "SELECT j.journal_id,j.source_event_id,j.source_document_id,j.posting_date,j.memo,j.currency_code,SUM(l.debit) FROM fin_journals j JOIN fin_journal_lines l ON l.journal_id=j.journal_id WHERE j.organization_id=? AND j.journal_id=? GROUP BY j.journal_id,j.source_event_id,j.source_document_id,j.posting_date,j.memo,j.currency_code", []any{org.ID, id})
	if err != nil || len(entries) == 0 {
		if err == nil {
			err = ErrNotFound
		}
		return Entry{}, err
	}
	entries[0].Lines, err = l.lines(ctx, org, "j.journal_id=?", id)
	return entries[0], err
}

// DocumentLines are the journal lines posted for one source document, such as a POS bill or purchase.
func (l *Ledger) DocumentLines(ctx context.Context, org Organization, document string) ([]PostedLine, error) {
	if !ValidUUID(document) {
		return nil, Invalid("invalid document ID")
	}
	return l.lines(ctx, org, "j.source_document_id=?", strings.ToLower(document))
}

// Balance is an account's totals over a range of dates.
type Balance struct {
	Account
	DebitMinor  int64 `json:"debitMinor"`
	CreditMinor int64 `json:"creditMinor"`
}

// TrialBalance totals every account that has postings in the range.
func (l *Ledger) TrialBalance(ctx context.Context, org Organization, span Range) ([]Balance, error) {
	where, args, err := span.clause("j.posting_date")
	if err != nil {
		return nil, err
	}
	out := []Balance{}
	err = l.query(ctx, l.Store, "SELECT a.account_id,a.account_code,a.name,a.account_type,SUM(l.debit),SUM(l.credit) FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id JOIN fin_accounts a ON a.account_id=l.account_id WHERE j.organization_id=?"+where+" GROUP BY a.account_id,a.account_code,a.name,a.account_type ORDER BY a.account_code",
		append([]any{org.ID}, args...), func(rows *sql.Rows) error {
			var b Balance
			var debit, credit string
			if err := rows.Scan(&b.ID, &b.Code, &b.Name, &b.Type, &debit, &credit); err != nil {
				return err
			}
			var err error
			if b.DebitMinor, err = minorUnits(debit, org.Precision); err != nil {
				return err
			}
			b.CreditMinor, err = minorUnits(credit, org.Precision)
			out = append(out, b)
			return err
		})
	return out, err
}

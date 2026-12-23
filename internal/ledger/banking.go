package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// BankAccount is one of the organization's bank accounts and the ledger account that mirrors it.
type BankAccount struct {
	ID        string  `json:"id"`
	AccountID string  `json:"accountId"`
	Code      string  `json:"code"`
	Banking   Banking `json:"banking"`
	Balance   int64   `json:"balance"`
}

// BankAccounts lists the bank accounts with their book balances and masked numbers.
func (l *Ledger) BankAccounts(ctx context.Context, org Organization) ([]BankAccount, error) {
	balances, err := l.TrialBalance(ctx, org, Range{})
	if err != nil {
		return nil, err
	}
	byID := map[string]int64{}
	for _, b := range balances {
		byID[b.ID] = b.DebitMinor - b.CreditMinor
	}
	out := []BankAccount{}
	err = l.query(ctx, l.Store, "SELECT b.bank_account_id,k.account_id,a.account_code,b.bank_name,b.encrypted_reference,k.sealed FROM fin_bank_accounts b JOIN fin_bank_ledgers k ON k.bank_account_id=b.bank_account_id JOIN fin_accounts a ON a.account_id=k.account_id WHERE b.organization_id=? ORDER BY a.account_code", []any{org.ID}, func(rows *sql.Rows) error {
		var v BankAccount
		var name, number sql.NullString
		var sealed string
		if err := rows.Scan(&v.ID, &v.AccountID, &v.Code, &name, &number, &sealed); err != nil {
			return err
		}
		if err := l.unseal(sealed, &v.Banking, "fin_bank_ledgers", org.ID, v.ID); err != nil {
			return err
		}
		v.Banking.BankName = name.String
		if number.String != "" {
			raw, err := l.Keys.Open(number.String, "fin_bank_accounts", org.ID, v.ID)
			if err != nil {
				return err
			}
			v.Banking.AccountNumber = string(raw)
		}
		v.Banking, v.Balance = v.Banking.masked(), byID[v.AccountID]
		out = append(out, v)
		return nil
	})
	return out, err
}

// CreateBankAccount adds a bank account with its own ledger account.
func (l *Ledger) CreateBankAccount(ctx context.Context, org Organization, a Actor, in Banking) (BankAccount, error) {
	var out BankAccount
	if !a.Admin() {
		return out, ErrForbidden
	}
	if err := in.validate(); err != nil {
		return out, err
	}
	if in.BankName == "" || in.AccountNumber == "" && in.IBAN == "" {
		return out, Invalid("enter the bank name and an account number or IBAN")
	}
	err := l.change(ctx, org, func(tx *sql.Tx) error {
		n, err := l.next(ctx, tx, org, "bank")
		if err != nil {
			return err
		}
		out.ID, out.Code = newID(), fmt.Sprintf("bank-%d", n)
		name := []rune(in.BankName + " " + mask(in.AccountNumber+in.IBAN))
		if out.AccountID, err = l.account(ctx, tx, org, out.Code, string(name), "ASSET"); err != nil {
			return err
		}
		number := ""
		if in.AccountNumber != "" {
			number = l.Keys.Seal([]byte(in.AccountNumber), "fin_bank_accounts", org.ID, out.ID)
		}
		private := in
		private.AccountNumber, private.BankName = "", ""
		sealed, err := l.seal(private, "fin_bank_ledgers", org.ID, out.ID)
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_bank_accounts(bank_account_id,organization_id,currency_code,bank_name,masked_account,encrypted_reference,status) VALUES(?,?,?,?,?,?,'ACTIVE')",
			out.ID, org.ID, org.Currency, in.BankName, mask(in.AccountNumber+in.IBAN), nullable(number)); err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_bank_ledgers(bank_account_id,organization_id,account_id,sealed) VALUES(?,?,?,?)", out.ID, org.ID, out.AccountID, sealed); err != nil {
			return err
		}
		out.Banking = in.masked()
		return l.audit(ctx, tx, org, a, "create", "bank-account", out.ID, nil, out.Banking)
	})
	return out, err
}

func (l *Ledger) bankLedger(ctx context.Context, r reader, org Organization, id string) (string, error) {
	var account string
	err := r.QueryRowContext(ctx, l.Store.SQL("SELECT account_id FROM fin_bank_ledgers WHERE organization_id=? AND bank_account_id=?"), org.ID, strings.ToLower(id)).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return account, err
}

// StatementLine is one bank transaction: money in is positive.
type StatementLine struct {
	ID            string `json:"id,omitempty"`
	Date          string `json:"date"`
	Amount        int64  `json:"amount"`
	Reference     string `json:"reference"`
	Description   string `json:"description"`
	JournalLineID string `json:"journalLineId,omitempty"`
}

// BookLine is a ledger line of a bank account that no statement line explains yet.
type BookLine struct {
	ID     string `json:"id"`
	Date   string `json:"date"`
	Amount int64  `json:"amount"`
	Memo   string `json:"memo"`
}

// Reconciliation compares a bank account's statement lines with its ledger.
type Reconciliation struct {
	Lines []StatementLine `json:"lines"`
	Books []BookLine      `json:"books"`
}

// Reconciliation lists the latest statement lines and the ledger lines still unmatched.
func (l *Ledger) Reconciliation(ctx context.Context, org Organization, bank string) (Reconciliation, error) {
	out := Reconciliation{Lines: []StatementLine{}, Books: []BookLine{}}
	account, err := l.bankLedger(ctx, l.Store, org, bank)
	if err != nil {
		return out, err
	}
	err = l.query(ctx, l.Store, "SELECT s.bank_statement_line_id,s.posted_on,s.amount,s.reference,s.description,m.journal_line_id FROM fin_bank_statement_lines s JOIN fin_bank_statements h ON h.bank_statement_id=s.statement_id LEFT JOIN fin_reconciliation_matches m ON m.statement_line_id=s.bank_statement_line_id WHERE s.organization_id=? AND h.bank_account_id=? ORDER BY s.posted_on DESC,s.line_no"+l.Store.Page(1000, 0), []any{org.ID, strings.ToLower(bank)}, func(rows *sql.Rows) error {
		var v StatementLine
		var date time.Time
		var amount string
		var reference, description, match sql.NullString
		if err := rows.Scan(&v.ID, &date, &amount, &reference, &description, &match); err != nil {
			return err
		}
		v.Date, v.Reference, v.Description, v.JournalLineID = date.Format(time.DateOnly), reference.String, description.String, match.String
		var err error
		v.Amount, err = minorUnits(amount, org.Precision)
		out.Lines = append(out.Lines, v)
		return err
	})
	if err != nil {
		return out, err
	}
	out.Books, err = l.unmatched(ctx, l.Store, org, account)
	return out, err
}

func (l *Ledger) unmatched(ctx context.Context, r reader, org Organization, account string) ([]BookLine, error) {
	out := []BookLine{}
	err := l.query(ctx, r, "SELECT l.journal_line_id,j.posting_date,l.debit,l.credit,j.memo FROM fin_journal_lines l JOIN fin_journals j ON j.journal_id=l.journal_id LEFT JOIN fin_reconciliation_matches m ON m.journal_line_id=l.journal_line_id WHERE l.organization_id=? AND l.account_id=? AND m.reconciliation_match_id IS NULL ORDER BY j.posting_date DESC"+l.Store.Page(1000, 0), []any{org.ID, account}, func(rows *sql.Rows) error {
		var v BookLine
		var date time.Time
		var debit, credit string
		var memo sql.NullString
		if err := rows.Scan(&v.ID, &date, &debit, &credit, &memo); err != nil {
			return err
		}
		d, err := minorUnits(debit, org.Precision)
		if err != nil {
			return err
		}
		c, err := minorUnits(credit, org.Precision)
		v.Date, v.Amount, v.Memo = date.Format(time.DateOnly), d-c, memo.String
		out = append(out, v)
		return err
	})
	return out, err
}

func (l *Ledger) match(ctx context.Context, tx *sql.Tx, org Organization, reconciliation, line, journalLine string, amount int64) error {
	return l.exec(ctx, tx, "INSERT INTO fin_reconciliation_matches(reconciliation_match_id,organization_id,reconciliation_id,statement_line_id,journal_line_id,matched_amount) VALUES(?,?,?,?,?,CAST(? AS DECIMAL(19,4)))",
		newID(), org.ID, reconciliation, line, journalLine, decimal(amount, org.Precision))
}

// autoMatch pairs each statement line with the unused ledger line of the same amount closest in date,
// within five days.
func autoMatch(lines []StatementLine, books []BookLine) map[int]int {
	used, out := map[int]bool{}, map[int]int{}
	for i, s := range lines {
		best, gap := -1, 5.5
		at, _ := time.Parse(time.DateOnly, s.Date)
		for j, b := range books {
			if used[j] || b.Amount != s.Amount {
				continue
			}
			on, _ := time.Parse(time.DateOnly, b.Date)
			if days := math.Abs(at.Sub(on).Hours() / 24); days < gap {
				best, gap = j, days
			}
		}
		if best >= 0 {
			used[best], out[i] = true, best
		}
	}
	return out
}

// ImportStatement stores bank lines and matches those the ledger already has. It returns the number
// imported and matched.
func (l *Ledger) ImportStatement(ctx context.Context, org Organization, a Actor, bank string, lines []StatementLine) (map[string]int, error) {
	if len(lines) == 0 || len(lines) > 1000 {
		return nil, Invalid("import 1 to 1000 lines at a time")
	}
	parts := []string{org.ID, strings.ToLower(bank)}
	from, to := "", ""
	for i := range lines {
		v := &lines[i]
		var err error
		if v.Date, err = parseDate(v.Date, fmt.Sprintf("line %d date", i+1)); err != nil {
			return nil, err
		}
		if v.Amount == 0 || v.Amount > maxAmount || v.Amount < -maxAmount {
			return nil, Invalid(fmt.Sprintf("line %d needs an amount", i+1))
		}
		if err := errors.Join(text(&v.Reference, "reference", 200), text(&v.Description, "description", 500)); err != nil {
			return nil, Invalid(err.Error())
		}
		parts = append(parts, fmt.Sprintf("%s|%d|%s|%s", v.Date, v.Amount, v.Reference, v.Description))
		if from == "" || v.Date < from {
			from = v.Date
		}
		to = max(to, v.Date)
	}
	digest := l.Keys.Digest(parts...)
	result := map[string]int{"imported": len(lines)}
	err := l.change(ctx, org, func(tx *sql.Tx) error {
		account, err := l.bankLedger(ctx, tx, org, bank)
		if err != nil {
			return err
		}
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_bank_statements WHERE organization_id=? AND import_hash=?", org.ID, digest)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("this statement is already imported")
		}
		statement, reconciliation := newID(), newID()
		if err := l.exec(ctx, tx, "INSERT INTO fin_bank_statements(bank_statement_id,organization_id,bank_account_id,period_start,period_end,import_hash) VALUES(?,?,?,DATE(?),DATE(?),?)",
			statement, org.ID, strings.ToLower(bank), from, to, digest); err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_reconciliations(reconciliation_id,organization_id,statement_id,status,started_at) VALUES(?,?,?,'OPEN',CURRENT_TIMESTAMP)", reconciliation, org.ID, statement); err != nil {
			return err
		}
		books, err := l.unmatched(ctx, tx, org, account)
		if err != nil {
			return err
		}
		matches := autoMatch(lines, books)
		for i, v := range lines {
			id := newID()
			if err := l.exec(ctx, tx, "INSERT INTO fin_bank_statement_lines(bank_statement_line_id,organization_id,statement_id,line_no,posted_on,amount,reference,description) VALUES(?,?,?,?,DATE(?),CAST(? AS DECIMAL(19,4)),?,?)",
				id, org.ID, statement, i+1, v.Date, decimal(v.Amount, org.Precision), nullable(v.Reference), nullable(v.Description)); err != nil {
				return err
			}
			if j, ok := matches[i]; ok {
				if err := l.match(ctx, tx, org, reconciliation, id, books[j].ID, v.Amount); err != nil {
					return err
				}
			}
		}
		result["matched"] = len(matches)
		return l.audit(ctx, tx, org, a, "import", "bank-statement", statement, nil, result)
	})
	return result, err
}

// Match pairs a statement line with a ledger line by hand; an empty journalLine removes its match.
func (l *Ledger) Match(ctx context.Context, org Organization, a Actor, bank, line, journalLine string) error {
	line, journalLine = strings.ToLower(line), strings.ToLower(journalLine)
	return l.change(ctx, org, func(tx *sql.Tx) error {
		account, err := l.bankLedger(ctx, tx, org, bank)
		if err != nil {
			return err
		}
		var statement, amount string
		err = tx.QueryRowContext(ctx, l.Store.SQL("SELECT s.statement_id,s.amount FROM fin_bank_statement_lines s JOIN fin_bank_statements h ON h.bank_statement_id=s.statement_id WHERE s.organization_id=? AND s.bank_statement_line_id=? AND h.bank_account_id=?"), org.ID, line, strings.ToLower(bank)).Scan(&statement, &amount)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "DELETE FROM fin_reconciliation_matches WHERE organization_id=? AND statement_line_id=?", org.ID, line); err != nil {
			return err
		}
		if journalLine != "" {
			value, err := minorUnits(amount, org.Precision)
			if err != nil {
				return err
			}
			books, err := l.unmatched(ctx, tx, org, account)
			if err != nil {
				return err
			}
			found := false
			for _, b := range books {
				found = found || b.ID == journalLine && b.Amount == value
			}
			if !found {
				return Invalid("choose an unmatched ledger line of the same amount")
			}
			var reconciliation string
			if err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT reconciliation_id FROM fin_reconciliations WHERE organization_id=? AND statement_id=?"), org.ID, statement).Scan(&reconciliation); err != nil {
				return err
			}
			if err := l.match(ctx, tx, org, reconciliation, line, journalLine, value); err != nil {
				return err
			}
		}
		return l.audit(ctx, tx, org, a, "match", "statement-line", line, nil, map[string]string{"journalLineId": journalLine})
	})
}

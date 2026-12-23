package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Actor is the signed-in user making a change.
type Actor struct {
	ID   string
	Role string
}

// ErrForbidden is a change the actor's role does not allow.
var ErrForbidden = errors.New("your role does not allow this")

var adminRoles = []string{"OWNER", "ADMIN", "SUPER_ADMIN", "TENANT_ADMIN", "ACCOUNTANT", "FINANCE_ADMIN"}

// Admin reports whether the actor may change tax, banking and company settings and read the audit log.
func (a Actor) Admin() bool { return slices.Contains(adminRoles, a.Role) }

// lock serializes changes of one organization. Call it first in a transaction, so that what is read
// afterwards includes every earlier change.
func (l *Ledger) lock(ctx context.Context, tx *sql.Tx, org Organization) error {
	var id string
	return tx.QueryRowContext(ctx, l.Store.SQL("SELECT organization_id FROM fin_organizations WHERE organization_id=? FOR UPDATE"), org.ID).Scan(&id)
}

// change runs fn in a transaction that holds the organization's lock.
func (l *Ledger) change(ctx context.Context, org Organization, fn func(*sql.Tx) error) error {
	if l.Keys == nil {
		return errors.New("encryption keys are not configured")
	}
	return l.write(ctx, func(tx *sql.Tx) error {
		if err := l.lock(ctx, tx, org); err != nil {
			return err
		}
		return fn(tx)
	})
}

// next returns the next number of a series. The caller holds the organization's lock.
func (l *Ledger) next(ctx context.Context, tx *sql.Tx, org Organization, key string) (int64, error) {
	var n int64
	err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT next_no FROM fin_sequences WHERE organization_id=? AND sequence_key=?"), org.ID, key).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, l.exec(ctx, tx, "INSERT INTO fin_sequences(organization_id,sequence_key,next_no) VALUES(?,?,2)", org.ID, key)
	}
	if err != nil {
		return 0, err
	}
	return n, l.exec(ctx, tx, "UPDATE fin_sequences SET next_no=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND sequence_key=?", n+1, org.ID, key)
}

// seal encrypts v as JSON for one row.
func (l *Ledger) seal(v any, table, org, id string) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return l.Keys.Seal(raw, table, org, id), nil
}

func (l *Ledger) unseal(sealed string, v any, table, org, id string) error {
	if l.Keys == nil {
		return errors.New("encryption keys are not configured")
	}
	raw, err := l.Keys.Open(sealed, table, org, id)
	if err != nil {
		return fmt.Errorf("%s %s: %w", table, id, err)
	}
	return json.Unmarshal(raw, v)
}

// AuditEntry is one recorded change.
type AuditEntry struct {
	Seq      int64           `json:"seq"`
	Actor    string          `json:"actor"`
	Action   string          `json:"action"`
	Entity   string          `json:"entity"`
	EntityID string          `json:"entityId"`
	At       string          `json:"at"`
	Detail   json.RawMessage `json:"detail"`
}

type change struct {
	Before any `json:"before,omitempty"`
	After  any `json:"after,omitempty"`
}

// audit appends to the organization's log. Each entry's hash covers the one before it, so an edited or
// removed row breaks the chain. The caller holds the organization's lock.
func (l *Ledger) audit(ctx context.Context, tx *sql.Tx, org Organization, a Actor, action, entity, id string, before, after any) error {
	seq, err := l.next(ctx, tx, org, "audit")
	if err != nil {
		return err
	}
	previous := ""
	if seq > 1 {
		if err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT hash FROM fin_audit_log WHERE organization_id=? AND seq=?"), org.ID, seq-1).Scan(&previous); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(change{before, after})
	if err != nil {
		return err
	}
	row := newID()
	at := time.Now().UTC().Format(time.RFC3339Nano)
	hash := l.Keys.Digest(org.ID, fmt.Sprint(seq), previous, a.ID, action, entity, id, at, string(raw))
	return l.exec(ctx, tx, "INSERT INTO fin_audit_log(audit_id,organization_id,seq,actor,action,entity,entity_id,detail,prev_hash,hash,occurred_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		row, org.ID, seq, a.ID, action, entity, id, l.Keys.Seal(raw, "fin_audit_log", org.ID, row), nullable(previous), hash, at)
}

// Record logs a change made outside the books, such as to the chart of accounts.
func (l *Ledger) Record(ctx context.Context, org Organization, a Actor, action, entity, id string, after any) error {
	return l.change(ctx, org, func(tx *sql.Tx) error { return l.audit(ctx, tx, org, a, action, entity, id, nil, after) })
}

// AuditLog is a page of the log, newest first, and whether the whole chain still verifies.
type AuditLog struct {
	Items    []AuditEntry `json:"items"`
	Total    int          `json:"total"`
	Intact   bool         `json:"intact"`
	BrokenAt int64        `json:"brokenAt,omitempty"`
}

// Audit reads the log and checks its chain.
func (l *Ledger) Audit(ctx context.Context, org Organization, a Actor, limit, offset int) (AuditLog, error) {
	out := AuditLog{Items: []AuditEntry{}, Intact: true}
	if !a.Admin() {
		return out, ErrForbidden
	}
	previous, expected := "", int64(1)
	var all []AuditEntry
	err := l.query(ctx, l.Store, "SELECT audit_id,seq,actor,action,entity,entity_id,detail,prev_hash,hash,occurred_at FROM fin_audit_log WHERE organization_id=? ORDER BY seq", []any{org.ID}, func(rows *sql.Rows) error {
		var e AuditEntry
		var row, detail, hash string
		var prev sql.NullString
		if err := rows.Scan(&row, &e.Seq, &e.Actor, &e.Action, &e.Entity, &e.EntityID, &detail, &prev, &hash, &e.At); err != nil {
			return err
		}
		raw, err := l.Keys.Open(detail, "fin_audit_log", org.ID, row)
		ok := err == nil && e.Seq == expected && prev.String == previous &&
			hash == l.Keys.Digest(org.ID, fmt.Sprint(e.Seq), previous, e.Actor, e.Action, e.Entity, e.EntityID, e.At, string(raw))
		if !ok && out.Intact {
			out.Intact, out.BrokenAt = false, e.Seq
		}
		if err == nil {
			e.Detail = raw
		}
		previous, expected = hash, e.Seq+1
		all = append(all, e)
		return nil
	})
	if err != nil {
		return out, err
	}
	slices.Reverse(all)
	out.Total = len(all)
	if offset < len(all) {
		out.Items = all[offset:min(offset+limit, len(all))]
	}
	return out, nil
}

// system accounts are created the first time a posting needs them.
var systemAccounts = map[string][2]string{
	"accounts-receivable": {"Accounts receivable", "ASSET"},
	"payables":            {"Accounts payable", "LIABILITY"},
	"sales":               {"Sales", "INCOME"},
	"purchases":           {"Purchases and expenses", "EXPENSE"},
	"tds-receivable":      {"Tax deducted by customers", "ASSET"},
	"tds-payable":         {"Tax deducted at source payable", "LIABILITY"},
}

// account returns the id of the account with code, creating it if missing.
func (l *Ledger) account(ctx context.Context, tx *sql.Tx, org Organization, code, name, kind string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT account_id FROM fin_accounts WHERE organization_id=? AND account_code=?"), org.ID, code).Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	id = stableID(org.ID, "account/"+code)
	return id, l.insertAccount(ctx, tx, org.ID, id, code, name, kind)
}

func (l *Ledger) system(ctx context.Context, tx *sql.Tx, org Organization, code string) (string, error) {
	a := systemAccounts[code]
	return l.account(ctx, tx, org, code, a[0], a[1])
}

// postings collects the sides of a journal by account: positive is a debit.
type postings struct {
	order []string
	sum   map[string]int64
}

func (p *postings) add(account string, debit int64) {
	if p.sum == nil {
		p.sum = map[string]int64{}
	}
	if _, ok := p.sum[account]; !ok {
		p.order = append(p.order, account)
	}
	p.sum[account] += debit
}

// post writes the collected sides and returns the journal id.
func (l *Ledger) post(ctx context.Context, tx *sql.Tx, org Organization, event, date, memo string, p postings) (string, error) {
	if r := []rune(memo); len(r) > 200 {
		memo = string(r[:200])
	}
	j := Journal{EventID: event, Date: date, Description: strings.TrimSpace(memo)}
	for _, account := range p.order {
		switch v := p.sum[account]; {
		case v > 0:
			j.Lines = append(j.Lines, Line{AccountID: account, Debit: v})
		case v < 0:
			j.Lines = append(j.Lines, Line{AccountID: account, Credit: -v})
		}
	}
	_, id, _ := identify(org.ID, j)
	return id, l.postTx(ctx, tx, org, j, "")
}

// reverse posts the mirror image of a journal.
func (l *Ledger) reverse(ctx context.Context, tx *sql.Tx, org Organization, journal, event, date, memo string) (string, error) {
	var p postings
	err := l.query(ctx, tx, "SELECT account_id,debit,credit FROM fin_journal_lines WHERE organization_id=? AND journal_id=? ORDER BY line_no", []any{org.ID, journal}, func(rows *sql.Rows) error {
		var account, debit, credit string
		if err := rows.Scan(&account, &debit, &credit); err != nil {
			return err
		}
		d, err := minorUnits(debit, org.Precision)
		if err != nil {
			return err
		}
		c, err := minorUnits(credit, org.Precision)
		p.add(account, c-d)
		return err
	})
	if err != nil {
		return "", err
	}
	if len(p.order) == 0 {
		return "", ErrNotFound
	}
	n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_reconciliation_matches m JOIN fin_journal_lines l ON l.journal_line_id=m.journal_line_id WHERE l.organization_id=? AND l.journal_id=?", org.ID, journal)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return "", Invalid("the entry is matched to a bank statement; unmatch it first")
	}
	return l.post(ctx, tx, org, event, date, memo, p)
}

// PostManual posts a journal entered by a user and logs it.
func (l *Ledger) PostManual(ctx context.Context, org Organization, a Actor, j Journal) (string, error) {
	if err := j.Validate(); err != nil {
		return "", err
	}
	// Where documents need a second person, a journal typed by hand needs an administrator.
	profile, err := l.profile(ctx, l.Store, org)
	if err != nil {
		return "", err
	}
	if profile.RequireApproval && !a.Admin() {
		return "", ErrForbidden
	}
	// The memo of a tax payment is what marks a month as paid.
	if strings.HasPrefix(strings.TrimSpace(j.Description), gstPayment) {
		return "", Invalid("descriptions starting with \"GST payment\" are reserved for tax payments")
	}
	_, id, hash := identify(org.ID, j)
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		if seen, err := l.posted(ctx, tx, org.ID, id, hash); err != nil || seen {
			return err
		}
		if err := l.postTx(ctx, tx, org, j, ""); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "post", "journal", id, nil, j)
	})
	return id, err
}

// ReverseJournal cancels a manual journal. Documents and payments are voided instead.
func (l *Ledger) ReverseJournal(ctx context.Context, org Organization, a Actor, journal, date string) (string, error) {
	journal = strings.ToLower(journal)
	date, err := postingDate(date)
	if err != nil {
		return "", err
	}
	var id string
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		n, err := l.count(ctx, tx, "SELECT (SELECT COUNT(*) FROM fin_documents WHERE organization_id=? AND (journal_id=? OR void_journal_id=?))+(SELECT COUNT(*) FROM fin_payments WHERE organization_id=? AND (journal_id=? OR void_journal_id=?)) FROM fin_organizations WHERE organization_id=?",
			org.ID, journal, journal, org.ID, journal, journal, org.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("void the document or payment that posted this entry")
		}
		n, err = l.count(ctx, tx, "SELECT COUNT(*) FROM fin_sequences WHERE organization_id=? AND sequence_key=?", org.ID, "rev-"+journal)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("the entry is already reversed")
		}
		if _, err := l.next(ctx, tx, org, "rev-"+journal); err != nil {
			return err
		}
		memo := "Reversal of " + journal
		var original sql.NullString
		if err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT memo FROM fin_journals WHERE organization_id=? AND journal_id=?"), org.ID, journal).Scan(&original); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if strings.HasPrefix(original.String, gstPayment) {
			// A reversed tax payment has to reopen its month.
			if strings.HasSuffix(original.String, " reversed") {
				return Invalid("pay the month again instead of reversing the reversal")
			}
			memo = original.String + " reversed"
		}
		if id, err = l.reverse(ctx, tx, org, journal, "rev-"+journal, date, memo); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "reverse", "journal", journal, nil, map[string]string{"reversal": id, "date": date})
	})
	return id, err
}

// postingDate reads an optional date; empty means today.
func postingDate(date string) (string, error) {
	if date == "" {
		return time.Now().UTC().Format(time.DateOnly), nil
	}
	return parseDate(date, "date")
}

// text trims v and refuses it when longer than max characters.
func text(v *string, name string, max int) error {
	*v = strings.TrimSpace(*v)
	if len([]rune(*v)) > max {
		return Invalid(fmt.Sprintf("%s is longer than %d characters", name, max))
	}
	return nil
}

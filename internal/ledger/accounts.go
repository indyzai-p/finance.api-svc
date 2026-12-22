package ledger

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

// AccountTypes are the kinds of ledger account.
var AccountTypes = []string{"ASSET", "LIABILITY", "EQUITY", "INCOME", "EXPENSE"}

// Account is one line of the chart of accounts.
type Account struct {
	ID   string `json:"id"`
	Code string `json:"code"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func (a *Account) validate() error {
	a.Code, a.Name, a.Type = strings.TrimSpace(a.Code), strings.TrimSpace(a.Name), strings.ToUpper(strings.TrimSpace(a.Type))
	switch {
	case a.Code == "" || len(a.Code) > 50 || ValidUUID(a.Code):
		return Invalid("account code must be 1 to 50 characters and not a UUID")
	case a.Name == "" || len(a.Name) > 180:
		return Invalid("account name must be 1 to 180 characters")
	case !slices.Contains(AccountTypes, a.Type):
		return Invalid("account type must be " + strings.Join(AccountTypes, ", "))
	}
	return nil
}

func (l *Ledger) insertAccount(ctx context.Context, tx *sql.Tx, org, id, code, name, kind string) error {
	return l.exec(ctx, tx, "INSERT INTO fin_accounts(account_id,organization_id,account_code,name,account_type) VALUES(?,?,?,?,?)", id, org, code, name, kind)
}

// findAccount resolves an account id or code to the account id.
func (l *Ledger) findAccount(ctx context.Context, r reader, org, ref string) (string, error) {
	q := "SELECT account_id FROM fin_accounts WHERE organization_id=? AND account_code=?"
	if ValidUUID(ref) {
		q = "SELECT account_id FROM fin_accounts WHERE organization_id=? AND account_id=?"
		ref = strings.ToLower(ref)
	}
	var id string
	err := r.QueryRowContext(ctx, l.Store.SQL(q), org, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Invalid("unknown ledger account")
	}
	return id, err
}

// Accounts lists the chart of accounts by code.
func (l *Ledger) Accounts(ctx context.Context, org Organization) ([]Account, error) {
	out := []Account{}
	err := l.query(ctx, l.Store, "SELECT account_id,account_code,name,account_type FROM fin_accounts WHERE organization_id=? ORDER BY account_code", []any{org.ID}, func(rows *sql.Rows) error {
		var a Account
		err := rows.Scan(&a.ID, &a.Code, &a.Name, &a.Type)
		out = append(out, a)
		return err
	})
	return out, err
}

// CreateAccount adds an account.
func (l *Ledger) CreateAccount(ctx context.Context, org Organization, a Account) (Account, error) {
	if err := a.validate(); err != nil {
		return a, err
	}
	a.ID = newID()
	err := l.write(ctx, func(tx *sql.Tx) error {
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_accounts WHERE organization_id=? AND account_code=?", org.ID, a.Code)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("an account with this code already exists")
		}
		return l.insertAccount(ctx, tx, org.ID, a.ID, a.Code, a.Name, a.Type)
	})
	return a, err
}

// UpdateAccount renames an account. The code is how events find it, so it never changes; the type
// changes only while nothing is posted to the account.
func (l *Ledger) UpdateAccount(ctx context.Context, org Organization, id string, in Account) (Account, error) {
	var a Account
	err := l.write(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT account_id,account_code,name,account_type FROM fin_accounts WHERE organization_id=? AND account_id=?"), org.ID, id).Scan(&a.ID, &a.Code, &a.Name, &a.Type)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		previous := a.Type
		a.Name, a.Type = in.Name, in.Type
		if err := a.validate(); err != nil {
			return err
		}
		if a.Type != previous {
			n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_journal_lines WHERE organization_id=? AND account_id=?", org.ID, a.ID)
			if err != nil {
				return err
			}
			if n > 0 {
				return Invalid("the type cannot change after journals are posted to the account")
			}
		}
		return l.exec(ctx, tx, "UPDATE fin_accounts SET name=?,account_type=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND account_id=?", a.Name, a.Type, org.ID, a.ID)
	})
	return a, err
}

// DeleteAccount removes an account that nothing refers to.
func (l *Ledger) DeleteAccount(ctx context.Context, org Organization, id string) error {
	return l.write(ctx, func(tx *sql.Tx) error {
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_journal_lines WHERE organization_id=? AND account_id=?", org.ID, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("account is used by journal lines and cannot be deleted")
		}
		n, err = l.count(ctx, tx, "SELECT COUNT(*) FROM fin_account_mappings WHERE organization_id=? AND (debit_account_id=? OR credit_account_id=?)", org.ID, id, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("account is used by account mappings and cannot be deleted")
		}
		res, err := tx.ExecContext(ctx, l.Store.SQL("DELETE FROM fin_accounts WHERE organization_id=? AND account_id=?"), org.ID, id)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err != nil || affected == 0 {
			return errors.Join(err, ErrNotFound)
		}
		return nil
	})
}

// Mapping names the accounts an accounting event posts to.
type Mapping struct {
	EventType string `json:"eventType"`
	Label     string `json:"label,omitempty"`
	DebitID   string `json:"debitAccountId"`
	CreditID  string `json:"creditAccountId"`
}

// MappingEvents are the event types that need a mapping.
var MappingEvents = []string{PurchaseReceived, InventoryGain, InventoryLoss}

// Mappings lists the account mappings.
func (l *Ledger) Mappings(ctx context.Context, org Organization) ([]Mapping, error) {
	out := []Mapping{}
	err := l.query(ctx, l.Store, "SELECT d.event_type,d.label,m.debit_account_id,m.credit_account_id FROM fin_default_mappings d LEFT JOIN fin_account_mappings m ON m.organization_id=? AND m.event_type=d.event_type AND m.business_type_id IS NULL ORDER BY d.event_type", []any{org.ID}, func(rows *sql.Rows) error {
		var m Mapping
		var debit, credit sql.NullString
		err := rows.Scan(&m.EventType, &m.Label, &debit, &credit)
		m.DebitID, m.CreditID = debit.String, credit.String
		out = append(out, m)
		return err
	})
	return out, err
}

// SetMapping chooses the accounts of one event type.
func (l *Ledger) SetMapping(ctx context.Context, org Organization, m Mapping) error {
	if !slices.Contains(MappingEvents, m.EventType) {
		return Invalid("unknown event type")
	}
	if !ValidUUID(m.DebitID) || !ValidUUID(m.CreditID) || strings.EqualFold(m.DebitID, m.CreditID) {
		return Invalid("choose two different accounts")
	}
	return l.write(ctx, func(tx *sql.Tx) error {
		debit, err := l.findAccount(ctx, tx, org.ID, m.DebitID)
		if err != nil {
			return err
		}
		credit, err := l.findAccount(ctx, tx, org.ID, m.CreditID)
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "DELETE FROM fin_account_mappings WHERE organization_id=? AND event_type=? AND business_type_id IS NULL", org.ID, m.EventType); err != nil {
			return err
		}
		return l.exec(ctx, tx, "INSERT INTO fin_account_mappings(account_mapping_id,organization_id,event_type,debit_account_id,credit_account_id) VALUES(?,?,?,?,?)", newID(), org.ID, m.EventType, debit, credit)
	})
}

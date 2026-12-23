package ledger

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Organization is the ledger of one auth-service tenant.
type Organization struct {
	ID        string `json:"id"`
	TenantID  string `json:"tenantId"`
	Name      string `json:"name"`
	Currency  string `json:"currency"`
	Precision int    `json:"minorUnits"`
}

// minorUnits is the number of decimal places of a currency the ledger accepts (fin_currencies).
func (l *Ledger) minorUnits(ctx context.Context, r reader, code string) (int, error) {
	var n int
	err := r.QueryRowContext(ctx, l.Store.SQL("SELECT minor_units FROM fin_currencies WHERE currency_code=?"), code).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, Invalid("unsupported currency " + code)
	}
	return n, err
}

// Currency is one currency a ledger can be kept in.
type Currency struct {
	Code       string `json:"code"`
	Name       string `json:"name"`
	MinorUnits int    `json:"minorUnits"`
}

// Currencies lists the currencies a ledger can be kept in.
func (l *Ledger) Currencies(ctx context.Context) ([]Currency, error) {
	out := []Currency{}
	err := l.query(ctx, l.Store, "SELECT currency_code,currency_name,minor_units FROM fin_currencies ORDER BY currency_code", nil, func(rows *sql.Rows) error {
		var c Currency
		err := rows.Scan(&c.Code, &c.Name, &c.MinorUnits)
		out = append(out, c)
		return err
	})
	return out, err
}

func currencyCode(code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 3 || strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return "", Invalid("currency must be a three letter ISO 4217 code")
	}
	return code, nil
}

func (l *Ledger) findOrganization(ctx context.Context, r reader, tenant string) (Organization, error) {
	var o Organization
	err := r.QueryRowContext(ctx, l.Store.SQL("SELECT organization_id,tenant_id,name,base_currency,minor_units FROM fin_organizations WHERE tenant_id=?"), tenant).
		Scan(&o.ID, &o.TenantID, &o.Name, &o.Currency, &o.Precision)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	return o, err
}

// Organization returns the tenant's ledger, creating it with the default chart of accounts on first
// use. name and currency only apply when it is created; an empty currency means DefaultCurrency.
func (l *Ledger) Organization(ctx context.Context, tenant, name, currency string) (Organization, error) {
	if tenant == "" || len(tenant) > 80 {
		return Organization{}, Invalid("invalid organization")
	}
	o, err := l.findOrganization(ctx, l.Store, tenant)
	if !errors.Is(err, ErrNotFound) {
		return o, err
	}
	if currency == "" {
		currency = l.DefaultCurrency
	}
	if currency, err = currencyCode(currency); err != nil {
		return o, err
	}
	if name = strings.TrimSpace(name); name == "" {
		name = tenant
	}
	if r := []rune(name); len(r) > 180 {
		name = string(r[:180])
	}
	precision, err := l.minorUnits(ctx, l.Store, currency)
	if err != nil {
		return o, err
	}
	o = Organization{ID: stableID("finance/organization", tenant), TenantID: tenant, Name: name, Currency: currency, Precision: precision}
	err = l.write(ctx, func(tx *sql.Tx) error { return l.create(ctx, tx, o) })
	if err != nil {
		// Another request may have created it in the meantime.
		if existing, lookup := l.findOrganization(ctx, l.Store, tenant); lookup == nil {
			return existing, nil
		}
		return Organization{}, err
	}
	return o, nil
}

func (l *Ledger) create(ctx context.Context, tx *sql.Tx, o Organization) error {
	if err := l.exec(ctx, tx, "INSERT INTO fin_organizations(organization_id,tenant_id,name,base_currency,minor_units) VALUES(?,?,?,?,?)", o.ID, o.TenantID, o.Name, o.Currency, o.Precision); err != nil {
		return err
	}
	// The starting chart of accounts, posting rules and periods are seed rows of the schema.
	var accounts [][3]string
	err := l.query(ctx, tx, "SELECT account_code,account_name,account_type FROM fin_default_accounts ORDER BY account_code", nil, func(rows *sql.Rows) error {
		var a [3]string
		err := rows.Scan(&a[0], &a[1], &a[2])
		accounts = append(accounts, a)
		return err
	})
	if err != nil {
		return err
	}
	var mappings [][3]string
	err = l.query(ctx, tx, "SELECT event_type,debit_code,credit_code FROM fin_default_mappings ORDER BY event_type", nil, func(rows *sql.Rows) error {
		var m [3]string
		err := rows.Scan(&m[0], &m[1], &m[2])
		mappings = append(mappings, m)
		return err
	})
	if err != nil {
		return err
	}
	var periods []string
	err = l.query(ctx, tx, "SELECT period_code FROM fin_default_periods", nil, func(rows *sql.Rows) error {
		var code string
		err := rows.Scan(&code)
		periods = append(periods, code)
		return err
	})
	if err != nil {
		return err
	}
	if len(accounts) == 0 || len(periods) == 0 {
		return errors.New("finance seed data is missing: install the finance schema with its reference data")
	}
	for _, a := range accounts {
		if err := l.insertAccount(ctx, tx, o.ID, stableID(o.ID, "account/"+a[0]), a[0], a[1], a[2]); err != nil {
			return err
		}
	}
	for _, m := range mappings {
		err := l.exec(ctx, tx, "INSERT INTO fin_account_mappings(account_mapping_id,organization_id,event_type,debit_account_id,credit_account_id) VALUES(?,?,?,?,?)",
			stableID(o.ID, "mapping/"+m[0]), o.ID, m[0], stableID(o.ID, "account/"+m[1]), stableID(o.ID, "account/"+m[2]))
		if err != nil {
			return err
		}
	}
	for _, code := range periods {
		err := l.exec(ctx, tx, "INSERT INTO fin_fiscal_periods(fiscal_period_id,organization_id,period_code,date_from,date_to,status) SELECT ?,?,period_code,date_from,date_to,status FROM fin_default_periods WHERE period_code=?",
			stableID(o.ID, "period/"+code), o.ID, code)
		if err != nil {
			return err
		}
	}
	return nil
}

// SetCurrency changes the ledger currency, which is possible only while nothing has been posted.
func (l *Ledger) SetCurrency(ctx context.Context, tenant, currency string) (Organization, error) {
	currency, err := currencyCode(currency)
	if err != nil {
		return Organization{}, err
	}
	var o Organization
	err = l.write(ctx, func(tx *sql.Tx) error {
		if o, err = l.findOrganization(ctx, tx, tenant); err != nil || o.Currency == currency {
			return err
		}
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_journals WHERE organization_id=?", o.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("the currency cannot change after journals are posted")
		}
		if n, err = l.count(ctx, tx, "SELECT COUNT(*) FROM fin_documents WHERE organization_id=?", o.ID); err != nil {
			return err
		}
		if n > 0 {
			return Invalid("the currency cannot change once invoices or bills exist")
		}
		o.Currency = currency
		if o.Precision, err = l.minorUnits(ctx, tx, currency); err != nil {
			return err
		}
		return l.exec(ctx, tx, "UPDATE fin_organizations SET base_currency=?,minor_units=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=?", o.Currency, o.Precision, o.ID)
	})
	return o, err
}

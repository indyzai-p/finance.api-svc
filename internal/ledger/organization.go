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

// precisions lists the currencies that do not have two decimal places.
var precisions = map[string]int{
	"BIF": 0, "CLP": 0, "DJF": 0, "GNF": 0, "ISK": 0, "JPY": 0, "KMF": 0, "KRW": 0, "PYG": 0, "RWF": 0, "UGX": 0,
	"VND": 0, "VUV": 0, "XAF": 0, "XOF": 0, "XPF": 0,
	"BHD": 3, "IQD": 3, "JOD": 3, "KWD": 3, "LYD": 3, "OMR": 3, "TND": 3,
}

// Precision is the number of decimal places of a currency.
func Precision(currency string) int {
	if p, ok := precisions[currency]; ok {
		return p
	}
	return 2
}

func currencyCode(code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 3 || strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return "", Invalid("currency must be a three letter ISO 4217 code")
	}
	return code, nil
}

// The accounts and mappings every new ledger starts with. POS events post to these codes.
var (
	defaultAccounts = []struct{ code, name, kind string }{
		{"cash", "Cash", "ASSET"},
		{"sales", "Sales", "INCOME"},
		{"sales-tax", "Sales tax payable", "LIABILITY"},
		{"inventory", "Inventory", "ASSET"},
		{"payables", "Accounts payable", "LIABILITY"},
		{"inventory-gain", "Inventory gains", "INCOME"},
		{"inventory-loss", "Inventory losses", "EXPENSE"},
	}
	defaultMappings = []struct{ event, debit, credit string }{
		{PurchaseReceived, "inventory", "payables"},
		{InventoryGain, "inventory", "inventory-gain"},
		{InventoryLoss, "inventory-loss", "inventory"},
	}
)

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
	o = Organization{ID: stableID("finance/organization", tenant), TenantID: tenant, Name: name, Currency: currency, Precision: Precision(currency)}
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
	for _, a := range defaultAccounts {
		if err := l.insertAccount(ctx, tx, o.ID, stableID(o.ID, "account/"+a.code), a.code, a.name, a.kind); err != nil {
			return err
		}
	}
	for _, m := range defaultMappings {
		err := l.exec(ctx, tx, "INSERT INTO fin_account_mappings(account_mapping_id,organization_id,event_type,debit_account_id,credit_account_id) VALUES(?,?,?,?,?)",
			stableID(o.ID, "mapping/"+m.event), o.ID, m.event, stableID(o.ID, "account/"+m.debit), stableID(o.ID, "account/"+m.credit))
		if err != nil {
			return err
		}
	}
	return l.exec(ctx, tx, "INSERT INTO fin_fiscal_periods(fiscal_period_id,organization_id,period_code,date_from,date_to,status) VALUES(?,?,?,DATE(?),DATE(?),?)",
		stableID(o.ID, "period/default"), o.ID, "DEFAULT", "2000-01-01", "2099-12-31", Open)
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
		o.Currency, o.Precision = currency, Precision(currency)
		return l.exec(ctx, tx, "UPDATE fin_organizations SET base_currency=?,minor_units=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=?", o.Currency, o.Precision, o.ID)
	})
	return o, err
}

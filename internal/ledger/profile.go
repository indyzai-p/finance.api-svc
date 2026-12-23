package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"indyzai/finance/internal/rules"
)

// Contact is the private part of a company or party record. It is stored encrypted.
type Contact struct {
	TaxID      string `json:"taxId,omitempty"`
	PAN        string `json:"pan,omitempty"`
	Email      string `json:"email,omitempty"`
	Phone      string `json:"phone,omitempty"`
	Address    string `json:"address,omitempty"`
	City       string `json:"city,omitempty"`
	PostalCode string `json:"postalCode,omitempty"`
}

func (c *Contact) validate(p rules.Pack) error {
	for _, f := range []struct {
		v    *string
		name string
		max  int
	}{{&c.TaxID, p.TaxIDLabel, 30}, {&c.PAN, "PAN", 20}, {&c.Email, "email", 160}, {&c.Phone, "phone", 40}, {&c.Address, "address", 400}, {&c.City, "city", 80}, {&c.PostalCode, "postal code", 20}} {
		if err := text(f.v, f.name, f.max); err != nil {
			return err
		}
	}
	c.TaxID, c.PAN = rules.NormalizeID(c.TaxID), rules.NormalizeID(c.PAN)
	if c.TaxID != "" && !p.ValidTaxID(c.TaxID) {
		return Invalid(p.TaxIDLabel + " is not valid for " + p.Name)
	}
	if c.Email != "" && !strings.Contains(c.Email, "@") {
		return Invalid("email is not valid")
	}
	return nil
}

// Profile is the organization's legal identity, which decides the rules that apply to it.
type Profile struct {
	Country          string  `json:"country"`
	Region           string  `json:"region"`
	LegalName        string  `json:"legalName"`
	TaxScheme        string  `json:"taxScheme"` // REGISTERED or UNREGISTERED
	RequireApproval  bool    `json:"requireApproval"`
	FiscalStartMonth int     `json:"fiscalStartMonth"`
	Contact          Contact `json:"contact"`
	// AutoPrepareGST is changed on its own, not with the rest of the profile.
	AutoPrepareGST bool `json:"autoPrepareGst"`
	// Configured is false until the profile is first saved.
	Configured bool `json:"configured"`
}

// privateProfile is what a profile keeps encrypted.
type privateProfile struct {
	Contact
	AutoPrepareGST bool `json:"autoPrepareGst,omitempty"`
}

var currencyCountry = map[string]string{"INR": "IN", "GBP": "GB", "AED": "AE", "SAR": "SA", "BHD": "BH", "OMR": "OM", "QAR": "QA", "KWD": "KW", "EUR": "DE"}

// Profile returns the saved profile, or the defaults suggested by the ledger currency.
func (l *Ledger) Profile(ctx context.Context, org Organization) (Profile, error) {
	return l.profile(ctx, l.Store, org)
}

func (l *Ledger) profile(ctx context.Context, r reader, org Organization) (Profile, error) {
	var p Profile
	var region sql.NullString
	var sealed string
	var approval int
	err := r.QueryRowContext(ctx, l.Store.SQL("SELECT country,region,legal_name,tax_scheme,sealed,require_approval,fiscal_start_month FROM fin_org_profiles WHERE organization_id=?"), org.ID).
		Scan(&p.Country, &region, &p.LegalName, &p.TaxScheme, &sealed, &approval, &p.FiscalStartMonth)
	if errors.Is(err, sql.ErrNoRows) {
		p.Country = currencyCountry[org.Currency]
		if p.Country == "" {
			p.Country = "IN"
		}
		pack, _ := rules.Lookup(p.Country, rules.Override{})
		p.LegalName, p.TaxScheme, p.FiscalStartMonth = org.Name, "REGISTERED", pack.FiscalStartMonth
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Region, p.RequireApproval, p.Configured = region.String, approval == 1, true
	var private privateProfile
	err = l.unseal(sealed, &private, "fin_org_profiles", org.ID, org.ID)
	p.Contact, p.AutoPrepareGST = private.Contact, private.AutoPrepareGST
	return p, err
}

func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SaveProfile stores the organization's profile.
func (l *Ledger) SaveProfile(ctx context.Context, org Organization, a Actor, p Profile) (Profile, error) {
	if !a.Admin() {
		return p, ErrForbidden
	}
	p.Country = strings.ToUpper(strings.TrimSpace(p.Country))
	pack, ok := rules.Lookup(p.Country, rules.Override{})
	if !ok {
		return p, Invalid("there are no rules for this country yet")
	}
	if err := text(&p.LegalName, "legal name", 180); err != nil {
		return p, err
	}
	switch {
	case p.LegalName == "":
		return p, Invalid("the legal name is required")
	case p.TaxScheme != "REGISTERED" && p.TaxScheme != "UNREGISTERED":
		return p, Invalid("tax scheme must be REGISTERED or UNREGISTERED")
	case (pack.Regime == "GST" || p.Region != "") && (p.Region == "" || !pack.HasRegion(p.Region)):
		return p, Invalid("choose a state or emirate of " + pack.Name)
	case p.FiscalStartMonth < 1 || p.FiscalStartMonth > 12:
		return p, Invalid("the financial year starts in a month from 1 to 12")
	}
	if err := p.Contact.validate(pack); err != nil {
		return p, err
	}
	p.Configured = true
	err := l.change(ctx, org, func(tx *sql.Tx) error {
		before, err := l.profile(ctx, tx, org)
		if err != nil {
			return err
		}
		p.AutoPrepareGST = before.AutoPrepareGST
		sealed, err := l.seal(privateProfile{p.Contact, p.AutoPrepareGST}, "fin_org_profiles", org.ID, org.ID)
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "DELETE FROM fin_org_profiles WHERE organization_id=?", org.ID); err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_org_profiles(organization_id,country,region,legal_name,tax_scheme,sealed,require_approval,fiscal_start_month) VALUES(?,?,?,?,?,?,?,?)",
			org.ID, p.Country, nullable(p.Region), p.LegalName, p.TaxScheme, sealed, flag(p.RequireApproval), p.FiscalStartMonth); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "save", "profile", org.ID, before, p)
	})
	return p, err
}

func (l *Ledger) override(ctx context.Context, r reader, org Organization, country string) (rules.Override, error) {
	var o rules.Override
	var body string
	err := r.QueryRowContext(ctx, l.Store.SQL("SELECT body FROM fin_tax_rules WHERE organization_id=? AND country=?"), org.ID, country).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	return o, json.Unmarshal([]byte(body), &o)
}

func (l *Ledger) pack(ctx context.Context, r reader, org Organization, country string) (rules.Pack, error) {
	o, err := l.override(ctx, r, org, country)
	if err != nil {
		return rules.Pack{}, err
	}
	p, ok := rules.Lookup(country, o)
	if !ok {
		return p, Invalid("there are no rules for " + country)
	}
	return p, nil
}

// Rules is the pack in force for the organization and what it changed.
type Rules struct {
	Pack     rules.Pack     `json:"pack"`
	Override rules.Override `json:"override"`
}

// Rules returns the rules of the organization's country.
func (l *Ledger) Rules(ctx context.Context, org Organization) (Rules, error) {
	var out Rules
	p, err := l.profile(ctx, l.Store, org)
	if err != nil {
		return out, err
	}
	if out.Override, err = l.override(ctx, l.Store, org, p.Country); err != nil {
		return out, err
	}
	out.Pack, _ = rules.Lookup(p.Country, out.Override)
	return out, nil
}

// SaveRules replaces the organization's own codes for its country.
func (l *Ledger) SaveRules(ctx context.Context, org Organization, a Actor, o rules.Override) (Rules, error) {
	if !a.Admin() {
		return Rules{}, ErrForbidden
	}
	if err := o.Validate(); err != nil {
		return Rules{}, Invalid(err.Error())
	}
	body, err := json.Marshal(o)
	if err != nil {
		return Rules{}, err
	}
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		p, err := l.profile(ctx, tx, org)
		if err != nil {
			return err
		}
		before, err := l.override(ctx, tx, org, p.Country)
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "DELETE FROM fin_tax_rules WHERE organization_id=? AND country=?", org.ID, p.Country); err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_tax_rules(organization_id,country,body,updated_by) VALUES(?,?,?,?)", org.ID, p.Country, string(body), a.ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "save", "tax-rules", p.Country, before, o)
	})
	if err != nil {
		return Rules{}, err
	}
	return l.Rules(ctx, org)
}

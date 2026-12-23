package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"indyzai/finance/internal/rules"
)

// Banking is where a party or the organization is paid. It is stored encrypted.
type Banking struct {
	Holder        string `json:"holder,omitempty"`
	BankName      string `json:"bankName,omitempty"`
	AccountNumber string `json:"accountNumber,omitempty"`
	IBAN          string `json:"iban,omitempty"`
	SWIFT         string `json:"swift,omitempty"`
	IFSC          string `json:"ifsc,omitempty"`
}

const hidden = "••••"

func mask(v string) string {
	if v == "" {
		return ""
	}
	if r := []rune(v); len(r) > 4 {
		return hidden + string(r[len(r)-4:])
	}
	return hidden
}

func (b Banking) masked() Banking {
	b.AccountNumber, b.IBAN = mask(b.AccountNumber), mask(b.IBAN)
	return b
}

// keep restores numbers that a client sent back in their masked form.
func (b *Banking) keep(old Banking) {
	if strings.HasPrefix(b.AccountNumber, hidden) {
		b.AccountNumber = old.AccountNumber
	}
	if strings.HasPrefix(b.IBAN, hidden) {
		b.IBAN = old.IBAN
	}
}

func (b *Banking) validate() error {
	for _, f := range []struct {
		v    *string
		name string
		max  int
	}{{&b.Holder, "account holder", 160}, {&b.BankName, "bank name", 160}, {&b.AccountNumber, "account number", 34}, {&b.IBAN, "IBAN", 42}, {&b.SWIFT, "SWIFT code", 11}, {&b.IFSC, "IFSC", 11}} {
		if err := text(f.v, f.name, f.max); err != nil {
			return err
		}
	}
	b.IBAN, b.SWIFT, b.IFSC = rules.NormalizeID(b.IBAN), rules.NormalizeID(b.SWIFT), rules.NormalizeID(b.IFSC)
	if b.IBAN != "" && !rules.ValidIBAN(b.IBAN) {
		return Invalid("the IBAN check digits do not match")
	}
	if b.IFSC != "" && (len(b.IFSC) != 11 || b.IFSC[4] != '0') {
		return Invalid("IFSC must be 11 characters with 0 in the fifth place")
	}
	return nil
}

// Party is a customer, a vendor or both.
type Party struct {
	ID              string  `json:"id"`
	Code            string  `json:"code"`
	Kind            string  `json:"kind"`
	Name            string  `json:"name"`
	Country         string  `json:"country"`
	Region          string  `json:"region"`
	PaymentTerms    int     `json:"paymentTerms"`
	WithholdingCode string  `json:"withholdingCode"`
	Status          string  `json:"status"`
	Contact         Contact `json:"contact"`
	Banking         Banking `json:"banking"`
}

var partyKinds = []string{"CUSTOMER", "VENDOR", "BOTH"}

type privateParty struct {
	Contact Contact `json:"contact"`
	Banking Banking `json:"banking"`
}

const partyColumns = "party_id,code,kind,name,country,region,payment_terms,withholding_code,status,sealed"

func (l *Ledger) parties(ctx context.Context, r reader, org Organization, where string, args ...any) ([]Party, error) {
	out := []Party{}
	err := l.query(ctx, r, "SELECT "+partyColumns+" FROM fin_parties WHERE organization_id=?"+where+" ORDER BY name,code", append([]any{org.ID}, args...), func(rows *sql.Rows) error {
		var p Party
		var region, withholding sql.NullString
		var sealed string
		if err := rows.Scan(&p.ID, &p.Code, &p.Kind, &p.Name, &p.Country, &region, &p.PaymentTerms, &withholding, &p.Status, &sealed); err != nil {
			return err
		}
		p.Region, p.WithholdingCode = region.String, withholding.String
		var private privateParty
		if err := l.unseal(sealed, &private, "fin_parties", org.ID, p.ID); err != nil {
			return err
		}
		p.Contact, p.Banking = private.Contact, private.Banking
		out = append(out, p)
		return nil
	})
	return out, err
}

func (l *Ledger) party(ctx context.Context, r reader, org Organization, id string) (Party, error) {
	list, err := l.parties(ctx, r, org, " AND party_id=?", strings.ToLower(id))
	if err != nil {
		return Party{}, err
	}
	if len(list) == 0 {
		return Party{}, ErrNotFound
	}
	return list[0], nil
}

// Parties lists customers and vendors with bank numbers masked.
func (l *Ledger) Parties(ctx context.Context, org Organization) ([]Party, error) {
	out, err := l.parties(ctx, l.Store, org, "")
	for i := range out {
		out[i].Banking = out[i].Banking.masked()
	}
	return out, err
}

// Party returns one party. Full bank numbers are only for administrators, and each look is logged.
func (l *Ledger) Party(ctx context.Context, org Organization, a Actor, id string, reveal bool) (Party, error) {
	p, err := l.party(ctx, l.Store, org, id)
	if err != nil {
		return p, err
	}
	if !reveal {
		p.Banking = p.Banking.masked()
		return p, nil
	}
	if !a.Admin() {
		return Party{}, ErrForbidden
	}
	return p, l.Record(ctx, org, a, "reveal-bank-details", "party", p.ID, nil)
}

// SaveParty creates a party (empty id) or changes one.
func (l *Ledger) SaveParty(ctx context.Context, org Organization, a Actor, id string, in Party) (Party, error) {
	in.Kind, in.Country = strings.ToUpper(strings.TrimSpace(in.Kind)), strings.ToUpper(strings.TrimSpace(in.Country))
	if in.Status == "" {
		in.Status = "ACTIVE"
	}
	if err := errors.Join(text(&in.Name, "name", 180), text(&in.Code, "code", 40)); err != nil {
		return in, Invalid(err.Error())
	}
	switch {
	case in.Name == "":
		return in, Invalid("the name is required")
	case !slices.Contains(partyKinds, in.Kind):
		return in, Invalid("choose customer, vendor or both")
	case len(in.Country) != 2 || strings.Trim(in.Country, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "":
		return in, Invalid("country must be a two letter code")
	case in.PaymentTerms < 0 || in.PaymentTerms > 365:
		return in, Invalid("payment terms must be 0 to 365 days")
	case in.Status != "ACTIVE" && in.Status != "ARCHIVED":
		return in, Invalid("status must be ACTIVE or ARCHIVED")
	}
	err := l.change(ctx, org, func(tx *sql.Tx) error {
		// Countries without a rule pack are accepted as foreign parties, without identifier checks.
		pack, known := rules.Lookup(in.Country, rules.Override{})
		if !known {
			pack = rules.Pack{Name: in.Country, TaxIDLabel: "Tax number"}
		}
		var old Party
		var err error
		if id != "" {
			if old, err = l.party(ctx, tx, org, id); err != nil {
				return err
			}
			in.ID = old.ID
			in.Banking.keep(old.Banking)
		} else {
			in.ID = newID()
		}
		if in.Region != "" && known && !pack.HasRegion(in.Region) {
			return Invalid("unknown state or emirate for " + pack.Name)
		}
		if in.Region == "" && pack.Regime == "GST" {
			return Invalid("choose the party's state")
		}
		if err := in.Contact.validate(pack); err != nil {
			return err
		}
		if err := in.Banking.validate(); err != nil {
			return err
		}
		if in.Code == "" {
			n, err := l.next(ctx, tx, org, "party")
			if err != nil {
				return err
			}
			in.Code = fmt.Sprintf("P-%04d", n)
		}
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_parties WHERE organization_id=? AND code=? AND party_id<>?", org.ID, in.Code, in.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("a party with this code already exists")
		}
		index := ""
		if in.Contact.TaxID != "" {
			index = l.Keys.Digest("tax-id", org.ID, in.Contact.TaxID)
			n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_parties WHERE organization_id=? AND tax_index=? AND party_id<>?", org.ID, index, in.ID)
			if err != nil {
				return err
			}
			if n > 0 {
				return Invalid("another party has this " + pack.TaxIDLabel)
			}
		}
		sealed, err := l.seal(privateParty{in.Contact, in.Banking}, "fin_parties", org.ID, in.ID)
		if err != nil {
			return err
		}
		logged := in
		logged.Banking = in.Banking.masked()
		if id == "" {
			err = l.exec(ctx, tx, "INSERT INTO fin_parties(party_id,organization_id,code,kind,name,country,region,payment_terms,withholding_code,tax_index,sealed,status) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
				in.ID, org.ID, in.Code, in.Kind, in.Name, in.Country, nullable(in.Region), in.PaymentTerms, nullable(in.WithholdingCode), nullable(index), sealed, in.Status)
			if err != nil {
				return err
			}
			return l.audit(ctx, tx, org, a, "create", "party", in.ID, nil, logged)
		}
		old.Banking = old.Banking.masked()
		if err := l.exec(ctx, tx, "UPDATE fin_parties SET code=?,kind=?,name=?,country=?,region=?,payment_terms=?,withholding_code=?,tax_index=?,sealed=?,status=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND party_id=?",
			in.Code, in.Kind, in.Name, in.Country, nullable(in.Region), in.PaymentTerms, nullable(in.WithholdingCode), nullable(index), sealed, in.Status, org.ID, in.ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "update", "party", in.ID, old, logged)
	})
	in.Banking = in.Banking.masked()
	return in, err
}

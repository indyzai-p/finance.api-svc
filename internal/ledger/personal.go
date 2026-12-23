package ledger

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// Personal finance belongs to one signed-in user, not to an organization: every query is bound to the
// user id, and payee and note are encrypted to that user's row.

var (
	personalKinds   = []string{"INCOME", "EXPENSE"}
	personalMethods = []string{"", "CASH", "BANK", "CARD", "UPI", "WALLET", "OTHER"}
)

// PersonalProfile is the currency a person tracks their money in.
type PersonalProfile struct {
	Currency  string `json:"currency"`
	Precision int    `json:"minorUnits"`
	HasData   bool   `json:"hasEntries"`
}

type personalDetail struct {
	Payee  string `json:"payee,omitempty"`
	Method string `json:"method,omitempty"`
	Note   string `json:"note,omitempty"`
}

// PersonalEntry is one income or expense. Amount is in minor units.
type PersonalEntry struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Date     string `json:"date"`
	Amount   int64  `json:"amount"`
	Category string `json:"category"`
	Payee    string `json:"payee"`
	Method   string `json:"method"`
	Note     string `json:"note"`
}

// PersonalProfile returns the user's currency, the default one until they choose.
func (l *Ledger) PersonalProfile(ctx context.Context, user string) (PersonalProfile, error) {
	p := PersonalProfile{Currency: l.DefaultCurrency}
	err := l.Store.QueryRowContext(ctx, l.Store.SQL("SELECT currency_code,minor_units FROM fin_personal_profiles WHERE user_id=?"), user).Scan(&p.Currency, &p.Precision)
	if errors.Is(err, sql.ErrNoRows) {
		p.Precision, err = l.minorUnits(ctx, l.Store, p.Currency)
	}
	if err != nil {
		return p, err
	}
	n, err := l.count(ctx, l.Store, "SELECT COUNT(*) FROM fin_personal_entries WHERE user_id=?", user)
	p.HasData = n > 0
	return p, err
}

// SetPersonalCurrency changes the currency while there are no entries: amounts are never converted.
func (l *Ledger) SetPersonalCurrency(ctx context.Context, user, currency string) (PersonalProfile, error) {
	currency, err := currencyCode(currency)
	if err != nil {
		return PersonalProfile{}, err
	}
	p, err := l.PersonalProfile(ctx, user)
	if err != nil || p.Currency == currency {
		return p, err
	}
	if p.HasData {
		return p, Invalid("the currency cannot change once you have entries")
	}
	p.Currency = currency
	if p.Precision, err = l.minorUnits(ctx, l.Store, currency); err != nil {
		return p, err
	}
	err = l.write(ctx, func(tx *sql.Tx) error {
		if err := l.exec(ctx, tx, "DELETE FROM fin_personal_profiles WHERE user_id=?", user); err != nil {
			return err
		}
		return l.exec(ctx, tx, "INSERT INTO fin_personal_profiles(user_id,currency_code,minor_units) VALUES(?,?,?)", user, p.Currency, p.Precision)
	})
	return p, err
}

// PersonalEntries lists the user's entries between two dates, newest first.
func (l *Ledger) PersonalEntries(ctx context.Context, user string, span Range) ([]PersonalEntry, error) {
	from, err1 := time.Parse(time.DateOnly, span.From)
	to, err2 := time.Parse(time.DateOnly, span.To)
	if err1 != nil || err2 != nil || to.Before(from) || to.Sub(from) > 3*366*24*time.Hour {
		return nil, Invalid("choose a period of at most three years")
	}
	if l.Keys == nil {
		return nil, errors.New("encryption keys are not configured")
	}
	out := []PersonalEntry{}
	err := l.query(ctx, l.Store, "SELECT entry_id,kind,entry_date,amount,category,sealed FROM fin_personal_entries WHERE user_id=? AND entry_date>=DATE(?) AND entry_date<=DATE(?) ORDER BY entry_date DESC,created_at DESC"+l.Store.Page(5000, 0),
		[]any{user, span.From, span.To}, func(rows *sql.Rows) error {
			var e PersonalEntry
			var date time.Time
			var sealed string
			if err := rows.Scan(&e.ID, &e.Kind, &date, &e.Amount, &e.Category, &sealed); err != nil {
				return err
			}
			var d personalDetail
			if err := l.unseal(sealed, &d, "fin_personal_entries", user, e.ID); err != nil {
				return err
			}
			e.Date, e.Payee, e.Method, e.Note = date.Format(time.DateOnly), d.Payee, d.Method, d.Note
			out = append(out, e)
			return nil
		})
	return out, err
}

// SavePersonalEntry records an entry (empty id) or changes one of the user's own.
func (l *Ledger) SavePersonalEntry(ctx context.Context, user, id string, in PersonalEntry) (PersonalEntry, error) {
	in.Kind, in.Method = strings.ToUpper(strings.TrimSpace(in.Kind)), strings.ToUpper(strings.TrimSpace(in.Method))
	var err error
	if in.Date, err = postingDate(in.Date); err != nil {
		return in, err
	}
	if err := errors.Join(text(&in.Category, "category", 60), text(&in.Payee, "payee", 120), text(&in.Note, "note", 500)); err != nil {
		return in, Invalid(err.Error())
	}
	switch {
	case !slices.Contains(personalKinds, in.Kind):
		return in, Invalid("choose income or expense")
	case !slices.Contains(personalMethods, in.Method):
		return in, Invalid("unknown payment method")
	case in.Category == "":
		return in, Invalid("choose a category")
	case in.Amount <= 0 || in.Amount > maxAmount:
		return in, Invalid("the amount must be above zero")
	case l.Keys == nil:
		return in, errors.New("encryption keys are not configured")
	}
	update := id != ""
	if update {
		if !ValidUUID(id) {
			return in, ErrNotFound
		}
		in.ID = strings.ToLower(id)
	} else {
		in.ID = newID()
	}
	sealed, err := l.seal(personalDetail{in.Payee, in.Method, in.Note}, "fin_personal_entries", user, in.ID)
	if err != nil {
		return in, err
	}
	// The first entry fixes the currency, so a later change of the default does not relabel amounts.
	profile, err := l.PersonalProfile(ctx, user)
	if err != nil {
		return in, err
	}
	err = l.write(ctx, func(tx *sql.Tx) error {
		if update {
			n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_personal_entries WHERE entry_id=? AND user_id=?", in.ID, user)
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrNotFound
			}
			return l.exec(ctx, tx, "UPDATE fin_personal_entries SET kind=?,entry_date=DATE(?),amount=?,category=?,sealed=?,updated_at=CURRENT_TIMESTAMP WHERE entry_id=? AND user_id=?",
				in.Kind, in.Date, in.Amount, in.Category, sealed, in.ID, user)
		}
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_personal_profiles WHERE user_id=?", user)
		if err != nil {
			return err
		}
		if n == 0 {
			if err := l.exec(ctx, tx, "INSERT INTO fin_personal_profiles(user_id,currency_code,minor_units) VALUES(?,?,?)", user, profile.Currency, profile.Precision); err != nil {
				return err
			}
		}
		return l.exec(ctx, tx, "INSERT INTO fin_personal_entries(entry_id,user_id,kind,entry_date,amount,category,sealed) VALUES(?,?,?,DATE(?),?,?,?)",
			in.ID, user, in.Kind, in.Date, in.Amount, in.Category, sealed)
	})
	return in, err
}

// DeletePersonalEntry removes one of the user's own entries.
func (l *Ledger) DeletePersonalEntry(ctx context.Context, user, id string) error {
	return l.write(ctx, func(tx *sql.Tx) error {
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_personal_entries WHERE entry_id=? AND user_id=?", strings.ToLower(id), user)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return l.exec(ctx, tx, "DELETE FROM fin_personal_entries WHERE entry_id=? AND user_id=?", strings.ToLower(id), user)
	})
}

// Subject is the kind of the invoice, bill, payment or party with this id, which decides who may see it.
func (l *Ledger) Subject(ctx context.Context, org Organization, id string) (string, error) {
	id = strings.ToLower(id)
	for _, table := range []string{"fin_documents WHERE document_id", "fin_payments WHERE payment_id", "fin_parties WHERE party_id"} {
		var kind string
		err := l.Store.QueryRowContext(ctx, l.Store.SQL("SELECT kind FROM "+table+"=? AND organization_id=?"), id, org.ID).Scan(&kind)
		if err == nil {
			return kind, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return "", ErrNotFound
}

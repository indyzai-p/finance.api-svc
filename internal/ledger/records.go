package ledger

// Records sent by the point of sale. Finance keeps them for reference and never edits them: what
// changes the books is the accounting event of the same activity, or an adjustment journal.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// RecordSaved is the event type that carries records. Its publisher is pos.api-svc
// internal/platform/accountingevents/records.go: change both together.
const RecordSaved = "record.saved"

// Record kinds.
const (
	RecordParty      = "PARTY"
	RecordMethod     = "METHOD"
	RecordSale       = "SALE"
	RecordRefund     = "REFUND"
	RecordPurchase   = "PURCHASE"
	RecordPayment    = "PAYMENT"
	RecordSettlement = "SETTLEMENT"
	RecordCash       = "CASH"
	RecordBank       = "BANK_ACCOUNT"
)

var recordKinds = []string{RecordParty, RecordMethod, RecordSale, RecordRefund, RecordPurchase, RecordPayment, RecordSettlement, RecordCash, RecordBank}

// EventRecord is one POS record. Amounts are in minor units.
type EventRecord struct {
	Kind        string        `json:"kind"`
	ID          string        `json:"id"`
	PartyID     string        `json:"partyId,omitempty"`
	Number      string        `json:"number,omitempty"`
	Date        string        `json:"date"`
	AmountMinor int64         `json:"amountMinor"`
	TaxMinor    int64         `json:"taxMinor,omitempty"`
	Status      string        `json:"status,omitempty"`
	Method      string        `json:"method,omitempty"`
	MethodKind  string        `json:"methodKind,omitempty"`
	Account     string        `json:"account,omitempty"`
	AccountType string        `json:"accountType,omitempty"`
	Reference   string        `json:"reference,omitempty"`
	Note        string        `json:"note,omitempty"`
	Lines       []RecordLine  `json:"lines,omitempty"`
	Party       *EventPartyIn `json:"party,omitempty"`
	// BankAccountID is the account a payment went into; BankAccountIDs are those a method pays into.
	BankAccountID        string       `json:"bankAccountId,omitempty"`
	BankAccountIDs       []string     `json:"bankAccountIds,omitempty"`
	DefaultBankAccountID string       `json:"defaultBankAccountId,omitempty"`
	Bank                 *EventBankIn `json:"bank,omitempty"`
}

// EventBankIn is one of the store's bank accounts.
type EventBankIn struct {
	AccountName   string `json:"accountName"`
	BankName      string `json:"bankName"`
	Holder        string `json:"holder,omitempty"`
	AccountNumber string `json:"accountNumber,omitempty"`
	IFSC          string `json:"ifsc,omitempty"`
	Branch        string `json:"branch,omitempty"`
	AccountType   string `json:"accountType,omitempty"`
	UPIID         string `json:"upiId,omitempty"`
	Active        bool   `json:"active"`
	// The point of sale's branches and counters that use the account; neither means all.
	BranchIDs  []string `json:"branchIds,omitempty"`
	CounterIDs []string `json:"counterIds,omitempty"`
}

// RecordLine is one item of a sale or purchase.
type RecordLine struct {
	Name           string `json:"name"`
	QuantityMilli  int64  `json:"quantityMilli"`
	UnitPriceMinor int64  `json:"unitPriceMinor"`
	TaxMinor       int64  `json:"taxMinor,omitempty"`
	TotalMinor     int64  `json:"totalMinor"`
}

// EventPartyIn is a customer or supplier.
type EventPartyIn struct {
	Name    string   `json:"name"`
	Roles   []string `json:"roles"`
	Phone   string   `json:"phone,omitempty"`
	Email   string   `json:"email,omitempty"`
	GSTIN   string   `json:"gstin,omitempty"`
	Address string   `json:"address,omitempty"`
	City    string   `json:"city,omitempty"`
	Postal  string   `json:"postalCode,omitempty"`
	Active  bool     `json:"active"`
}

func (e Event) validateRecords() error {
	if e.Version != EventVersion || len(e.Records) == 0 || len(e.Records) > 50 {
		return Invalid("invalid record event")
	}
	for _, r := range e.Records {
		if !slices.Contains(recordKinds, r.Kind) || !ValidUUID(r.ID) || (r.PartyID != "" && !ValidUUID(r.PartyID)) || len(r.Number) > 100 || len(r.Lines) > 500 || (r.Kind == RecordParty && r.Party == nil) || (r.Kind == RecordBank && r.Bank == nil) || len(r.BankAccountIDs) > 50 {
			return Invalid("invalid record")
		}
		if _, err := parseDate(r.Date, "date"); err != nil {
			return err
		}
	}
	return nil
}

// save keeps the latest copy of each record.
func (l *Ledger) saveRecords(ctx context.Context, org Organization, e Event) error {
	profile, err := l.profile(ctx, l.Store, org)
	if err != nil {
		return err
	}
	return l.change(ctx, org, func(tx *sql.Tx) error {
		// Input tax on purchases is entered by adjustment, so its accounts have to exist.
		if org.Currency == "INR" {
			for _, head := range []string{"cgst", "sgst", "igst"} {
				if _, err := l.account(ctx, tx, org, "input-"+head, "Input "+strings.ToUpper(head), "ASSET"); err != nil {
					return err
				}
			}
		}
		for _, r := range e.Records {
			r.ID, r.PartyID = strings.ToLower(r.ID), strings.ToLower(r.PartyID)
			if r.Kind == RecordParty {
				if err := l.saveSourceParty(ctx, tx, org, profile, r); err != nil {
					return err
				}
				continue
			}
			if r.Kind == RecordBank {
				if err := l.saveSourceBank(ctx, tx, org, r); err != nil {
					return err
				}
				// The number and holder are kept only encrypted.
				bank := *r.Bank
				bank.AccountNumber, bank.Holder = mask(bank.AccountNumber), ""
				r.Bank = &bank
			}
			if r.Kind == RecordMethod && r.Account != "" && len(r.Account) <= 50 && !ValidUUID(r.Account) {
				account, err := l.account(ctx, tx, org, r.Account, r.Method, "ASSET")
				if err != nil {
					return err
				}
				// A method with accounts of its own needs no stand-in to reconcile against.
				if len(r.BankAccountIDs) == 0 {
					if err := l.methodBank(ctx, tx, org, r, account); err != nil {
						return err
					}
				}
			}
			if r.Kind == RecordMethod {
				if err := l.linkMethod(ctx, tx, org, r); err != nil {
					return err
				}
			}
			detail, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if err := l.exec(ctx, tx, "DELETE FROM fin_pos_records WHERE organization_id=? AND kind=? AND record_id=?", org.ID, r.Kind, r.ID); err != nil {
				return err
			}
			if err := l.exec(ctx, tx, "INSERT INTO fin_pos_records(organization_id,kind,record_id,party_id,document_number,record_date,amount,detail) VALUES(?,?,?,?,?,DATE(?),?,?)",
				org.ID, r.Kind, r.ID, nullable(r.PartyID), nullable(r.Number), r.Date, r.AmountMinor, string(detail)); err != nil {
				return err
			}
		}
		return nil
	})
}

// saveSourceParty mirrors a POS customer or supplier. Its private details are stored encrypted.
func (l *Ledger) saveSourceParty(ctx context.Context, tx *sql.Tx, org Organization, profile Profile, r EventRecord) error {
	p := r.Party
	kind := "CUSTOMER"
	if slices.Contains(p.Roles, "SUPPLIER") {
		kind = "VENDOR"
		if slices.Contains(p.Roles, "CUSTOMER") {
			kind = "BOTH"
		}
	}
	name := clip(p.Name, 180)
	if name == "" {
		name = "Unnamed"
	}
	gstin := clip(strings.ToUpper(strings.ReplaceAll(p.GSTIN, " ", "")), 30)
	// A GSTIN starts with the state code; without one the party is taken to be in the company's state.
	region := profile.Region
	if profile.Country == "IN" && len(gstin) == 15 {
		region = gstin[:2]
	}
	status := "ARCHIVED"
	if p.Active {
		status = "ACTIVE"
	}
	contact := Contact{TaxID: gstin, Phone: clip(p.Phone, 40), Email: clip(p.Email, 160), Address: clip(p.Address, 400), City: clip(p.City, 80), PostalCode: clip(p.Postal, 20)}
	sealed, err := l.seal(privateParty{Contact: contact}, "fin_parties", org.ID, r.ID)
	if err != nil {
		return err
	}
	index := ""
	if gstin != "" {
		index = l.Keys.Digest("tax-id", org.ID, gstin)
	}
	n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_parties WHERE organization_id=? AND party_id=?", org.ID, r.ID)
	if err != nil {
		return err
	}
	if n > 0 {
		return l.exec(ctx, tx, "UPDATE fin_parties SET kind=?,name=?,region=?,tax_index=?,sealed=?,status=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND party_id=?",
			kind, name, nullable(region), nullable(index), sealed, status, org.ID, r.ID)
	}
	code := "POS-" + strings.ReplaceAll(r.ID, "-", "")[20:]
	return l.exec(ctx, tx, "INSERT INTO fin_parties(party_id,organization_id,code,kind,name,country,region,payment_terms,tax_index,sealed,status) VALUES(?,?,?,?,?,?,?,0,?,?,?)",
		r.ID, org.ID, code, kind, name, profile.Country, nullable(region), nullable(index), sealed, status)
}

// clip shortens text to a column's size without splitting a character.
func clip(s string, max int) string {
	if r := []rune(strings.TrimSpace(s)); len(r) > max {
		return string(r[:max])
	}
	return strings.TrimSpace(s)
}

// SourceRecord is a POS record as listed.
type SourceRecord struct {
	EventRecord
	PartyName string `json:"partyName"`
}

// Records lists the records of the given kinds, newest first.
func (l *Ledger) Records(ctx context.Context, org Organization, kinds []string, limit, offset int) ([]SourceRecord, int, error) {
	out := []SourceRecord{}
	if len(kinds) == 0 {
		return out, 0, nil
	}
	args := []any{org.ID}
	for _, k := range kinds {
		if !slices.Contains(recordKinds, k) {
			return nil, 0, Invalid("unknown record kind")
		}
		args = append(args, k)
	}
	where := " WHERE r.organization_id=? AND r.kind IN (?" + strings.Repeat(",?", len(kinds)-1) + ")"
	total, err := l.count(ctx, l.Store, "SELECT COUNT(*) FROM fin_pos_records r"+where, args...)
	if err != nil {
		return nil, 0, err
	}
	err = l.query(ctx, l.Store, "SELECT r.detail,p.name FROM fin_pos_records r LEFT JOIN fin_parties p ON p.organization_id=r.organization_id AND p.party_id=r.party_id"+where+" ORDER BY r.record_date DESC,r.created_at DESC,r.record_id"+l.Store.Page(limit, offset), args, func(rows *sql.Rows) error {
		var detail string
		var name sql.NullString
		if err := rows.Scan(&detail, &name); err != nil {
			return err
		}
		var v SourceRecord
		if err := json.Unmarshal([]byte(detail), &v.EventRecord); err != nil {
			return err
		}
		v.PartyName = name.String
		out = append(out, v)
		return nil
	})
	return out, int(total), err
}

// saveSourceBank mirrors a point of sale bank account, under the same id and with its own ledger account.
func (l *Ledger) saveSourceBank(ctx context.Context, tx *sql.Tx, org Organization, r EventRecord) error {
	b := r.Bank
	name := clip(b.BankName, 160)
	status := "ARCHIVED"
	if b.Active {
		status = "ACTIVE"
	}
	number := ""
	if b.AccountNumber != "" {
		number = l.Keys.Seal([]byte(b.AccountNumber), "fin_bank_accounts", org.ID, r.ID)
	}
	sealed, err := l.seal(Banking{Holder: clip(b.Holder, 160), IFSC: clip(b.IFSC, 20)}, "fin_bank_ledgers", org.ID, r.ID)
	if err != nil {
		return err
	}
	n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_bank_accounts WHERE organization_id=? AND bank_account_id=?", org.ID, r.ID)
	if err != nil {
		return err
	}
	if n > 0 {
		if err := l.exec(ctx, tx, "UPDATE fin_bank_accounts SET bank_name=?,masked_account=?,encrypted_reference=?,status=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND bank_account_id=?",
			name, mask(b.AccountNumber), nullable(number), status, org.ID, r.ID); err != nil {
			return err
		}
		return l.exec(ctx, tx, "UPDATE fin_bank_ledgers SET sealed=? WHERE organization_id=? AND bank_account_id=?", sealed, org.ID, r.ID)
	}
	next, err := l.next(ctx, tx, org, "bank")
	if err != nil {
		return err
	}
	account, err := l.account(ctx, tx, org, fmt.Sprintf("bank-%d", next), string([]rune(name+" "+mask(b.AccountNumber))), "ASSET")
	if err != nil {
		return err
	}
	if err := l.exec(ctx, tx, "INSERT INTO fin_bank_accounts(bank_account_id,organization_id,currency_code,bank_name,masked_account,encrypted_reference,status) VALUES(?,?,?,?,?,?,?)",
		r.ID, org.ID, org.Currency, name, mask(b.AccountNumber), nullable(number), status); err != nil {
		return err
	}
	return l.exec(ctx, tx, "INSERT INTO fin_bank_ledgers(bank_account_id,organization_id,account_id,sealed) VALUES(?,?,?,?)", r.ID, org.ID, account, sealed)
}

// linkMethod replaces the bank accounts a payment method pays into.
func (l *Ledger) linkMethod(ctx context.Context, tx *sql.Tx, org Organization, r EventRecord) error {
	if err := l.exec(ctx, tx, "DELETE FROM fin_payment_account_links WHERE organization_id=? AND payment_method_id=?", org.ID, r.ID); err != nil {
		return err
	}
	for _, id := range r.BankAccountIDs {
		id = strings.ToLower(id)
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_bank_accounts WHERE organization_id=? AND bank_account_id=?", org.ID, id)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_payment_account_links(payment_account_link_id,organization_id,bank_account_id,payment_method_id,is_default) VALUES(?,?,?,?,?)",
			newID(), org.ID, id, r.ID, strings.EqualFold(id, r.DefaultBankAccountID)); err != nil {
			return err
		}
	}
	return nil
}

// methodBank lets bank statements be reconciled against what a card or UPI method collects. it is only
// used while the method has no bank account of its own.
func (l *Ledger) methodBank(ctx context.Context, tx *sql.Tx, org Organization, r EventRecord, account string) error {
	if r.MethodKind != "CARD" {
		return nil
	}
	n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_bank_ledgers WHERE organization_id=? AND account_id=?", org.ID, account)
	if err != nil || n > 0 {
		return err
	}
	id := newID()
	sealed, err := l.seal(Banking{}, "fin_bank_ledgers", org.ID, id)
	if err != nil {
		return err
	}
	if err := l.exec(ctx, tx, "INSERT INTO fin_bank_accounts(bank_account_id,organization_id,currency_code,bank_name,masked_account,encrypted_reference,status) VALUES(?,?,?,?,?,?,'ACTIVE')",
		id, org.ID, org.Currency, clip(r.Method, 160), "", nil); err != nil {
		return err
	}
	return l.exec(ctx, tx, "INSERT INTO fin_bank_ledgers(bank_account_id,organization_id,account_id,sealed) VALUES(?,?,?,?)", id, org.ID, account, sealed)
}

// POSLinked reports whether a point of sale has sent this organization anything. From then on its
// trading records come from there.
func (l *Ledger) POSLinked(ctx context.Context, org Organization) (bool, error) {
	n, err := l.count(ctx, l.Store, "SELECT (SELECT COUNT(*) FROM fin_pos_records WHERE organization_id=?)+(SELECT COUNT(*) FROM fin_processed_events WHERE organization_id=?) FROM fin_organizations WHERE organization_id=?", org.ID, org.ID, org.ID)
	return n > 0, err
}

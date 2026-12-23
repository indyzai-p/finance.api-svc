package ledger

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

// Event types published by POS, and the mapping names an inventory movement resolves to.
const (
	RetailSettled    = "retail.settled"
	PurchaseReceived = "purchase.received"
	InventoryMoved   = "inventory.moved"
	InventoryGain    = "inventory.gain"
	InventoryLoss    = "inventory.loss"
)

// EventVersion is the accounting event contract this service reads. Its publisher is
// pos.api-svc internal/platform/accountingevents: change both together. Version 2 events, which carry
// no GST detail, are still accepted.
const EventVersion = 3

// Event is a self-contained accounting event: everything needed to post it travels with it.
type Event struct {
	ID         string `json:"eventId"`
	Type       string `json:"type"`
	Version    int    `json:"version"`
	TenantID   string `json:"tenantId"`
	TenantName string `json:"tenantName,omitempty"`
	Currency   string `json:"currency"`
	// MinorUnits is the number of decimal places the amounts are expressed in.
	MinorUnits  int    `json:"minorUnits"`
	DocumentID  string `json:"documentId"`
	PostingDate string `json:"postingDate"`
	Memo        string `json:"memo"`
	// Lines are the journal of a retail settlement, by account code.
	Lines []EventLine `json:"lines,omitempty"`
	// Mapping and AmountMinor value a purchase receipt or stock movement; the accounts come from the
	// organization's mapping. A null amount means the source could not value it.
	Mapping     string `json:"mapping,omitempty"`
	AmountMinor *int64 `json:"amountMinor,omitempty"`
	// GST describes a retail sale or refund for the GST returns; only for rupee ledgers, since version 3.
	GST *EventGST `json:"gst,omitempty"`
	// Records are set on record.saved, which posts no journal.
	Records []EventRecord `json:"records,omitempty"`
}

// EventLine is a line of a retail journal. AccountType is used if the account has to be created.
type EventLine struct {
	Account     string `json:"account"`
	AccountType string `json:"accountType"`
	Debit       int64  `json:"debit"`
	Credit      int64  `json:"credit"`
}

// Validate reports whether the event can ever be posted.
func (e Event) Validate() error {
	if e.Version < 2 || e.Version > EventVersion || !ValidUUID(e.ID) || !ValidUUID(e.DocumentID) || e.TenantID == "" || len(e.TenantID) > 80 || len(e.Currency) != 3 {
		return Invalid("invalid accounting event")
	}
	if _, err := parseDate(e.PostingDate, "postingDate"); err != nil {
		return err
	}
	switch e.Type {
	case RetailSettled:
		for _, l := range e.Lines {
			if l.Account == "" || len(l.Account) > 50 || !slices.Contains(AccountTypes, l.AccountType) {
				return Invalid("invalid accounting event line")
			}
			if ValidUUID(l.Account) {
				return Invalid("accounting event lines name accounts by code, not id: " + l.Account)
			}
		}
		if e.GST != nil {
			return e.validateGST()
		}
	case PurchaseReceived, InventoryMoved:
		if e.AmountMinor != nil && *e.AmountMinor != 0 && !slices.Contains(MappingEvents, e.Mapping) {
			return Invalid("unknown account mapping")
		}
	case RecordSaved:
		return e.validateRecords()
	default:
		return Invalid("unsupported event type")
	}
	return nil
}

// Apply posts an event once and reports what happened: posted, duplicate, unvalued or zero_value.
func (l *Ledger) Apply(ctx context.Context, e Event) (string, error) {
	if err := e.Validate(); err != nil {
		return "", err
	}
	org, err := l.Organization(ctx, e.TenantID, e.TenantName, e.Currency)
	if err != nil {
		return "", err
	}
	if org.Currency != e.Currency {
		// A ledger opened in the finance UI before the first event takes the source's currency.
		if org, err = l.SetCurrency(ctx, e.TenantID, e.Currency); err != nil {
			return "", err
		}
	}
	// Posting amounts counted in other decimal places would misstate them.
	if e.MinorUnits != org.Precision {
		return "", Invalid("the event's decimal places do not match the ledger currency")
	}
	if e.Type == RecordSaved {
		// Keeping a record again changes nothing, so no processed-event mark is needed.
		return "recorded", l.saveRecords(ctx, org, e)
	}
	done := func(r reader) (bool, error) {
		n, err := l.count(ctx, r, "SELECT COUNT(*) FROM fin_processed_events WHERE organization_id=? AND source_event_id=?", org.ID, strings.ToLower(e.ID))
		return n > 0, err
	}
	outcome := ""
	err = l.write(ctx, func(tx *sql.Tx) error {
		if seen, err := done(tx); err != nil || seen {
			outcome = "duplicate"
			return err
		}
		journal, result, err := l.journalFor(ctx, tx, org, e)
		if err != nil {
			return err
		}
		outcome = result
		if result == "posted" {
			if err := l.postTx(ctx, tx, org, journal, e.DocumentID); err != nil {
				return err
			}
		}
		return l.exec(ctx, tx, "INSERT INTO fin_processed_events(organization_id,source_event_id,outcome) VALUES(?,?,?)", org.ID, strings.ToLower(e.ID), outcome)
	})
	if err != nil {
		// Another consumer may have processed the same delivery first.
		if seen, lookup := done(l.Store); lookup == nil && seen {
			return "duplicate", nil
		}
		return "", err
	}
	return outcome, nil
}

func (l *Ledger) journalFor(ctx context.Context, tx *sql.Tx, org Organization, e Event) (Journal, string, error) {
	j := Journal{EventID: e.ID, Description: e.Memo, Date: e.PostingDate}
	if e.Type == RetailSettled {
		if e.GST != nil {
			fresh, err := l.recordPOSSale(ctx, tx, org, &e)
			if err != nil || !fresh {
				return j, "duplicate", err
			}
		}
		if len(e.Lines) == 0 {
			return j, "zero_value", nil
		}
		for _, line := range e.Lines {
			n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_accounts WHERE organization_id=? AND account_code=?", org.ID, line.Account)
			if err != nil {
				return j, "", err
			}
			// A journal whose account is missing can never be posted.
			if n == 0 {
				if err := l.insertAccount(ctx, tx, org.ID, stableID(org.ID, "account/"+line.Account), line.Account, line.Account, line.AccountType); err != nil {
					return j, "", err
				}
			}
			j.Lines = append(j.Lines, Line{AccountID: line.Account, Debit: line.Debit, Credit: line.Credit})
		}
		return j, "posted", nil
	}
	if e.AmountMinor == nil {
		return j, "unvalued", nil
	}
	amount := *e.AmountMinor
	if amount == 0 {
		return j, "zero_value", nil
	}
	if amount < 0 {
		amount = -amount
	}
	var debit, credit sql.NullString
	err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT debit_account_id,credit_account_id FROM fin_account_mappings WHERE organization_id=? AND event_type=? AND business_type_id IS NULL"), org.ID, e.Mapping).Scan(&debit, &credit)
	if err != nil && err != sql.ErrNoRows {
		return j, "", err
	}
	if !debit.Valid || !credit.Valid || debit.String == credit.String {
		return j, "", Invalid("a ledger account mapping is required for " + e.Mapping)
	}
	j.Lines = []Line{{AccountID: debit.String, Debit: amount}, {AccountID: credit.String, Credit: amount}}
	return j, "posted", nil
}

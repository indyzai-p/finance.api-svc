package ledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Line is one side of a journal, in minor units of the ledger currency. AccountID is an account id or code.
type Line struct {
	AccountID string `json:"accountId"`
	Debit     int64  `json:"debit"`
	Credit    int64  `json:"credit"`
}

// Journal is a request to post. EventID makes the posting idempotent.
type Journal struct {
	EventID     string `json:"eventId"`
	Description string `json:"description"`
	Lines       []Line `json:"lines"`
	// Date is the posting date (YYYY-MM-DD); empty means today.
	Date string `json:"date,omitempty"`
}

const maxAmount = 1e15

// Validate checks a journal without looking at the database.
func (j Journal) Validate() error {
	if strings.TrimSpace(j.EventID) == "" || len(j.EventID) > 80 || strings.TrimSpace(j.Description) == "" || len(j.Description) > 250 || len(j.Lines) < 2 || len(j.Lines) > 500 {
		return Invalid("invalid journal header or line count")
	}
	if j.Date != "" {
		if _, err := parseDate(j.Date, "date"); err != nil {
			return err
		}
	}
	var debit, credit int64
	for _, l := range j.Lines {
		if strings.TrimSpace(l.AccountID) == "" || len(l.AccountID) > 80 || l.Debit < 0 || l.Credit < 0 || l.Debit > maxAmount || l.Credit > maxAmount || (l.Debit == 0) == (l.Credit == 0) {
			return Invalid("each line requires an account and one positive amount in minor units")
		}
		debit += l.Debit
		credit += l.Credit
	}
	if debit != credit {
		return Invalid("journal is unbalanced")
	}
	return nil
}

func identify(org string, j Journal) (event, id, hash string) {
	raw, _ := json.Marshal(j) // Journal contains only strings and integers.
	event = j.EventID
	if !ValidUUID(event) {
		event = stableID(org+"/event", event)
	}
	return event, stableID(org+"/journal", strings.ToLower(event)), fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (l *Ledger) posted(ctx context.Context, r reader, org, id, hash string) (bool, error) {
	var previous sql.NullString
	err := r.QueryRowContext(ctx, l.Store.SQL("SELECT request_hash FROM fin_journals WHERE organization_id=? AND journal_id=?"), org, id).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if previous.String != hash {
		return false, Invalid("eventId already used for different journal")
	}
	return true, nil
}

// Post writes a journal and returns its id. Posting the same journal again changes nothing.
func (l *Ledger) Post(ctx context.Context, org Organization, j Journal) (string, error) {
	if err := j.Validate(); err != nil {
		return "", err
	}
	_, id, hash := identify(org.ID, j)
	err := l.write(ctx, func(tx *sql.Tx) error { return l.postTx(ctx, tx, org, j, "") })
	if err != nil {
		// A concurrent request may have committed the same journal.
		if replay, lookup := l.posted(ctx, l.Store, org.ID, id, hash); lookup == nil && replay {
			return id, nil
		}
		return "", err
	}
	return id, nil
}

// postTx writes a journal inside the caller's transaction.
func (l *Ledger) postTx(ctx context.Context, tx *sql.Tx, org Organization, j Journal, document string) error {
	if err := j.Validate(); err != nil {
		return err
	}
	event, id, hash := identify(org.ID, j)
	if exists, err := l.posted(ctx, tx, org.ID, id, hash); err != nil || exists {
		return err
	}
	date := j.Date
	if date == "" {
		date = time.Now().UTC().Format(time.DateOnly)
	}
	period, err := l.openPeriod(ctx, tx, org.ID, date)
	if err != nil {
		return err
	}
	if err := l.exec(ctx, tx, "INSERT INTO fin_journals(journal_id,organization_id,period_id,source_event_id,currency_code,status,memo,request_hash,posting_date,source_document_id) VALUES(?,?,?,?,?,'POSTED',?,?,DATE(?),?)",
		id, org.ID, period, event, org.Currency, j.Description, hash, date, nullable(strings.ToLower(document))); err != nil {
		return err
	}
	for index, line := range j.Lines {
		account, err := l.findAccount(ctx, tx, org.ID, line.AccountID)
		if err != nil {
			return err
		}
		debit, credit := decimal(line.Debit, org.Precision), decimal(line.Credit, org.Precision)
		if err := l.exec(ctx, tx, "INSERT INTO fin_journal_lines(journal_line_id,organization_id,journal_id,line_no,account_id,currency_code,debit,credit,base_debit,base_credit) VALUES(?,?,?,?,?,?,CAST(? AS DECIMAL(19,4)),CAST(? AS DECIMAL(19,4)),CAST(? AS DECIMAL(19,4)),CAST(? AS DECIMAL(19,4)))",
			newID(), org.ID, id, index+1, account, org.Currency, debit, credit, debit, credit); err != nil {
			return err
		}
	}
	return nil
}

package ledger

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Period statuses.
const (
	Open   = "OPEN"
	Closed = "CLOSED"
)

// Period is a fiscal period. Journals can be posted only on dates covered by exactly one open period.
type Period struct {
	ID     string `json:"id"`
	Code   string `json:"code"`
	From   string `json:"from"`
	To     string `json:"to"`
	Status string `json:"status"`
}

func (p *Period) validate() (err error) {
	p.Code, p.Status = strings.TrimSpace(p.Code), strings.ToUpper(strings.TrimSpace(p.Status))
	if p.Code == "" || len(p.Code) > 30 {
		return Invalid("period code must be 1 to 30 characters")
	}
	if p.Status != Open && p.Status != Closed {
		return Invalid("period status must be OPEN or CLOSED")
	}
	if p.From, err = parseDate(p.From, "from"); err != nil {
		return err
	}
	if p.To, err = parseDate(p.To, "to"); err != nil {
		return err
	}
	if p.To < p.From {
		return Invalid("the period ends before it starts")
	}
	return nil
}

// Periods lists the fiscal periods, newest first.
func (l *Ledger) Periods(ctx context.Context, org Organization) ([]Period, error) {
	out := []Period{}
	err := l.query(ctx, l.Store, "SELECT fiscal_period_id,period_code,date_from,date_to,status FROM fin_fiscal_periods WHERE organization_id=? ORDER BY date_from DESC,period_code", []any{org.ID}, func(rows *sql.Rows) error {
		var p Period
		var from, to time.Time
		err := rows.Scan(&p.ID, &p.Code, &from, &to, &p.Status)
		p.From, p.To = from.Format(time.DateOnly), to.Format(time.DateOnly)
		out = append(out, p)
		return err
	})
	return out, err
}

// SavePeriod creates a period (empty id) or changes one. Open periods may not overlap.
func (l *Ledger) SavePeriod(ctx context.Context, org Organization, id string, p Period) (Period, error) {
	if err := p.validate(); err != nil {
		return p, err
	}
	p.ID = id
	if id == "" {
		p.ID = newID()
	}
	err := l.write(ctx, func(tx *sql.Tx) error {
		// Serializes period changes of one organization, so two requests cannot open overlapping periods.
		var locked string
		if err := tx.QueryRowContext(ctx, l.Store.SQL("SELECT organization_id FROM fin_organizations WHERE organization_id=? FOR UPDATE"), org.ID).Scan(&locked); err != nil {
			return err
		}
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM fin_fiscal_periods WHERE organization_id=? AND period_code=? AND fiscal_period_id<>?", org.ID, p.Code, p.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("a period with this code already exists")
		}
		if p.Status == Open {
			n, err = l.count(ctx, tx, "SELECT COUNT(*) FROM fin_fiscal_periods WHERE organization_id=? AND status='OPEN' AND fiscal_period_id<>? AND date_from<=DATE(?) AND date_to>=DATE(?)", org.ID, p.ID, p.To, p.From)
			if err != nil {
				return err
			}
			if n > 0 {
				return Invalid("another open period covers some of these dates")
			}
		}
		if id == "" {
			return l.exec(ctx, tx, "INSERT INTO fin_fiscal_periods(fiscal_period_id,organization_id,period_code,date_from,date_to,status) VALUES(?,?,?,DATE(?),DATE(?),?)", p.ID, org.ID, p.Code, p.From, p.To, p.Status)
		}
		var found string
		err = tx.QueryRowContext(ctx, l.Store.SQL("SELECT fiscal_period_id FROM fin_fiscal_periods WHERE organization_id=? AND fiscal_period_id=? FOR UPDATE"), org.ID, id).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Posted journals must stay inside their period.
		n, err = l.count(ctx, tx, "SELECT COUNT(*) FROM fin_journals WHERE organization_id=? AND period_id=? AND (posting_date<DATE(?) OR posting_date>DATE(?))", org.ID, id, p.From, p.To)
		if err != nil {
			return err
		}
		if n > 0 {
			return Invalid("journals are posted outside these dates")
		}
		return l.exec(ctx, tx, "UPDATE fin_fiscal_periods SET period_code=?,date_from=DATE(?),date_to=DATE(?),status=?,updated_at=CURRENT_TIMESTAMP WHERE organization_id=? AND fiscal_period_id=?", p.Code, p.From, p.To, p.Status, org.ID, id)
	})
	return p, err
}

// openPeriod returns the one open period that covers date, locked against being closed.
func (l *Ledger) openPeriod(ctx context.Context, tx *sql.Tx, org, date string) (string, error) {
	var ids []string
	err := l.query(ctx, tx, "SELECT fiscal_period_id FROM fin_fiscal_periods WHERE organization_id=? AND status='OPEN' AND date_from<=DATE(?) AND date_to>=DATE(?) FOR UPDATE", []any{org, date, date}, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	})
	if err != nil {
		return "", err
	}
	if len(ids) != 1 {
		return "", Invalid("exactly one open fiscal period is required for " + date)
	}
	return ids[0], nil
}

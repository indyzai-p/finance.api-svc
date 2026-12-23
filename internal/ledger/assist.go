package ledger

// Help with GST work: what is due right now, tax taken from earlier entries, the auto-prepare
// switch and filing through a GST Suvidha Provider.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// india is the zone GST months and due dates are counted in.
var india = time.FixedZone("IST", 5*3600+1800)

// MonthDue is the position of one return month.
type MonthDue struct {
	Month       string `json:"month"`
	Cash        Money  `json:"cash"`
	GSTR1Due    string `json:"gstr1Due"`
	GSTR3BDue   string `json:"gstr3bDue"`
	GSTR1Filed  bool   `json:"gstr1Filed"`
	GSTR3BFiled bool   `json:"gstr3bFiled"`
	Paid        bool   `json:"paid"`
}

// Due is the GST owed as the books stand now.
type Due struct {
	AsOf string `json:"asOf"`
	// Total is everything unpaid today; Accrued is the part added by the running month.
	Total       Money    `json:"total"`
	Accrued     Money    `json:"accrued"`
	Tax         Heads    `json:"tax"`
	Credit      Heads    `json:"credit"`
	Current     string   `json:"currentMonth"`
	Last        MonthDue `json:"last"`
	AutoPrepare bool     `json:"autoPrepare"`
	CanFile     bool     `json:"canFile"`
}

func (l *Ledger) indianProfile(ctx context.Context, org Organization) (Profile, error) {
	p, err := l.profile(ctx, l.Store, org)
	if err != nil {
		return p, err
	}
	if p.Country != "IN" || !p.Configured || p.TaxScheme != "REGISTERED" {
		return p, Invalid("GST returns are for a company set up in India as GST registered")
	}
	return p, nil
}

// GSTDue works out what is owed today.
func (l *Ledger) GSTDue(ctx context.Context, org Organization, now time.Time) (Due, error) {
	var out Due
	profile, err := l.indianProfile(ctx, org)
	if err != nil {
		return out, err
	}
	now = now.In(india)
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, india)
	current, last := first.Format("2006-01"), first.AddDate(0, -1, 0).Format("2006-01")
	all, _, err := l.setOff(ctx, l.Store, org, current)
	if err != nil {
		return out, err
	}
	before, _, err := l.setOff(ctx, l.Store, org, last)
	if err != nil {
		return out, err
	}
	out = Due{AsOf: now.Format(time.RFC3339), Total: all.CashTotal, Accrued: max(0, all.CashTotal-before.CashTotal), Tax: all.Liability, Credit: all.Credit,
		Current: current, AutoPrepare: profile.AutoPrepareGST, CanFile: l.GSP != nil,
		Last: MonthDue{Month: last, Cash: before.CashTotal, Paid: before.Paid,
			GSTR1Due: first.AddDate(0, 0, 10).Format(time.DateOnly), GSTR3BDue: first.AddDate(0, 0, 19).Format(time.DateOnly)}}
	filings, err := l.Filings(ctx, org)
	if err != nil {
		return out, err
	}
	for _, f := range filings {
		if f.Month == last {
			out.Last.GSTR1Filed = out.Last.GSTR1Filed || f.Type == GSTR1
			out.Last.GSTR3BFiled = out.Last.GSTR3BFiled || f.Type == GSTR3B
		}
	}
	return out, nil
}

// SetAutoPrepare turns on the reminder that last month's returns are ready.
func (l *Ledger) SetAutoPrepare(ctx context.Context, org Organization, a Actor, on bool) error {
	if !a.Admin() {
		return ErrForbidden
	}
	if _, err := l.indianProfile(ctx, org); err != nil {
		return err
	}
	return l.change(ctx, org, func(tx *sql.Tx) error {
		p, err := l.profile(ctx, tx, org)
		if err != nil {
			return err
		}
		sealed, err := l.seal(privateProfile{p.Contact, on}, "fin_org_profiles", org.ID, org.ID)
		if err != nil {
			return err
		}
		if err := l.exec(ctx, tx, "UPDATE fin_org_profiles SET sealed=? WHERE organization_id=?", sealed, org.ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "save", "gst-auto-prepare", org.ID, p.AutoPrepareGST, on)
	})
}

// Suggestion is how an item was last entered.
type Suggestion struct {
	PartyID     string `json:"partyId"`
	Description string `json:"description"`
	ItemCode    string `json:"itemCode"`
	TaxCode     string `json:"taxCode"`
	UnitPrice   int64  `json:"unitPrice"`
	AccountID   string `json:"accountId"`
}

// Suggestions lists, newest first, the latest use of each item per party on approved invoices or bills.
func (l *Ledger) Suggestions(ctx context.Context, org Organization, kind string) ([]Suggestion, error) {
	kind = strings.ToUpper(kind)
	switch kind {
	case CreditNote:
		kind = Invoice
	case DebitNote:
		kind = Bill
	}
	out, seen := []Suggestion{}, map[string]bool{}
	err := l.query(ctx, l.Store, "SELECT d.party_id,l.description,l.item_code,l.tax_code,l.unit_price,l.account_id FROM fin_document_lines l JOIN fin_documents d ON d.document_id=l.document_id WHERE l.organization_id=? AND d.kind=? AND d.status NOT IN ('DRAFT','VOID') ORDER BY d.issue_date DESC,d.number DESC,l.line_no"+l.Store.Page(1000, 0),
		[]any{org.ID, kind}, func(rows *sql.Rows) error {
			var s Suggestion
			var item sql.NullString
			if err := rows.Scan(&s.PartyID, &s.Description, &item, &s.TaxCode, &s.UnitPrice, &s.AccountID); err != nil {
				return err
			}
			s.ItemCode = item.String
			if key := s.PartyID + "\x00" + strings.ToLower(s.Description); !seen[key] {
				seen[key] = true
				out = append(out, s)
			}
			return nil
		})
	return out, err
}

// GSP sends returns to a GST Suvidha Provider. The request is a POST of {type, gstin, period, return}
// and the answer must be {"arn": "..."}; a provider with another protocol needs an adapter in between.
type GSP struct {
	url, token string
	client     *http.Client
	// One filing at a time, so a second click cannot send a return twice.
	mu sync.Mutex
}

// NewGSP returns nil when no provider is set. Tax data only travels over TLS, or to this machine.
func NewGSP(address, token string) (*GSP, error) {
	if address == "" {
		return nil, nil
	}
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, errors.New("FINANCE_GSP_URL must be an https address")
	}
	// Redirects are not followed: the return goes only to the configured address.
	return &GSP{url: address, token: token, client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (g *GSP) send(ctx context.Context, body any) (string, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	res, err := g.client.Do(req)
	if err != nil {
		return "", Invalid("the filing provider did not answer; check the GST portal before trying again")
	}
	defer res.Body.Close()
	var answer struct {
		ARN string `json:"arn"`
	}
	if res.StatusCode/100 != 2 || json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&answer) != nil || answer.ARN == "" {
		return "", Invalid("the filing provider did not accept the return (status " + res.Status + ")")
	}
	return answer.ARN, nil
}

// FileReturn sends a finished month's return through the provider and records the acknowledgement.
func (l *Ledger) FileReturn(ctx context.Context, org Organization, a Actor, in Filing) (Filing, error) {
	if !a.Admin() {
		return in, ErrForbidden
	}
	if l.GSP == nil {
		return in, Invalid("no filing provider is set up")
	}
	in.Type = strings.ToUpper(in.Type)
	if in.Type != GSTR1 && in.Type != GSTR3B {
		return in, Invalid("choose GSTR-1 or GSTR-3B")
	}
	_, to, err := monthSpan(in.Month)
	if err != nil {
		return in, err
	}
	if to >= time.Now().In(india).Format(time.DateOnly) {
		return in, Invalid("a return is filed after its month ends")
	}
	l.GSP.mu.Lock()
	defer l.GSP.mu.Unlock()
	filings, err := l.Filings(ctx, org)
	if err != nil {
		return in, err
	}
	for _, f := range filings {
		if f.Month == in.Month && f.Type == in.Type {
			return in, Invalid("this return is already recorded as filed")
		}
	}
	returns, err := l.GST(ctx, org, in.Month)
	if err != nil {
		return in, err
	}
	for _, i := range returns.Issues {
		if i.Severity == "error" {
			return in, Invalid("fix the errors on this month before filing: " + i.Message)
		}
	}
	gstin, period, data := returns.GSTR1.GSTIN, returns.GSTR1.Period, any(returns.GSTR1)
	if in.Type == GSTR3B {
		data = returns.GSTR3B
	}
	arn, err := l.GSP.send(ctx, map[string]any{"type": in.Type, "gstin": gstin, "period": period, "return": data})
	if err != nil {
		return in, err
	}
	in.ARN = arn
	out, err := l.MarkFiled(ctx, org, a, in)
	if err != nil {
		return in, Invalid("the provider filed the return with ARN " + arn + " but it could not be recorded; record it by hand")
	}
	return out, nil
}

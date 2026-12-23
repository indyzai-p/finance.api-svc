package ledger_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"

	"indyzai/finance/internal/ledger"
	"indyzai/finance/internal/platform/store"
)

// databases are the real servers to test against, each an empty throwaway database. Unset ones are skipped.
var databases = []struct {
	dialect store.Dialect
	driver  string
	env     string
}{
	{store.MySQL, "mysql", "FINANCE_TEST_MYSQL_DSN"}, // user:pass@tcp(host:port)/db?parseTime=true
	{store.Postgres, "postgres", "FINANCE_TEST_PG_URL"},
}

// install runs db-svc's finance schema, which this repository does not copy.
func install(t *testing.T, db *sql.DB, dialect store.Dialect) {
	t.Helper()
	dir := os.Getenv("FINANCE_TEST_SCHEMA_DIR")
	if dir == "" {
		dir = "../../../../indyzai.db-svc/migrations"
	}
	if _, err := db.Exec("SELECT 1 FROM fin_pos_sales WHERE 1=0"); err == nil {
		return
	}
	files := []string{"001_schema.sql"}
	if dialect == store.MySQL {
		files = append(files, "002_books.sql", "003_personal.sql", "004_pos_sales.sql", "005_pos_records.sql")
	}
	if dialect == store.Postgres {
		files = append(files, "002_indexes.sql", "003_reference_data.sql", "004_pos_sales.sql", "005_pos_records.sql")
	}
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(dir, string(dialect), "finance", name))
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(line, "--") {
				lines = append(lines, line)
			}
		}
		for _, statement := range strings.Split(strings.Join(lines, "\n"), ";\n") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if _, err := db.Exec(statement); err != nil {
				t.Fatalf("%s: %v\n%s", name, err, statement)
			}
		}
	}
}

func TestLedger(t *testing.T) {
	for _, target := range databases {
		t.Run(string(target.dialect), func(t *testing.T) {
			dsn := os.Getenv(target.env)
			if dsn == "" {
				t.Skip("set " + target.env + " to an empty test database")
			}
			db, err := sql.Open(target.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			install(t, db, target.dialect)
			l := &ledger.Ledger{Store: store.Store{DB: db, Dialect: target.dialect}, DefaultCurrency: "INR", Keys: testKeys(t)}
			scenario(t, l)
			books(t, l)
			personal(t, l)
			gst(t, l)
			posGST(t, l)
			posBanks(t, l)
		})
	}
}

func refused(t *testing.T, err error, what string) {
	t.Helper()
	var invalid ledger.Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("%s should be refused, got %v", what, err)
	}
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

const (
	saleDocument     = "11111111-1111-5111-8111-111111111111"
	purchaseDocument = "22222222-2222-5222-8222-222222222222"
)

func scenario(t *testing.T, l *ledger.Ledger) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run := fmt.Sprint(time.Now().UnixNano())
	tenant := "tenant-" + run
	event := func(n int) string { return fmt.Sprintf("%08d-0000-7000-8000-%012d", n, time.Now().UnixNano()%1e12) }

	// The first event creates the ledger, in the source's currency.
	sale := ledger.Event{ID: event(1), Type: ledger.RetailSettled, Version: ledger.EventVersion, TenantID: tenant, TenantName: "Acme", Currency: "USD", MinorUnits: 2,
		DocumentID: saleDocument, PostingDate: "2026-03-05", Memo: "Retail SALE 1", Lines: []ledger.EventLine{
			{Account: "bank-card", AccountType: "ASSET", Debit: 11800},
			{Account: "sales", AccountType: "INCOME", Credit: 10000},
			{Account: "sales-tax", AccountType: "LIABILITY", Credit: 1800},
		}}
	for i, want := range []string{"posted", "duplicate"} {
		if got := must[string](t)(l.Apply(ctx, sale)); got != want {
			t.Fatalf("delivery %d: %s, want %s", i+1, got, want)
		}
	}
	org := must[ledger.Organization](t)(l.Organization(ctx, tenant, "", ""))
	if org.Currency != "USD" || org.Name != "Acme" {
		t.Fatalf("organization %+v", org)
	}

	amount := int64(4012)
	purchase := ledger.Event{ID: event(2), Type: ledger.PurchaseReceived, Version: ledger.EventVersion, TenantID: tenant, Currency: "USD", MinorUnits: 2,
		DocumentID: purchaseDocument, PostingDate: "2026-03-06", Memo: "Purchase receipt", Mapping: ledger.PurchaseReceived, AmountMinor: &amount}
	if got := must[string](t)(l.Apply(ctx, purchase)); got != "posted" {
		t.Fatal(got)
	}
	unvalued := purchase
	unvalued.ID, unvalued.AmountMinor = event(3), nil
	if got := must[string](t)(l.Apply(ctx, unvalued)); got != "unvalued" {
		t.Fatal(got)
	}

	lines := must[[]ledger.PostedLine](t)(l.DocumentLines(ctx, org, saleDocument))
	if len(lines) != 3 || lines[0].Account != "bank-card" || lines[0].DebitMinor != 11800 {
		t.Fatalf("sale lines %+v", lines)
	}

	manual := ledger.Journal{EventID: "rent-" + run, Description: "Rent", Date: "2026-03-07",
		Lines: []ledger.Line{{AccountID: "inventory-loss", Debit: 5}, {AccountID: "cash", Credit: 5}}}
	id := must[string](t)(l.Post(ctx, org, manual))
	if again := must[string](t)(l.Post(ctx, org, manual)); again != id {
		t.Fatalf("replay made %s, not %s", again, id)
	}
	changed := manual
	changed.Description = "Other"
	_, err := l.Post(ctx, org, changed)
	refused(t, err, "a different journal under the same eventId")
	_, err = l.Post(ctx, org, ledger.Journal{EventID: "bad" + run, Description: "x", Lines: []ledger.Line{{AccountID: "cash", Debit: 2}, {AccountID: "sales", Credit: 1}}})
	refused(t, err, "an unbalanced journal")

	entry := must[ledger.Entry](t)(l.Journal(ctx, org, id))
	if entry.TotalMinor != 5 || len(entry.Lines) != 2 || entry.Date != "2026-03-07" {
		t.Fatalf("entry %+v", entry)
	}
	entries, total, err := l.Journals(ctx, org, ledger.Range{From: "2026-03-06", To: "2026-03-07"}, 1, 0)
	if err != nil || total != 2 || len(entries) != 1 || entries[0].ID != id {
		t.Fatalf("journals total=%d %+v %v", total, entries, err)
	}

	var debit, credit int64
	for _, b := range must[[]ledger.Balance](t)(l.TrialBalance(ctx, org, ledger.Range{})) {
		debit, credit = debit+b.DebitMinor, credit+b.CreditMinor
	}
	if debit != 15817 || credit != debit {
		t.Fatalf("trial balance %d / %d", debit, credit)
	}

	_, err = l.SetCurrency(ctx, tenant, "EUR")
	refused(t, err, "changing currency after posting")

	accounts := must[[]ledger.Account](t)(l.Accounts(ctx, org))
	byCode := map[string]ledger.Account{}
	for _, a := range accounts {
		byCode[a.Code] = a
	}
	refused(t, l.DeleteAccount(ctx, org, byCode["cash"].ID), "deleting a used account")
	spare := must[ledger.Account](t)(l.CreateAccount(ctx, org, ledger.Account{Code: "spare", Name: "Spare", Type: "asset"}))
	_, err = l.CreateAccount(ctx, org, ledger.Account{Code: "spare", Name: "Again", Type: "ASSET"})
	refused(t, err, "a duplicate code")
	if err := l.SetMapping(ctx, org, ledger.Mapping{EventType: ledger.InventoryGain, DebitID: byCode["inventory"].ID, CreditID: byCode["sales"].ID}); err != nil {
		t.Fatal(err)
	}
	if err := l.DeleteAccount(ctx, org, spare.ID); err != nil {
		t.Fatal(err)
	}

	periods := must[[]ledger.Period](t)(l.Periods(ctx, org))
	if len(periods) != 1 || periods[0].Code != "DEFAULT" || periods[0].From != "2000-01-01" {
		t.Fatalf("periods %+v", periods)
	}
	_, err = l.SavePeriod(ctx, org, "", ledger.Period{Code: "FY", From: "2026-01-01", To: "2026-12-31", Status: "OPEN"})
	refused(t, err, "an overlapping open period")
	closed := periods[0]
	closed.Status = ledger.Closed
	must[ledger.Period](t)(l.SavePeriod(ctx, org, closed.ID, closed))
	late := manual
	late.EventID = "late-" + run
	_, err = l.Post(ctx, org, late)
	refused(t, err, "posting into a closed period")

	// Another organization sees none of it.
	other := must[ledger.Organization](t)(l.Organization(ctx, "other-"+run, "Other", ""))
	if other.Currency != "INR" {
		t.Fatal(other.Currency)
	}
	if _, err := l.Journal(ctx, other, id); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("cross-organization read: %v", err)
	}
}

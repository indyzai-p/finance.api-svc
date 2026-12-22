// Package store opens the finance database and hides the differences between the engines it runs on.
// Queries are written once, with ? placeholders, and rewritten for the engine by SQL.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"indyzai/finance/internal/platform/dbsvc"
)

// Dialect is the database engine behind db-svc.
type Dialect string

const (
	MySQL    Dialect = "mysql"
	Postgres Dialect = "postgres"
	Oracle   Dialect = "oracle"
)

// ParseDialect reads FINANCE_DB_DIALECT; empty means MySQL.
func ParseDialect(s string) (Dialect, error) {
	switch d := Dialect(strings.ToLower(strings.TrimSpace(s))); d {
	case "":
		return MySQL, nil
	case MySQL, Postgres, Oracle:
		return d, nil
	}
	return "", fmt.Errorf("FINANCE_DB_DIALECT must be mysql, postgres or oracle, not %q", s)
}

// Store is the database and its dialect.
type Store struct {
	*sql.DB
	Dialect Dialect
}

// SQL rewrites a query written with ? placeholders for the engine. DATE(?) marks a bound
// "YYYY-MM-DD" string that is compared with or stored in a DATE column. Queries must not contain a
// literal question mark.
func (s Store) SQL(q string) string {
	date := "CAST(? AS DATE)"
	if s.Dialect == Oracle {
		date = "TO_DATE(?, 'YYYY-MM-DD')"
	}
	q = strings.ReplaceAll(q, "DATE(?)", date)
	if s.Dialect == MySQL {
		return q
	}
	prefix := "$"
	if s.Dialect == Oracle {
		prefix = ":"
	}
	var out strings.Builder
	n := 0
	for _, r := range q {
		if r != '?' {
			out.WriteRune(r)
			continue
		}
		n++
		out.WriteString(prefix + strconv.Itoa(n))
	}
	return out.String()
}

// Page is the clause that returns limit rows after skipping offset.
func (s Store) Page(limit, offset int) string {
	if s.Dialect == MySQL {
		return fmt.Sprintf(" LIMIT %d OFFSET %d", limit, offset)
	}
	return fmt.Sprintf(" OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", offset, limit)
}

// Open connects through indyzai.db-svc, which owns the real connection pool (DBSVC_ADDR, DBSVC_TOKEN,
// DBSVC_MODULE default "finance", FINANCE_DB_DIALECT matching the db-svc server at DBSVC_ADDR).
func Open(ctx context.Context) (Store, error) {
	dialect, err := ParseDialect(os.Getenv("FINANCE_DB_DIALECT"))
	if err != nil {
		return Store{}, err
	}
	addr, token := os.Getenv("DBSVC_ADDR"), os.Getenv("DBSVC_TOKEN")
	if addr == "" || token == "" {
		return Store{}, errors.New("set DBSVC_ADDR and DBSVC_TOKEN")
	}
	module := os.Getenv("DBSVC_MODULE")
	if module == "" {
		module = "finance"
	}
	client, err := dbsvc.Dial(addr, module, token)
	if err != nil {
		return Store{}, errors.New("invalid DBSVC configuration (DBSVC_ADDR, DBSVC_TOKEN)")
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(check); err != nil {
		client.Close()
		return Store{}, fmt.Errorf("database unavailable: %w", err)
	}
	return Store{DB: client.DB(), Dialect: dialect}, nil
}

// Ready runs a query, which also shows that the schema is installed and the credential accepted.
func (s Store) Ready(ctx context.Context) error {
	rows, err := s.QueryContext(ctx, "SELECT organization_id FROM fin_organizations WHERE 1=0")
	if err != nil {
		return err
	}
	return rows.Close()
}

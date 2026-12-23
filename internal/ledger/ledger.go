// Package ledger is the general ledger: organizations, accounts, fiscal periods, account mappings,
// journals and reports. Every row belongs to one organization (an auth-service tenant).
package ledger

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"indyzai/finance/internal/platform/store"
	"indyzai/finance/internal/secure"
)

// Invalid is a request the ledger refuses; its text is safe to show to the caller.
type Invalid string

func (e Invalid) Error() string { return string(e) }

// ErrNotFound is a record that does not exist in this organization.
var ErrNotFound = errors.New("not found")

// Ledger is the service over the finance database.
type Ledger struct {
	Store store.Store
	// DefaultCurrency is the currency of an organization that first appears through the API.
	DefaultCurrency string
	// Keys encrypts personal and banking data. The API requires it; event posting does not.
	Keys *secure.Keyring
	// GSP files GST returns directly; nil when no provider is set up.
	GSP *GSP
}

// reader is *sql.DB or *sql.Tx.
type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (l *Ledger) exec(ctx context.Context, tx *sql.Tx, q string, args ...any) error {
	_, err := tx.ExecContext(ctx, l.Store.SQL(q), args...)
	return err
}

func (l *Ledger) query(ctx context.Context, r reader, q string, args []any, scan func(*sql.Rows) error) error {
	rows, err := r.QueryContext(ctx, l.Store.SQL(q), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// count runs a SELECT COUNT(*).
func (l *Ledger) count(ctx context.Context, r reader, q string, args ...any) (int, error) {
	var n int
	err := r.QueryRowContext(ctx, l.Store.SQL(q), args...).Scan(&n)
	return n, err
}

// write runs fn in one transaction.
func (l *Ledger) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := l.Store.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ValidUUID reports whether id has the textual UUID form.
func ValidUUID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	_, err := hex.DecodeString(id[:8] + id[9:13] + id[14:18] + id[19:23] + id[24:])
	return err == nil
}

func formatUUID(b []byte) string {
	s := hex.EncodeToString(b)
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

// stableID converts an opaque key into a namespaced UUID that is the same every time.
func stableID(namespace, key string) string {
	digest := sha1.Sum([]byte(namespace + "\x00" + key))
	digest[6] = digest[6]&15 | 80
	digest[8] = digest[8]&63 | 128
	return formatUUID(digest[:16])
}

// newID is an RFC 9562 UUIDv7.
func newID() string {
	var b [16]byte
	rand.Read(b[:])
	var stamp [8]byte
	binary.BigEndian.PutUint64(stamp[:], uint64(time.Now().UnixMilli()))
	copy(b[:6], stamp[2:])
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b[:])
}

func factor(precision int) int64 {
	f := int64(1)
	for range precision {
		f *= 10
	}
	return f
}

// decimal writes an amount in minor units as the decimal the database stores.
func decimal(minor int64, precision int) string {
	if precision == 0 {
		return fmt.Sprint(minor)
	}
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	f := factor(precision)
	return fmt.Sprintf("%s%d.%0*d", sign, minor/f, precision, minor%f)
}

// minorUnits reads a database decimal back into minor units.
func minorUnits(value string, precision int) (int64, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(value))
	if !ok {
		return 0, fmt.Errorf("unreadable amount %q", value)
	}
	r.Mul(r, new(big.Rat).SetInt64(factor(precision)))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, fmt.Errorf("amount %q does not fit %d decimal places", value, precision)
	}
	return r.Num().Int64(), nil
}

// parseDate accepts YYYY-MM-DD.
func parseDate(value, name string) (string, error) {
	t, err := time.Parse(time.DateOnly, value)
	if err != nil || t.Year() < 1900 || t.Year() > 9999 {
		return "", Invalid(name + " must be a date (YYYY-MM-DD)")
	}
	return t.Format(time.DateOnly), nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

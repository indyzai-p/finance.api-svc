package store

import "testing"

func TestSQLForEachDialect(t *testing.T) {
	q := "SELECT a FROM t WHERE b=? AND d>=DATE(?)"
	for dialect, want := range map[Dialect]string{
		MySQL:    "SELECT a FROM t WHERE b=? AND d>=CAST(? AS DATE)",
		Postgres: "SELECT a FROM t WHERE b=$1 AND d>=CAST($2 AS DATE)",
		Oracle:   "SELECT a FROM t WHERE b=:1 AND d>=TO_DATE(:2, 'YYYY-MM-DD')",
	} {
		if got := (Store{Dialect: dialect}).SQL(q); got != want {
			t.Errorf("%s: %s", dialect, got)
		}
	}
	if d, err := ParseDialect(""); d != MySQL || err != nil {
		t.Fatal("MySQL is the default")
	}
}

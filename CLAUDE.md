# Finance API (Go 1.26, module `indyzai/finance`)

- `cmd/finance-api-svc` REST · `cmd/finance-worker-svc` AMQP consumer · `internal/ledger` domain and SQL · `internal/httpapi` routes and auth · `internal/accounting` broker.
- `internal/rules` country tax rules as data (`packs.json`), evaluated by `rules.go`; `internal/secure` field encryption. Books writes go through `ledger.change`, which locks the organization and must `audit`.
- SQL is written once with `?` and `DATE(?)`; `internal/platform/store` rewrites it for MySQL (default), PostgreSQL or Oracle. No engine-specific syntax elsewhere; ids are UUID text.
- No database credentials or schema here: the database goes through `indyzai.db-svc` (module `finance`, `migrations/{mysql,postgres,oracle}/finance` there).
- `ledger.Event` is the contract with `pos.api-svc` (`internal/platform/accountingevents`): change both and raise `EventVersion`.
- `internal/platform/dbsvc` is a copy made by db-svc's `scripts/sync-client.sh`; `internal/platform/authsvc` is generated from `session.proto`. Don't edit either.
- Fast check: `go build ./... && go vet ./... && go test ./...`. Database tests need empty throwaway databases in `FINANCE_TEST_MYSQL_DSN` / `FINANCE_TEST_PG_URL`. Run: `make up` (Podman). Never read or print `.env`.

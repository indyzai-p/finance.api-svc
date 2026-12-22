# finance.api-svc

The general ledger of IndyzAI, the backend of [finance.finance-ui](../finance.finance-ui): chart of accounts,
fiscal periods, account mappings, journals and trial balance, one ledger per auth-service organization.
It also posts the accounting events that POS publishes.

```sh
make up      # shared stack + db-svc (MySQL) + finance-api + finance-accounting
make test
```

API: http://localhost:9602 (this machine only), `api.indyzai.local/finance` through the gateway.

## Requests

`Authorization: Bearer <auth access token>` and `X-Tenant-Id: <organization id>`. The user needs the role
`OWNER`, `ADMIN`, `SUPER_ADMIN`, `TENANT_ADMIN`, `MANAGER`, `ACCOUNTANT`, `FINANCE_ADMIN` or `FINANCE_MANAGER`
(`FINANCE_ROLES` overrides). Amounts are integers in the currency's minor units; dates are `YYYY-MM-DD`.

| Method and path (`/api/v1`) | |
| --- | --- |
| `GET tenants` | organizations the user may open |
| `GET`, `PUT organization` | ledger settings; the currency changes only before the first journal |
| `GET`, `POST accounts`; `PUT`, `DELETE accounts/{id}` | chart of accounts |
| `GET`, `POST periods`; `PUT periods/{id}` | fiscal periods (`OPEN`, `CLOSED`) |
| `GET`, `PUT mappings` | accounts used for purchase and stock events |
| `GET`, `POST journals`; `GET journals/{id}` | `from`, `to`, `limit`, `offset` |
| `GET documents/{id}/journal` | postings of a POS document |
| `GET reports/trial-balance` | `from`, `to` |

A new ledger starts with the accounts `cash`, `sales`, `sales-tax`, `inventory`, `payables`, `inventory-gain`,
`inventory-loss`, their mappings, and one open period `DEFAULT` (2000–2099).

## Accounting events

`finance-accounting-svc` consumes queue `finance-accounting-svc` (exchange `pos.accounting`). Each event is
posted once. An event the ledger refuses (closed period, missing mapping, bad content) is moved to the queue
`finance-accounting-svc.failed` with the reason in its header; publish it again once the cause is fixed.

## Configuration

| Variable | |
| --- | --- |
| `FINANCE_DB_DIALECT` | `mysql` (default), `postgres`, `oracle` |
| `DBSVC_ADDR`, `DBSVC_TOKEN`, `DBSVC_MODULE` | the db-svc server of that engine, module `finance` |
| `AUTH_GRPC_ADDR` | `auth-api:30051` |
| `AMQP_URL` | accounting service |
| `FINANCE_DEFAULT_CURRENCY` | `INR` |
| `FINANCE_ROLES`, `CORS_ORIGINS`, `HTTP_ADDR` | |

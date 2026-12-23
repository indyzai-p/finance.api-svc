# finance.api-svc

The accounting service of IndyzAI, the backend of [finance.finance-ui](../finance.finance-ui): chart of accounts,
fiscal periods, journals, invoices and bills with country tax rules, payments, bank reconciliation, tax reports and
an audit trail, one ledger per auth-service organization.
It also posts the accounting events that POS publishes.

```sh
make up      # shared stack + db-svc (MySQL) + finance-api + finance-worker
make test
```

API: http://localhost:9602 (this machine only), `api.indyzai.local/finance` through the gateway.

## Requests

`Authorization: Bearer <auth access token>` and `X-Tenant-Id: <organization id>`. The user needs the role
`OWNER`, `ADMIN`, `SUPER_ADMIN`, `TENANT_ADMIN`, `MANAGER`, `ACCOUNTANT`, `FINANCE_ADMIN` or `FINANCE_MANAGER`
(`FINANCE_ROLES` overrides), and the organization must be entitled to what is asked (below). Amounts are integers in the currency's minor units; dates are `YYYY-MM-DD`.

| Method and path (`/api/v1`) | |
| --- | --- |
| `GET tenants` | organizations the user may open, each with its `features`; `memberships` counts all of them |
| `GET`, `PUT organization` | ledger settings; the currency changes only before the first journal |
| `GET`, `POST accounts`; `PUT`, `DELETE accounts/{id}` | chart of accounts |
| `GET`, `POST periods`; `PUT periods/{id}` | fiscal periods (`OPEN`, `CLOSED`) |
| `GET`, `PUT mappings` | accounts used for purchase and stock events |
| `GET`, `POST journals`; `GET journals/{id}` | `from`, `to`, `limit`, `offset` |
| `GET documents/{id}/journal` | postings of a POS document |
| `GET reports/trial-balance` | `from`, `to` |

### Entitlements

An organization sees what its Finance subscription in the auth service grants, including features limited
to roles. Feature codes of the application `finance`: `sales`, `purchases` (documents, payments, parties,
attachments of that side), `banking`, `books` (accounts, journals, periods, posting rules, company
settings), `reports` and `audit`. A route is refused unless it is listed in `internal/httpapi/entitlements.go`.
Without `FINANCE_AUTH_APPLICATION_ID` (the id of the `finance` application in auth) nobody has any feature.
Local test data: `../../indyzai.infra/seed/finance/entitlements.sh "Acme Retail"`.

### Personal finance

For any signed-in user, with no organization, role or feature. Entries are visible only to their owner;
payee, method and note are encrypted. The app shows it to people who belong to no organization.

| Method and path (`/api/v1/personal`) | |
| --- | --- |
| `GET`, `PUT profile`; `GET currencies` | currency, fixed after the first entry |
| `GET`, `POST entries`; `PUT`, `DELETE entries/{id}` | `INCOME` or `EXPENSE`; listing needs `from` and `to` |

### Books

| Method and path (`/api/v1`) | |
| --- | --- |
| `GET`, `PUT profile`; `GET countries`; `GET`, `PUT rules` | company country and tax registration; rule packs and your own codes |
| `GET`, `POST parties`; `GET`, `PUT parties/{id}` | customers and vendors (`?reveal=1` shows bank numbers, logged) |
| `GET`, `POST documents`; `GET`, `PUT`, `DELETE documents/{id}`; `POST documents/preview` | `INVOICE`, `BILL`, `CREDIT_NOTE`, `DEBIT_NOTE` |
| `POST documents/{id}/approve`, `.../void` | posting and reversal |
| `GET`, `POST payments`; `POST payments/{id}/void`; `POST journals/{id}/reverse` | |
| `GET`, `POST bank-accounts`; `GET .../reconciliation`; `POST .../statements`; `PUT .../matches` | |
| `GET`, `POST attachments`; `GET attachments/{id}` | PDF, PNG, JPEG, CSV or text, 2 MB |
| `GET reports/ageing`, `reports/tax`, `reports/monthly`; `GET audit` | |

Changing the profile, tax rules or bank accounts, revealing bank numbers and reading the audit log need
`OWNER`, `ADMIN`, `SUPER_ADMIN`, `TENANT_ADMIN`, `ACCOUNTANT` or `FINANCE_ADMIN`.

## Tax rules

Built-in packs are in `internal/rules/packs.json`: India (GST by state, withholding), the UK, seven EU
countries, the UAE, Saudi Arabia, Bahrain, Oman, Qatar and Kuwait. Rates are dated, and an organization can
change or add codes. **Have an accountant check them**; they were not taken from official notifications.
Not covered: documents in a foreign currency, EU OSS rates, item-level rate lookup, e-invoicing and filing.

## GST returns

`/api/v1/gst` prepares a month's GSTR-1 and GSTR-3B (the portal's JSON), works out the input-credit set-off, posts the tax
payment, matches a GSTR-2B download against bills and records each filing's ARN. A recorded filing locks that month's
documents. `/api/v1/gst/due` gives what is owed as the books stand.

Nothing is sent to the government unless `FINANCE_GSP_URL` (https) and `FINANCE_GSP_TOKEN` point at a licensed GSP, or an
adapter for one, and an administrator presses the file button. The service POSTs `{type, gstin, period, return}` and
expects `{"arn": "..."}`. Not covered: QRMP, e-invoice and e-way bill,
and credit blocked under section 17(5).

POS sales and refunds of rupee ledgers are included from the detail their accounting events carry (version 3): their
tax is posted to `output-cgst`, `output-sgst` and `output-igst`. The till sells over the counter, so POS always sends
CGST and SGST. The HSN or SAC code is the `hsn` setting of the POS product, and the buyer's GSTIN the customer's tax
number. A bill that arrives after its month is filed is reported in the next open month. Older events post to
`sales-tax` and are not in the returns.

## Encryption

Tax numbers, addresses, contacts, bank details, attachments and audit details are sealed with AES-256-GCM,
each bound to its organization and row. Names, amounts, document lines and POS bill details (including the buyer's
GSTIN) are not. `make setup` writes the
keys to `.env`; **back them up**. To rotate, add a key to `FINANCE_ENCRYPTION_KEYS`, make it active and keep
the old ones. `FINANCE_INDEX_KEY` (duplicate detection and the audit chain) must never change.

## Upgrading

MySQL picks up `002_books.sql` and `003_personal.sql` on the next `make up`. PostgreSQL and Oracle install a schema only into an empty
database, so an existing finance database there has to be recreated; files numbered from `004_` are the exception and
are applied to an existing one by db-svc's migrate. Run that migration and deploy the finance worker before POS: an
older worker refuses version 3 events.

A new ledger starts with the accounts `cash`, `sales`, `sales-tax`, `inventory`, `payables`, `inventory-gain`,
`inventory-loss`, their mappings, and one open period `DEFAULT` (2000–2099).

## Accounting events

`finance-worker-svc` consumes queue `finance-worker-svc` (exchange `pos.accounting`). Each event is
posted once. An event the ledger refuses (closed period, missing mapping, bad content) is moved to the queue
`finance-worker-svc.failed` with the reason in its header; publish it again once the cause is fixed.

## Configuration

| Variable | |
| --- | --- |
| `FINANCE_DB_DIALECT` | `mysql` (default), `postgres`, `oracle` |
| `DBSVC_ADDR`, `DBSVC_TOKEN`, `DBSVC_MODULE` | the db-svc server of that engine, module `finance` |
| `AUTH_GRPC_ADDR` | `auth-api:30051` |
| `AUTH_URL`, `FINANCE_AUTH_APPLICATION_ID` | entitlements: `http://auth-api:3504` and the finance application id |
| `AMQP_URL` | worker |
| `FINANCE_DEFAULT_CURRENCY` | `INR` |
| `FINANCE_ENCRYPTION_KEYS`, `FINANCE_ENCRYPTION_ACTIVE_KEY_ID`, `FINANCE_INDEX_KEY` | API only; `make setup` |
| `FINANCE_ROLES`, `CORS_ORIGINS`, `HTTP_ADDR` | |

## Point of sale as the source

Once an organization has received anything from `pos.api-svc`, its parties, sales, purchases and payments are
read-only here (`GET /api/v1/records`); corrections are made in the POS or by adjustment journal. Organizations
without a POS keep manual entry. `make sync-finance` in `pos.api-svc` resends everything already in the POS.
The worker needs the encryption keys, because customer and supplier details arrive through it.

The POS records no purchase tax (enter input credit as an adjustment to the `input-*` accounts) and no bank
account numbers (card and UPI methods can still be reconciled against imported statements).

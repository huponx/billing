# billing

Bills of a household or a person: what is **payable** (to pay) and what is **receivable** (to collect), recurring templates
that generate them, payments linked to Finance (cash basis), adjustments of the amount owed, reminders and reports. The web
app is `bill` (the service has another name because the Kubernetes Service and the `bill` application share a namespace).

> **Loan & Debt principal is NOT managed here.** Borrowing, lending and bank installments belong to Finance (Debts and
> Installments); billing never tracks the principal of a loan. It is for recurring and one-off obligations such as rent,
> utilities, insurance, subscriptions and invoices you send. The forms say so.

- **Data** (`db-migration` V74): `billing_templates`, `billing_bills`, `billing_payments`, `billing_payment_operations`,
  `billing_adjustments`, `billing_audit`, `billing_idempotency_keys`, `billing_notification_log`, `billing_finance_cursor`,
  `billing_workspace_settings`. Finance is linked **by id and by source, never by foreign key**.
- **API** (`protos/billing/v1`): bills (`ListBills` with the tabs All/Upcoming/Due today/Overdue/Paid/Unpaid, `GetBill`,
  `CreateBill`, `UpdateBill`, `SkipBill`, `CancelBill`, `TransferBillOwner`), payments (`RecordPayment`, `VoidPayment`,
  `ResolvePayment`, `ListPayments`, `ListPaymentOperations`, `ListReviews`), adjustments (`AdjustBill`, `ReverseAdjustment`,
  `ListAdjustments`), templates (`Create/Get/List/Update/Pause/Resume/End`, `TransferTemplateOwner`), `GetOverview`,
  `ListActivity`, `GetReport`, `GetSettings`/`UpdateSettings`, and `CountOwnedBills` (asked by the workspace service).
  Every business error carries a stable `reason` and params: `reasons.json` lists them all (generated from
  `internal/service/reasons.go`; `UPDATE_REASONS=1 go test ./internal/service -run TestReasonsFile` rewrites it).
- **Permissions**: `billing:bill:read`, `billing:bill:write`, `billing:template:write` (the `member` role) and
  `billing:member:read` (role `billing_member_reader`, only for the workspace service). Registered with identity at start.
- Ports: gRPC 9096, metrics 9111. Configuration in `.env.example` (`BILLING_*`). `make up` of the repository starts it.

## Integration (invoices of providers)

Billing is the first consumer (`bill`) of the shared `integration` service: a connection (for example an electricity
provider) turns into bills with `source = 'integration'` (`db-migration` V79). The worker loop `integration_poll` reads
`ListChanges("bill", cursor)`, fetches the `invoice` records of the changes with `GetRecords` and imports each one with
the cursor in the same transaction (`billing_integration_cursor`). Rules:

- **Idempotent**: unique `(connection_id, external_id)`; the same change twice is one bill. Owner and creator are the owner
  of the connection. Direction, visibility, assignee and category come from the `_settings` object the service adds to the
  payload (defaults: payable, shared, the owner, no category).
- **Line items**: an `items` list in the record (`name`, `unitAmountMinor`, `quantity`) becomes the items of the bill when every line is
  usable (a name, a unit above zero, a quantity of 1..1000, at most 20 lines) and their total equals the amount of the invoice;
  otherwise none is kept and the bill has the single amount (the invoice is never refused for its lines). The items of an
  untouched bill follow the provider on the next import.
- **A re-import** updates name, amount, currency and dates only while the bill has no payment, operation or adjustment, is
  active and `user_edited` is false (`UpdateBill` and `UpdateBillItems` set it). When the provider says `paid` the bill gets
  `provider_paid = true` and a note (the flag only means "the provider said so").
- **Auto payment.** When the record is `paid` and the bill is active, not `user_edited` and has no payment (valid or
  voided), open operation or adjustment, the same transaction records a payment of the whole amount: method `provider`,
  reference = the external key, `paid_on` = the payload's optional `paidOn` (`YYYY-MM-DD`) or, if absent/invalid, today
  (store clock, time zone of the workspace; a later `paidOn` is clamped to today), made by the owner of the connection. It is
  a payment without an account (no Finance transaction), recorded like `RecordPayment` does without an account (a
  `COMPLETED` operation with a key derived from the connection and external id, `paid_minor` by SUM, audit
  `payment.recorded`, and `auto_paid` in the `bill.imported` audit), so the bill is settled. A replay makes no second
  payment; a payment the user voids is not made again (any payment of method `provider` counts as handled); a bill the user
  edited or that has money is never auto paid. No notification is sent.
- A record that cannot be read (no amount, currency or due date) is skipped and the cursor moves on; a database failure is
  retried and the change is skipped after 5 attempts. A lost cursor (below `min_available_id - 1`, above
  `max_available_id`) moves to `min_available_id - 1` (or the maximum after a reset): the service cannot list every record,
  so the changes that left the log are not replayed (a provider sync re-emits what is current).
- Audit action `bill.imported`.

| Variable | Default | |
| --- | --- | --- |
| `BILLING_INTEGRATION_ADDR` | empty | integration gRPC address; empty = no import (a warning is logged) |
| `BILLING_INTEGRATION_INSECURE` | `true` | plaintext gRPC to integration |
| `BILLING_INTEGRATION_AUDIENCE` | `integration` | audience of the service token |
| `BILLING_INTEGRATION_POLL_EVERY` | `30s` | poll interval (at least 1s) |
| `BILLING_INTEGRATION_RECONCILE_EVERY` | `24h` | how often the cursor is checked against the log |
| `BILLING_USER_PURGE_EVERY` | `10m` | how often the data of deleted accounts is purged (needs `BILLING_IDENTITY_ADDR`); a deleted user is marked purged in identity after that. At least `1m`. |
| `BILLING_ORPHAN_SWEEP_EVERY` | `6h` | how often billing removes the rows of workspaces the workspace service no longer knows (a delete that stopped half way, a stale page after a delete; no foreign key does it any more). A workspace counts as gone only when it is missing from a batch lookup and an uncached lookup says NOT_FOUND; a workspace-service error removes nothing; at most 20 workspaces per run. `0` turns it off, otherwise at least `10m`. First run after one interval. |
| `BILLING_AUDIT_RETENTION` | `8760h` | how long the activity trail is kept; `0` keeps it for ever (the orphan-transaction rows are never purged) |

## Data ownership

billing owns the `billing_*` tables and reads **no table of another service**: no `workspace_*`, `identity_*` or `finance_*`
SQL, no foreign key to them (V93 dropped them; the `workspace_id` and user columns are plain uuids). What it needs from them it
asks by RPC, with its own service token:

| Need | Call | Role |
|---|---|---|
| is X a member of W (an assignee, a new owner) | workspace `IsWorkspaceMember` | `workspace_directory_reader` |
| members and name of a workspace (due bills, hand-over of what a member who left owned, notifications) | workspace `BatchGetWorkspaces` / `GetWorkspaceInfo`, at most 500 workspaces a call | `workspace_directory_reader` |
| the name of a user (notifications) | identity `GetUsers` (cached, `BILLING_MEMBERSHIP_TTL`) | `user_directory` |
| deleted accounts | identity `ListDeletedUsers` / `MarkUserPurged` | `identity_user_purger` |

The statements of the owner hand-over get the members as `uuid[]` parameters (`unnest($3::uuid[], $4::uuid[])`), a batch of 100
workspaces at a time. A workspace the directory does not know is left alone. The time zone of a new workspace is the default
(`Asia/Ho_Chi_Minh`), not the Finance one.

**Deleting.** There is no cascade. `ResetWorkspaceData` (called by the workspace service as `billing_workspace_resetter`)
deletes every `billing_*` row of the workspace; with `remove = true` (the workspace is being deleted) it also deletes the
settings row. A deleted account is cleaned by the worker job `purge_users` (service name `billing` in
`IDENTITY_PURGE_SERVICES`): the idempotency keys of the user are deleted, the user is removed from the audit trail
(`actor_id` NULL), and bills, templates, payments, operations and adjustments keep their `owner_id`/`assignee_id`/`created_by`
as history (ids only). Then billing marks the user purged in identity.

## The rules

- **Visibility.** A personal bill is seen by its owner only (not even by the owner or an admin of the workspace); a shared
  bill by every member. Who may change a shared bill: its owner, its assignee and the owner/admins of the workspace; a
  personal bill only its owner (and its assignee is its owner). The assignee and a new owner must be members.
- **Amounts.** `amount_minor` is the **net obligation** after every adjustment, `paid_minor` is real money only (the sum of
  the valid payments, **recomputed with SUM** in every transaction that changes a payment), `remaining = amount - paid -
  what the payment operations in flight hold`. A bill is **settled** when `paid >= amount`.
- **Status** is derived, never stored (`internal/status`: one pure function, with the SQL twins of the list tabs and a test that
  compares them): `skipped`/`cancelled` come from the stored `lifecycle`; otherwise `settled`, `partially_paid`, `overdue`,
  `due_today`, `upcoming` by the amounts and the due date in the time zone of the workspace (default `Asia/Ho_Chi_Minh`,
  stored on the first read; billing no longer reads the Finance settings).
- **Adjustments** (`AdjustBill`) change the obligation, never the money: they are immutable rows, the server computes the new
  amount (`discount_fixed`, `discount_percent` half-up on the current obligation, `actual_billed`, `surcharge`, `waiver`,
  `correction`), `new >= paid + reserved`, only a waiver reaches zero, `expected_version` is checked and the idempotency key
  replays. A wrong adjustment is undone by `ReverseAdjustment` (once) or replaced with `replaces_adjustment_id` (reverse and
  apply in one transaction). No adjustment calls Finance or makes a ledger entry; the report shows the discounts apart.
- **Payments are a short saga** (`billing_payment_operations`; the key of the request is the key of the operation):
  1. *reserve*, one short transaction under the lock of the bill: refuses `amount + discount > remaining`, inserts the
     operation `PENDING` (it holds amount + discount until it is `COMPLETED` or `FAILED`);
  2. *Finance*, outside any transaction and lock: `GetAccount` (currency, writable), `CreateTransaction` (expense for payable,
     income for receivable, category of the bill or the system "other", `source = BILL_PAYMENT:<payment id>`, the key derived
     from the operation). A definite refusal -> `FAILED` (the hold is released); timeout/unavailable -> stays `PENDING`,
     the retry with the same key resumes and Finance replays the transaction it made (never a second expense);
  3. *complete*, one short transaction: the payment, `paid_minor` by SUM, the discount of the payment as an adjustment (so a
     payment Finance refused leaves nothing to undo), the operation `COMPLETED`.
  A payment without an account does steps 1 and 3 in one transaction. `PENDING` for more than 15 minutes becomes
  `RECONCILIATION_REQUIRED` (still holding the amount). Voiding a payment deletes the Finance transaction first, then voids it
  and reverses its discount in one transaction.
- **Following Finance.** `ApplyFinanceState` (store) is the one function the worker's events and reconciliation call: `created`
  completes an operation nobody came back for, `voided` voids the payment (`finance_voided`), and `restored` is *checked, not
  trusted*: the transaction must exist, belong to the workspace, and match the currency, account, amount, source and type of the
  payment, and the bill must still take it (others + this <= amount, discount applied again). Otherwise the payment stays voided
  with a `review_reason` (`over_amount`, `currency_mismatch`, `account_mismatch`, `amount_mismatch`, `source_mismatch`,
  `transaction_missing`, `discount_conflict`) and shows in "Needs attention" (`ListReviews`); `ResolvePayment` accepts (the same
  checks again) or rejects (deletes the transaction at Finance).
- **Templates.** Periods are anchored (`gocommon/recurrence`: day/week/month/year with `every`, month-end clamping, no drift).
  `GenerateForTemplate` generates every period due up to 30 days ahead (`ON CONFLICT (template_id, period_on) DO NOTHING`, at
  most 500 a run) with the template's amount and its default discount as a provisional adjustment. Changing the rule keeps
  every generated bill and starts the new rule after `generated_through`; `regenerate_future` cancels the future periods
  without payment and generates them again; `reprice_open_instances` re-prices only the open periods nobody touched (no
  payment, no operation, no hand adjustment, not skipped) and lists the others with the reason; `preview` writes nothing.
  Pause/resume does not catch up the pause; end keeps the generated periods.
- **Leaving the workspace.** `CountOwnedBills` counts the shared bills (active, not settled) and the shared templates (active
  or paused) a member owns; the workspace service refuses the leave with `bills_must_transfer` until they are handed over.
  Personal bills never block (and are invisible to everyone else afterwards).
- **Realtime.** `StreamEvents` (`GET /api/billing/workspaces/{id}/events`, SSE through the gateway, rule `billing:bill:read`)
  sends `ready` first, then one `{entity}` (`bills` | `templates` | `settings`) per change and a heartbeat every 25 seconds. The
  message and its topic `billing:ws:<workspace id>` live in `internal/live`, which the service and the worker both publish
  to (Redis, optional: without it `StreamEvents` is `UNAVAILABLE` and the web app reloads on focus). The service publishes
  after every write RPC; the worker publishes what it writes on its own: generated periods (`bills`), what Finance changed
  (`bills`: a payment voided or restored, an operation completed, abandoned or sent to review), stale and completed
  operations (`bills`), and the hand-over of a member who left (`bills` and `templates`). The store functions the worker
  calls return the workspaces they changed (`GenerateStats.Workspaces`, `OwnerHandOver`, `StaleOperation`, `PostedResult`,
  `Applied`) so it publishes once per workspace. A device reads again after `ready` and when its tab is looked at.
- **Notifications.** `internal/notify` sends through courier (`gocommon/notifyclient`); billing says what happened and to
  whom, courier picks channel, language and template. Each kind has a switch per workspace in `billing_workspace_settings`
  (V76; all default on; read and written with the time zone by `GetSettings`/`UpdateSettings`, and only an owner or an admin
  changes the switches: `manager_only`). An alert is claimed in `billing_notification_log` before it is sent, so replicas,
  restarts and a poll that overlaps the daily reconciliation send it once; a send courier refused gives the claim back.
  The sends run after the commit (`Notifier.Go`), never fail the write and carry only `workspace, bill, direction, amount,
  link` (+ `actor`).

  | switch | event types | when, and who is told |
  |---|---|---|
  | `notify_due` | `bill.due_soon`, `bill.due_today`, `bill.overdue`, `bill.partially_paid` | by the calendar, from 08:00 local time: the owner and, for a shared bill, the assignee |
  | `notify_assignment` | `bill.assigned` | a bill or recurring bill is handed over (`TransferBillOwner`, `TransferTemplateOwner`) or its assignee changed (`UpdateBill`, `UpdateTemplate`): the new holder, never the caller; also when the worker hands the work of a member who left to the owner of the workspace |
  | `notify_review` | `bill.payment_review` | a payment restored in Finance does not match (`OutcomeReview`): the owner and, for a shared bill, the assignee |
  | `notify_review` | `bill.payment_voided` | a payment was deleted in Finance and the bill is unpaid again (`OutcomeVoided`; `actor` is who deleted it): same people |
  | `notify_review` | `bill.payment_failed` | an operation stayed pending (`MarkStaleOperations`), cannot be completed or was abandoned (`OutcomeOperationReview/Abandon`): the one who paid and the owner, once per operation |

  Claim keys: `billing:<workspace>:<bill|template|payment|operation>:<id>:<state>`; the reminders keep
  `billing:<workspace>:<bill>:<due>:<state>`. The courier side (types, data keys, templates) is in `.local/billing-notify-events.md`.

### Items

A bill or a recurring template may be split into line items (water, parking, management fee...), up to 20. Each has a
name, a unit price and a quantity (1..1000, default 1); the server stores `amount = unit × quantity` and a category
(optional, of the right kind for the direction). With items the amount is their total: `expected = amount = SUM(items)`.
The items are a part of the amount the bill started with, not a constraint: `amount_minor` stays the result after the
adjustments and only an adjustment moves it, so nothing forces `amount = SUM(items)` in the database. A bill or template
with no items keeps the single amount and category (old data is not backfilled).

- `UpdateBillItems` replaces the items while the bill is active with no valid payment and no operation in flight; when the
  total changes it records a `correction` adjustment (origin `user`, reason `items_changed`) for the difference. A bill
  with no items yet takes them when they total its amount, or when nobody adjusted it.
- A template copies its items to every period it generates; the water of one period is changed on that period (before
  paying). Re-pricing a template also replaces the items of the untouched open periods, even when the total holds.
- A payment is one Finance transaction with one split per category, in proportion to the items (largest remainder, the
  shares add up to the cash; items of one category are one split; an item with no category goes under the one of the bill or
  the default). The items are locked once money moves, so a retry with the same key gives the same splits.
- The report by category splits a bill by its items (amount and paid spread by the same weights), so it adds up to the
  totals; a list of bills carries `item_count`, the items come with `GetBill`.

## Setup (one time)

Commands use the [GitHub CLI](https://cli.github.com) (`gh auth login` first, with admin rights on the repositories). Package visibility and access are set in the GitHub UI (package settings).

1. **Create the repository** `huponx/billing` and push this folder (`git init`, `gh repo create huponx/billing --private --source . --push`). Until `protogen` has a tag with the `billing/v1` stubs and the `finance/v1` events, and `gocommon` a release with `recurrence`, `currency`, `idempotency`, `notifyclaim`, `financeclient` and `worker.Every`, `go.mod` cannot resolve them: use the Go workspace of the monorepo (`go.work`), and pin the tags as soon as they exist (`go get github.com/huponx/protogen/go@<tag> github.com/huponx/gocommon@<tag> && make tidy`).

2. **Publish `huponx/actions`**: a release must exist and the floating `v1` tag must point to it (the workflows use `huponx/actions/...@v1`). Other repositories must be allowed to use its workflows:

   ```bash
   gh release list -R huponx/actions --limit 3                     # a release must exist
   gh api repos/huponx/actions/git/ref/tags/v1 --jq .object.sha    # v1 must exist
   # private repo only: share the actions with the other repositories of the owner
   gh api -X PUT repos/huponx/actions/actions/permissions/access -f access_level=user
   ```

3. **Token for `mm-deploy`**: `GITHUB_TOKEN` cannot open PRs in another repository. Pick one:

   ```bash
   # a) PAT (fine-grained, repository huponx/mm-deploy: Contents and Pull requests write)
   gh secret set BOT_TOKEN -R huponx/billing                        # paste the token

   # b) GitHub App installed on mm-deploy (Contents and Pull requests write)
   gh variable set DEPLOY_APP_ID -R huponx/billing --body "<app id>"
   gh secret set DEPLOY_APP_PRIVATE_KEY -R huponx/billing < app-private-key.pem
   ```

   The App takes precedence when `DEPLOY_APP_ID` is set; without it `BOT_TOKEN` is used.

4. **Optional**: Slack notification of deployment PRs (set `slack-channel` in `.github/config/ci.yaml`):

   ```bash
   gh secret set SLACK_WEBHOOK_URL -R huponx/billing
   ```

5. **Workflow permissions** (packages and the staging pre-release need write):

   ```bash
   gh api -X PUT repos/huponx/billing/actions/permissions/workflow \
     -f default_workflow_permissions=write -F can_approve_pull_request_reviews=false
   ```

6. **GHCR packages**: after the first `main` run the packages `billing` and `charts/billing` exist. Link each to the repository (package settings, "Manage Actions access", role Write) and give the ArgoCD clusters pull access (public, or an image pull secret and an OCI repository credential in each ArgoCD). `go-application` must be readable from `oci://ghcr.io/huponx/charts`.

   ```bash
   gh api "/user/packages?package_type=container" --jq '.[].name'   # list the packages (use /orgs/<org>/packages for an org)
   ```

7. **Branch rulesets.** Merge the workflows to `main` first, while `main` is unprotected: status checks only show up in the ruleset picker after they have run once. The check names are `<caller job> / <reusable job>`; confirm them with `gh pr checks <pr>` after the first PR run. Rulesets on a private repo need a paid GitHub plan. Save each JSON as a file (the files are only an input, do not commit them) and apply:

   `main-ruleset.json` (PR required, squash only, the checks of the `pr` flow, no force push or deletion):

   ```json
   {
     "name": "protect main",
     "target": "branch",
     "enforcement": "active",
     "conditions": { "ref_name": { "include": ["~DEFAULT_BRANCH"], "exclude": [] } },
     "rules": [
       { "type": "deletion" },
       { "type": "non_fast_forward" },
       { "type": "pull_request", "parameters": {
           "required_approving_review_count": 0, "dismiss_stale_reviews_on_push": false,
           "require_code_owner_review": false, "require_last_push_approval": false,
           "required_review_thread_resolution": false,
           "allowed_merge_methods": ["squash"] } },
       { "type": "required_status_checks", "parameters": {
           "strict_required_status_checks_policy": true,
           "required_status_checks": [
             { "context": "pr / contract" },
             { "context": "pr / lint-test" },
             { "context": "pr / build / build (billing)" } ] } }
     ],
     "bypass_actors": []
   }
   ```

   `release-ruleset.json` (a merge into `release*` creates a staging pre-release, so it needs a PR with the same checks; merge or squash; no force push or deletion). It applies to every `release*` branch, so create the first one (for example `release`) from `main` before applying it, or push it while the ruleset is not yet active:

   ```json
   {
     "name": "protect release branches",
     "target": "branch",
     "enforcement": "active",
     "conditions": { "ref_name": { "include": ["refs/heads/release*"], "exclude": [] } },
     "rules": [
       { "type": "deletion" },
       { "type": "non_fast_forward" },
       { "type": "pull_request", "parameters": {
           "required_approving_review_count": 0, "dismiss_stale_reviews_on_push": false,
           "require_code_owner_review": false, "require_last_push_approval": false,
           "required_review_thread_resolution": false,
           "allowed_merge_methods": ["merge", "squash"] } },
       { "type": "required_status_checks", "parameters": {
           "strict_required_status_checks_policy": false,
           "required_status_checks": [
             { "context": "pr / contract" },
             { "context": "pr / lint-test" },
             { "context": "pr / build / build (billing)" } ] } }
     ],
     "bypass_actors": []
   }
   ```

   ```bash
   REPO=huponx/billing
   gh api repos/$REPO/rulesets --method POST --input main-ruleset.json
   gh api repos/$REPO/rulesets --method POST --input release-ruleset.json
   gh api repos/$REPO/rulesets --jq '.[] | {id, name, enforcement}'   # verify
   ```

   Or in the UI: Settings > Rules > Rulesets > New ruleset > Import a ruleset. To change one later: `gh api repos/$REPO/rulesets/<id> --method PUT --input main-ruleset.json`.

8. **Database**: run the migrations of `db-migration` up to `V75` *before* the first deployment: `V74` (billing: the `billing_*` tables, the permissions of the `member` role, the role `billing_member_reader`) and `V75` (finance: `finance_transaction_sources`, `finance_transaction_events` and the role `finance_event_reader`; **deploy finance with `V75` before billing**: billing follows the events of Finance). billing reads no table of another service (see *Data ownership*). The database user is the one of identity (`postgres-data-rw-credentials`); no new Secret is needed. Every later release that adds a `V*.sql` needs it applied first.

9. **Identity: the client, the policies and the permissions.**
   - The OAuth client `billing` (confidential, resource `billing`, roles `service_registrar`, `finance_event_reader`, `workspace_directory_reader` (members and names of workspaces), `user_directory` (names of users) and `identity_user_purger` (cleanup of deleted accounts), grants `client_credentials` and `urn:ietf:params:oauth:grant-type:token-exchange`) and the exchange policies are in the `SETUP_CONFIG` of `mm-deploy` `applications/<env>/identity.yaml`. The setup Job only adds policies: switch `setup.enabled` on for one sync, then off again.

     ```json
     {"client":"gatekeeper","audience":"billing","max_depth":1}
     {"client":"billing","audience":"workspace","max_depth":2}
     {"client":"billing","audience":"finance","max_depth":2}
     {"client":"billing","audience":"identity","max_depth":1}
     {"client":"billing","audience":"workspace","max_depth":2}   (same policy: also used with the service token for the directory)
     {"client":"workspace","audience":"billing","max_depth":1}
     ```

     (`max_depth` 2 where the token of gatekeeper already has one actor and the exchange adds this service; `workspace -> billing` is the guard that refuses leaving a workspace while bills are owned, and the client `workspace` holds the role `billing_member_reader`.)
   - Its secret is the Secret `billing-client` (key `secret`), created with the others by `make identity-secrets` in `mm-ansible` (`k8s_secrets`), and mounted as `BILLING_CLIENT_SECRET`. The Redis Secret `redis-local-credentials` and `postgres-data-rw-credentials` already exist.
   - At start billing registers its permissions (`billing:bill:read`, `billing:bill:write`, `billing:template:write`, `billing:member:read`) with identity; `V74` gives the first three to the role `member`. Until identity has them the pod is not ready.
   - `bill` stays the name of the web app (reserved in identity); the service, the permissions and the audience are `billing`.

10. **TLS and courier**:
    - the certificate of the gRPC port is `mm-deploy/infra-services/<env>/certificates/billing.yaml` (cert-manager writes the Secret `billing-grpc-tls`; apply it before the first sync);
    - notifications go through courier: `system:serviceaccount:application:billing` is in `COURIER_AUTH_ALLOWED` in `applications/<env>/courier.yaml`, and **courier is deployed first** (its catalog must know `bill.due_soon`, `bill.due_today`, `bill.overdue`, `bill.partially_paid`, `bill.assigned`, `bill.payment_review`, `bill.payment_voided` and `bill.payment_failed`);
    - `BILLING_WEB_ORIGIN` is the origin of the bill app (links of the notifications are `<origin>/w/<workspace>/bills/<bill>`).

11. **`mm-deploy`**:

    ```bash
    gh repo edit huponx/mm-deploy --enable-auto-merge --delete-branch-on-merge
    gh label create automerge -R huponx/mm-deploy --color 0E8A16 --description "Merge automatically when checks pass" || true
    ```

    - required checks on `main`: `ci`, `diff`, `cve`, `pr-title`;
    - `applications/<env>/billing.yaml` exists with the placeholder `targetRevision: "0.0.0"`: set it to the version published by the first run of the `main` flow (later versions come from the deployment PRs); check `BILLING_ISSUER`, the workspace, finance and identity addresses and the database settings. Do not touch `bill.yaml` and `charts/bill`: they are the web app.

12. **workspace, gatekeeper and the web app**: `applications/<env>/workspace.yaml` already sets `WORKSPACE_BILLING_ADDR`, `_INSECURE` and `_AUDIENCE` (without the address the leave guard is off); the routes `/api/billing/...` and the upstream `billing` are part of the gatekeeper release (`gatekeeper/routes.yaml`, rebuild `descriptors.binpb` with `make descriptors`). Release order: `db-migration`, `courier`, `finance`, `billing`, `workspace`, `gatekeeper`, then the `bill` web app.

13. **Environments**: staging is `enabled: false` in `.github/config/ci.yaml`; remove that line once its ArgoCD and `applications/staging` exist. For production add `reviewers` and keep `automerge` off.

14. **Verify**:

    ```bash
    gh secret list -R huponx/billing && gh variable list -R huponx/billing
    gh run list -R huponx/billing --workflow main.yml --limit 1       # after a merge into main
    gh pr list -R huponx/mm-deploy --label automerge                  # the dev deployment PR
    kubectl -n application get pods -l app.kubernetes.io/name=billing  # ready once the permissions are registered
    ```

## Layout

- `cmd/billing` - wiring (JWT auth, permission sync, workspace and Finance clients with token exchange, the directory and identity clients with the service token, the worker hook).
- `internal/store` - all SQL and rules (bills, payments, adjustments, templates, Finance state, reports).
- `internal/status` - the derived status and the tabs.
- `internal/service` - the gRPC implementation, `Permissions`, `Reasons`.
- `internal/worker` - the background loops (generation, notifications, Finance poll and reconciliation, owner-left transfer, purge of deleted accounts).
- `internal/notify` - the notifier (switches, claim, courier) the service and the worker share.
- `internal/live` - the realtime message and topic the service and the worker publish.

## Tests

`BILLING_TEST_POSTGRES_URL=postgres://postgres:postgres@localhost:5432/billing?sslmode=disable go test -race ./...` (the tests make up users and workspaces as ids and use `workspaceclient.FakeDirectory`, `identityclient.Fake` and the fake Finance, so they need only the `billing_*` tables: V74 and
V75; the database tests delete the billing rows of the workspaces they made; `BILLING_TEST_REDIS_URL` enables the realtime
test). Finance is `gocommon/financeclient.Fake` (slow, failing, lost-answer and restored transactions).

# Core Tally (`github.com/fletchhq/tally`)

The root module is stdlib-only and holds the domain model, catalog DSL, subscription state machine, entitlements, credits ledger, HTTP middleware, and service orchestration. Its exported surface is frozen by `testdata/api_freeze.txt` and enforced by `TestAPIFreeze`.

## Money

All currency amounts use integer minor units through `tally.Money`:

```go
type Money struct {
	Amount   int64
	Currency string
}
```

Constructors:

- `tally.USD(cents int64)`
- `tally.EUR(cents int64)`
- `tally.GBP(pence int64)`
- `tally.NewMoney(amount int64, currency string)`

Never convert prices to `float64`. Keep amounts as minor-unit integers from catalog definition through refunds and credit entries.

## Polymorphic billables

Any entity in your app can own subscriptions, invoices, and credits (users, organizations, workspaces, projects).

A billable is addressed by `tally.BillableRef{Type, ID string}`:

- `tally.Ref(typ, id)` builds a reference.
- `tally.ParseBillableRef(s)` parses a serialized reference back into a `BillableRef`.

Domain models implement `tally.Billable`:

```go
type Billable interface {
	BillableRef() BillableRef
	BillingEmail() string
	BillingName() string
}
```

Models can optionally implement `tally.BillingLocaler` (preferred locale) and `tally.BillingAddresser` (billing address).

Register each billable kind with `tally.WithKinds(...)`:

```go
tally.Kind("org", resolveOrg,
	tally.Authorize(canManageOrgBilling),
	tally.Eligible(orgEligibleForBilling),
)
```

`Authorize` enforces access checks for portal and service operations. `Eligible` gates whether a billable is allowed to start or change billing state.

## Catalog DSL

Declare plans and add-ons in Go with `tally.NewCatalog(...)` (panics on invalid definitions) or `tally.BuildCatalog(...)` (returns an error).

```go
cat, err := tally.BuildCatalog(
	tally.Plan("starter", "Starter",
		tally.Description("For solo builders."),
		tally.TrialDays(14),
		tally.Features("exports"),
		tally.Limit("projects", 3),
		tally.Monthly(tally.USD(1500), tally.Version(1)),
		tally.Yearly(tally.USD(15000), tally.Version(1)),
	),
	tally.Plan("pro", "Pro",
		tally.Description("For growing teams."),
		tally.Popular(),
		tally.Features("exports", "sso", "audit_log"),
		tally.Limit("projects", 50),
		tally.Monthly(tally.USD(2900), tally.PerSeat(), tally.MinSeats(1), tally.MaxSeats(100), tally.Version(1)),
		tally.Yearly(tally.USD(29000), tally.PerSeat(), tally.MinSeats(1), tally.MaxSeats(100), tally.Version(1)),
	),
	tally.Addon("tokens", "Extra Tokens",
		tally.Hidden(),
		tally.Metered("api_tokens", tally.PerUnit(tally.USD(1)), tally.Meter("API Tokens")),
	),
)
```

Catalog primitives:

| Function | Purpose |
| --- | --- |
| `Plan(key, name, ...)` | Defines a primary subscription plan |
| `Addon(key, name, ...)` | Defines an attachable add-on |
| `Monthly(m, ...)` / `Yearly(m, ...)` | Recurring price in minor units |
| `PerSeat()`, `MinSeats(n)`, `MaxSeats(n)` | Seat-based quantity bounds |
| `TrialDays(n)` | Trial period length |
| `Features(names...)` | Boolean feature flags granted by the plan |
| `Limit(key, v)` | Numeric quota granted by the plan |
| `Description(s)` | Short plan description shown in UI |
| `Popular()` / `Hidden()` | Highlights a plan or omits it from public pickers |
| `Metered(meterKey, PerUnit(m), Meter(name))` | Usage-based metered pricing (see `docs/meters-and-credits.md`) |
| `Version(v)` | Emits immutable lookup keys like `pro.monthly.v1` so existing subscribers stay grandfathered when you publish `v2` |

Sync your catalog to the active provider with `svc.SyncCatalog(ctx, tally.SyncOptions{DryRun: true})` to preview changes before applying them with `DryRun: false`.

## Service setup and methods

Construct a service with `tally.New(provider, store, opts...)`:

| Option | Effect |
| --- | --- |
| `WithCatalog(cat)` | Attaches the plan/add-on catalog |
| `WithKinds(kinds...)` | Registers polymorphic `Billable` kinds |
| `WithDispatcher(d)` | Offloads webhook processing to a background queue (e.g. `tally/quiver`) |
| `WithListener(l)` | Receives domain events (subscription changes, credit events, etc.) |
| `WithClock(c)` | Overrides wall-clock time (used with `tallytest.Clock`) |
| `WithPastDuePolicy(p)` | Controls entitlement behavior while `past_due` |
| `WithExemptCheck(fn)` | Marks specific billables exempt from subscription/feature gates |
| `WithMaxRefundAmount(m)` | Caps single refund operations |
| `WithLowBalanceThreshold(n)` | Emits `CreditsLowBalance` when a debit crosses below threshold |

### Service API groups

- **Checkout & portal:** `Checkout`, `Portal`, `SyncCheckout`
- **Subscription lifecycle:** `Subscribe`, `Swap`, `PreviewSwap`, `UpdateQuantity`, `IncrementQuantity`, `DecrementQuantity`, `Cancel`, `CancelNow`, `Resume`, `Pause`, `Unpause`, `StartGenericTrial`
- **Sync & catalog:** `SyncSubscription`, `Reconcile`, `SyncCatalog`
- **Usage metering:** `ReportUsage`, `DrainUsage`, `UsageSummary`
- **Invoices & payment methods:** `Invoices`, `DefaultPaymentMethod`
- **Webhooks:** `WebhookHandler`, `ProcessWebhookEvent`, `ReplayWebhookEvent`
- **Entitlements & UI state:** `Banner`, `Can`, `Limit`, `ActiveSubscriptions`
- **Admin actions:** `GrantComp`, `ExtendTrial`, `Refund`
- **Credits ledger:** `GrantCredits`, `DebitCredits`, `CreditBalance`, `CreditLedger`

## State machine, past-due policy, and banners

Subscriptions use eight canonical `tally.Status` values:

`incomplete`, `incomplete_expired`, `trialing`, `active`, `past_due`, `unpaid`, `canceled`, `paused`.

State transitions go through pure transition functions:

- `tally.Apply(prev, next)` reconciles subscription state updates.
- `tally.ApplyInvoice(prev, next, at)` folds invoice outcomes into subscription state.

Configure grace behavior for `past_due` subscriptions via `tally.WithPastDuePolicy(...)`:

- `tally.PastDueAllow` — keep access open while past due.
- `tally.PastDueBlock` — revoke access immediately when past due.
- `tally.PastDueAllowFor(d)` — allow access for duration `d` after entering `past_due`, then block.

`svc.Banner(ctx, ref)` returns a single prioritized banner state in one of four tones:

| Constant | Meaning |
| --- | --- |
| `BannerTrialing` | Active trial notice |
| `BannerPastDue` | Payment failed; action needed |
| `BannerActionRequired` | SCA / 3DS authentication required (`ActionRequired` carries the provider redirect) |
| `BannerGracePeriod` | Canceled at period end; access remains until period closes |

## Entitlements and HTTP middleware

Check entitlements directly in Go:

- `svc.Can(ctx, ref, feature)` — boolean feature check across active subscriptions (respecting `WithPastDuePolicy` and `WithExemptCheck`).
- `svc.Limit(ctx, ref, key)` — numeric quota lookup for the billable's active plan(s).

Enforce entitlements on `http.Handler` routes with standard `func(http.Handler) http.Handler` middleware:

```go
tally.RequireSubscription(svc, refFromReq, onDeny)
tally.RequirePlan(svc, refFromReq, "pro", onDeny)
tally.RequireFeature(svc, refFromReq, "sso", onDeny)
```

`refFromReq` extracts the `tally.BillableRef` from `*http.Request`; `onDeny` writes your HTTP denial response or redirect.

## Persistence (`github.com/fletchhq/tally/nock`)

`tally/nock` implements both `tally.Store` and `tally.CreditStore` on SQLite and Postgres:

```go
tables := tallynock.Tables()            // register with your Nock schema
migrations, err := tallynock.Migrations(dialect)
err = tallynock.EnsureSchema(ctx, db)   // create/verify tables directly
store := tallynock.NewStore(db)
```

Credit debits via `RecordCreditDebit` are atomic and overdraw-proof: SQLite runs inside `BEGIN IMMEDIATE` and Postgres acquires a transaction-scoped advisory lock.

## Background jobs (`github.com/fletchhq/tally/quiver`)

`tally/quiver` connects Tally to Quiver queues for transactional webhook processing and periodic maintenance:

```go
svc := tally.New(provider, store,
	tally.WithDispatcher(tallyquiver.Dispatcher(q)),
)
tallyquiver.Register(q, svc)
err := tallyquiver.Schedule(q, svc,
	tallyquiver.ReconcileOn(reconcileSpec),
	tallyquiver.DrainUsageOn(drainSpec),
	tallyquiver.ReconcileLookback(24*time.Hour),
)
```

`quiver.Dispatcher` enqueues webhook jobs transactionally with `quiver.EnqueueTx` and deduplicates deliveries with `quiver.Unique`.

## Testing (`github.com/fletchhq/tally/tallytest`)

`tallytest` is stdlib-only and ships test doubles plus contract suites:

| Export | Use |
| --- | --- |
| `FakeProvider` | In-memory provider double for deterministic tests |
| `Clock` | Controllable clock passed to `tally.WithClock` |
| `MemoryStore` | In-memory `Store` and `CreditStore` |
| `SignedRequest` | Builds signed webhook HTTP requests for handler tests |
| `RunProviderContract` | Verifies any `tally.Provider` implementation against Tally invariants |
| `RunStoreContract` | Verifies any `tally.Store` implementation against Tally invariants |

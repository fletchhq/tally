# Meters and Credits

Tally supports two consumption models: post-paid **usage metering** reported to a billing provider, and pre-paid **credits** tracked in an atomic local ledger.

## Usage metering

### Declaring metered prices

Attach metered pricing to a plan or add-on with `tally.Metered`:

```go
tally.Addon("compute", "Compute Minutes",
	tally.Metered("compute_minutes", tally.PerUnit(tally.USD(2)), tally.Meter("Compute Minutes")),
)
```

`meterKey` identifies the meter in your code, `PerUnit(m)` sets the minor-unit rate, and `Meter(name)` sets the display name synced to the provider.

### Reporting, draining, and summarizing usage

`tally.Service` exposes three metering methods:

- `svc.ReportUsage(...)` records a usage event locally for a billable and meter key.
- `svc.DrainUsage(...)` flushes buffered usage events to the billing provider.
- `svc.UsageSummary(...)` returns aggregated usage for display in the portal or your app.

Schedule automatic drains with `tally/quiver`:

```go
err := tallyquiver.Schedule(q, svc,
	tallyquiver.ReconcileOn(reconcileSpec),
	tallyquiver.DrainUsageOn(drainSpec),
	tallyquiver.ReconcileLookback(24*time.Hour),
)
```

### Stripe flexible billing behavior

When using `tally/stripe`:

- Meters sync to `/v1/billing/meters` and drained events post to `/v1/billing/meter_events`. Legacy usage records (removed in Stripe `2025-03-31.basil`) are never used.
- Swapping a metered subscription item under `BillingMode: "flexible"` adds the new item and deletes the old item without passing `clear_usage`.

## Prepaid credits ledger

Use the credits ledger for AI tokens, API call packs, prepaid wallets, or promotional balances that must never go negative.

### Core types and store interface

- `tally.CreditStore` — persistence interface for credit grants, debits, balances, and ledger queries (implemented by `tally/nock` and `tallytest.MemoryStore`).
- `tally.CreditEntry` — immutable ledger entry.
- `tally.CreditGrantParams` — input parameters for `svc.GrantCredits`.
- `tally.CreditDebitParams` — input parameters for `svc.DebitCredits`.
- `tally.ErrInsufficientCredits` — sentinel error returned when a debit exceeds available balance.
- `tally.AvailableCredits(entries, asOf)` — pure helper computing available non-expired credits at time `asOf`.

### Service operations

| Method | Purpose |
| --- | --- |
| `svc.GrantCredits(ctx, ref, params)` | Appends a credit grant to the ledger |
| `svc.DebitCredits(ctx, ref, params)` | Atomically checks balance and appends a debit; returns `tally.ErrInsufficientCredits` on shortfall |
| `svc.CreditBalance(ctx, ref)` | Returns current available balance |
| `svc.CreditLedger(ctx, ref, page)` | Lists historical credit entries |

### Atomic overdraw protection in Nock

`tally/nock` implements `RecordCreditDebit` with database-level serialization so concurrent requests cannot double-spend a balance:

- **SQLite:** executes inside a `BEGIN IMMEDIATE` transaction.
- **Postgres:** acquires a transaction-scoped advisory lock for the billable before checking balance and inserting the debit.

### Events and low-balance alerts

Attach a listener with `tally.WithListener(...)` to react to credit activity:

- `tally.CreditsGranted`
- `tally.CreditsDebited`
- `tally.CreditsLowBalance` (emitted when a debit brings the balance below the threshold configured via `tally.WithLowBalanceThreshold`)

### Admin grants in Sight

When your store implements `tally.CreditStore`, `tally/sight` automatically registers the `tally:grant-credits` action so authorized operators can issue credits from the admin panel with audit logging.

# Tally

`github.com/fletchhq/tally` is a Go billing toolkit for Fletch apps and standalone Go services. It targets Go 1.27 with `CGO_ENABLED=0` and ships as eight independent Go modules.

## Modules

| Module | Dependencies | Role |
| --- | --- | --- |
| `github.com/fletchhq/tally` | Go stdlib | Money, polymorphic billables, catalog DSL, subscription state machine, entitlements, credits ledger, HTTP middleware, and `tally/tallytest` contract suites |
| `github.com/fletchhq/tally/stripe` | stdlib + `tally` | Pure-Go Stripe provider (`2025-11-17.clover`, flexible billing, meters, Checkout, Billing Portal, webhooks); zero `stripe-go` |
| `github.com/fletchhq/tally/paddle` | stdlib + `tally` | Pure-Go Paddle Billing v2 Merchant-of-Record provider (tax-inclusive invoices, hosted checkout, pause/unpause, webhooks) |
| `github.com/fletchhq/tally/nock` | `tally` + `nock` | SQLite and Postgres `tally.Store` and `tally.CreditStore` with atomic credit debits |
| `github.com/fletchhq/tally/quiver` | `tally` + `quiver` | Transactional webhook dispatch (`EnqueueTx` + `Unique`), worker registration, and scheduled reconcile / usage drain |
| `github.com/fletchhq/tally/portal` | `tally` + Fletch UI | Customer billing portal with PCI SAQ A guard, nonce CSP, `@alpinejs/csp`, and progressive `<form>` fallback |
| `github.com/fletchhq/tally/sight` | `tally` + `sight` | Local-only admin billing dashboard, resources, and capability-gated RBAC actions (`PluginID() == "tally"`) |
| `github.com/fletchhq/tally/examples/saas` | all modules | Runnable SaaS app plus `swap_test.go` proving a Stripe to Paddle config swap with portal and Sight unchanged |

## Quick start

Wire a catalog, billable kinds, a store, and a provider into `tally.New`, then attach `quiver`, `portal`, `sight`, and HTTP middleware:

```go
catalog := tally.NewCatalog(
	tally.Plan("pro", "Pro",
		tally.Description("Team workspaces and metered usage."),
		tally.Popular(),
		tally.TrialDays(14),
		tally.Features("sso", "audit_log"),
		tally.Limit("seats", 25),
		tally.Monthly(tally.USD(2900), tally.PerSeat(), tally.MinSeats(1), tally.MaxSeats(25), tally.Version(1)),
		tally.Yearly(tally.USD(29000), tally.PerSeat(), tally.MinSeats(1), tally.MaxSeats(25), tally.Version(1)),
	),
)

store := tallynock.NewStore(db)
client := stripe.New(os.Getenv("STRIPE_SECRET_KEY"))
provider := stripe.NewProvider(client, os.Getenv("STRIPE_WEBHOOK_SECRET"))

svc := tally.New(provider, store,
	tally.WithCatalog(catalog),
	tally.WithKinds(
		tally.Kind("org", resolveOrg,
			tally.Authorize(canManageOrgBilling),
			tally.Eligible(orgEligibleForBilling),
		),
	),
	tally.WithDispatcher(tallyquiver.Dispatcher(queue)),
	tally.WithPastDuePolicy(tally.PastDueAllowFor(7*24*time.Hour)),
)

tallyquiver.Register(queue, svc)
```

Protect HTTP routes with plain `func(http.Handler) http.Handler` middleware:

```go
mux.Handle("/app/", tally.RequireSubscription(svc, refFromReq, onDeny)(appHandler))
mux.Handle("/app/audit", tally.RequireFeature(svc, refFromReq, "audit_log", onDeny)(auditHandler))
mux.Handle("/webhooks/billing", svc.WebhookHandler())
```

## Core guarantees

- **Integer minor units only.** `tally.Money` stores `Amount int64` and `Currency string` (`USD(2900)` is `$29.00`). No floating-point math exists anywhere in the toolkit.
- **Frozen core API.** `github.com/fletchhq/tally` stays stdlib-only and is guarded against accidental breaking changes by `testdata/api_freeze.txt` and `TestAPIFreeze`.
- **PCI SAQ A by construction.** `tally/portal` renders zero inline card, expiry, or CVV inputs and loads zero Stripe.js or Paddle.js scripts. Card entry always happens on the provider's hosted page.
- **Provider swap without UI rewrites.** Switching between Stripe and Paddle is a provider configuration change. `examples/saas/swap_test.go` verifies that the portal and Sight admin plugin run unchanged across both providers.
- **Local-only admin reads.** The Sight dashboard and resource tables read from the local Nock projection and make zero provider API calls on page load.

## Testing

`github.com/fletchhq/tally/tallytest` is stdlib-only and provides `FakeProvider`, `Clock`, `MemoryStore`, `SignedRequest`, `RunProviderContract`, and `RunStoreContract`. Use `FakeProvider` and `MemoryStore` for fast unit tests, and run the contract suites against custom providers or stores.

## Documentation

- [Core Tally (`docs/tally.md`)](docs/tally.md) — money, billables, catalog DSL, state machine, entitlements, Nock, Quiver, and `tallytest`
- [Stripe Provider (`docs/stripe.md`)](docs/stripe.md) — flexible billing, meters, checkout, portal, webhooks, and `Client.Do`
- [Paddle Provider (`docs/paddle.md`)](docs/paddle.md) — Merchant-of-Record tax handling, hosted checkout, pause/unpause, refunds, and webhooks
- [Customer Billing Portal (`docs/portal.md`)](docs/portal.md) — modes, theming, button hierarchy, banners, plan picker, CSP, and PCI SAQ A rules
- [Sight Admin Plugin (`docs/sight-plugin.md`)](docs/sight-plugin.md) — local dashboard KPIs, resources, lenses, and capability-gated RBAC actions
- [Meters and Credits (`docs/meters-and-credits.md`)](docs/meters-and-credits.md) — usage reporting, scheduled drains, credit ledger, atomic debits, and low-balance events
- [Runnable Example (`examples/saas/`)](examples/saas/README.md) — end-to-end SaaS app and Stripe/Paddle swap test
- [Embedded Agent Skill (`skills/tally/SKILL.md`)](skills/tally/SKILL.md) — concise agent router and invariants

## Development

```sh
for m in . stripe paddle nock quiver portal sight examples/saas; do
  (cd "$m" && GOWORK=off CGO_ENABLED=0 go test -race ./...)
done
scripts/lint.sh   # golangci-lint v2.15.0
```

Set `FLETCH_TEST_POSTGRES_URL` (an admin URL) to run the `nock` store contract on Postgres as well as SQLite.

## Docs & agent skills

When `github.com/fletchhq/tally` is in a Fletch app's `go.mod`, `fletch ax sync` and `fletch docs` automatically discover and sync its `docs/` and `skills/`.

## License

MIT or Apache-2.0, at your option. See `LICENSE-MIT` and `LICENSE-APACHE`.

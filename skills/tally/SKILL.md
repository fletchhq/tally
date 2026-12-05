---
name: tally
description: Read when building, modifying, or debugging billing, subscriptions, webhooks, meters, credits, the customer portal, or the Sight billing plugin with github.com/fletchhq/tally.
---

# Tally

Billing toolkit (`go 1.27`, `CGO_ENABLED=0`) split into eight modules under `github.com/fletchhq/tally`.

## Route to docs

| Task | Read |
| --- | --- |
| Money, billables, catalog DSL, state machine, entitlements, Nock, Quiver, `tallytest` | `docs/tally.md` |
| Stripe provider (`2025-11-17.clover`, flexible billing, meters, webhooks, `Client.Do`) | `docs/stripe.md` |
| Paddle Billing v2 MoR provider (tax-inclusive invoices, hosted checkout, pause, webhooks) | `docs/paddle.md` |
| Customer billing portal (modes, theming, CSP, PCI SAQ A rules) | `docs/portal.md` |
| Sight admin plugin (local KPIs, resources, lenses, RBAC actions) | `docs/sight-plugin.md` |
| Usage metering and atomic prepaid credits ledger | `docs/meters-and-credits.md` |
| End-to-end wiring and Stripe/Paddle config swap | `examples/saas/` |

## Hard rules

- **Minor units only:** use `tally.Money` (`USD`, `EUR`, `GBP`, `NewMoney`). Never use floats for money.
- **Stdlib-only core & frozen API:** keep `github.com/fletchhq/tally` free of external deps and passing `TestAPIFreeze` (`testdata/api_freeze.txt`).
- **No provider SDKs:** `tally/stripe` (zero `stripe-go`) and `tally/paddle` depend only on stdlib + `tally`. Clients must redact keys in `String()` and refuse redirects.
- **Stripe flexible billing:** use `/v1/billing/meters`, `/v1/billing/meter_events`, and `/v1/invoices/create_preview`. On metered swaps, add new item and delete old item; never send `clear_usage` or legacy usage records.
- **Paddle MoR taxes:** treat `Invoice.Total` as tax-inclusive grand total; read breakdowns from `Provider.InvoiceDetail`. Never add app-side tax on top.
- **PCI SAQ A:** `tally/portal` must have zero inline card/expiry/CVV fields and zero Stripe.js/Paddle.js scripts. Hosted provider redirects must be outlined secondary buttons with `↗`; reserve filled primary accent for in-app state changes.
- **Strict portal security:** per-request nonce CSP, `@alpinejs/csp` (`Alpine.data(...)`), progressive HTML `<form>` fallback, fail-closed `Authorize` and CSRF.
- **Local-only Sight reads:** `tally/sight` dashboard and resource pages must query local Nock projections with zero provider API calls on page load. Gate Refund, Pause, and Grant credits by provider/store capability.
- **Atomic credits & idempotent webhooks:** debit credits through `RecordCreditDebit` (serialized on SQLite `BEGIN IMMEDIATE` and Postgres advisory xact lock); dispatch webhooks via `quiver.Dispatcher` (`EnqueueTx` + `Unique`).
- **Provider scope:** do not build Lemon Squeezy (shutting down 2027-03-31); Polar is demand-gated.

## Done when

- [ ] All amounts use `tally.Money` minor units with zero float arithmetic.
- [ ] `go test -race ./...` passes with `CGO_ENABLED=0`, including `TestAPIFreeze`, contract tests (`tallytest`), and the portal PCI guard test.
- [ ] Provider changes preserve Stripe/Paddle swap parity (`examples/saas/swap_test.go`).
- [ ] Portal changes keep nonce CSP, `@alpinejs/csp`, progressive `<form>` fallback, and fail-closed `Authorize`/CSRF intact.
- [ ] Sight changes make zero provider calls on page load and enforce RBAC + capability gating.
- [ ] Zero AI attribution in code, docs, or commits.

# tally

Fletch's unified billing toolkit: Cashier (subscriptions, invoices, meters, and entitlements), Spark (self-serve customer billing portal), and the Sight plugin (operator billing dashboard: KPIs, customers, subscriptions, audited actions). Pure Go, `CGO_ENABLED=0`, stdlib-only, usable with or without [Fletch](https://github.com/fletchhq/fletch).

The first piece is the Stripe client, extracted from Fletch's `billing/stripe`:

```go
import "github.com/fletchhq/tally/stripe"

c := stripe.New(os.Getenv("STRIPE_SECRET_KEY"))
s, err := c.CreateCheckoutSession(ctx, stripe.CheckoutParams{
	Mode:       "subscription",
	SuccessURL: "https://app.example.com/success",
	CancelURL:  "https://app.example.com/billing",
	LineItems:  []stripe.LineItem{{Price: "price_123", Quantity: 1}},
})

mux.Handle("POST /stripe/webhook", stripe.Webhook(secret, handleEvent))
```

## Modules

| Module | Purpose |
| --- | --- |
| `github.com/fletchhq/tally` | The billing engine: catalog, subscriptions, entitlements, webhooks, metered usage, prepaid credits ledger; `tallytest` fakes and contracts. Stdlib-only; its API is frozen by `testdata/api_freeze.txt` |
| `github.com/fletchhq/tally/stripe` | Stripe driver: flexible billing, Checkout, Billing Portal, meters, signed webhooks |
| `github.com/fletchhq/tally/paddle` | Paddle Billing v2 (merchant of record) driver |
| `github.com/fletchhq/tally/nock` | `tally.Store` and `tally.CreditStore` on SQLite and Postgres with Fletch's Nock |
| `github.com/fletchhq/tally/quiver` | Background webhook processing with Fletch's Quiver |
| `github.com/fletchhq/tally/portal` | Self-serve customer billing portal |
| `github.com/fletchhq/tally/sight` | Sight admin plugin: KPIs and audited billing actions |
| `github.com/fletchhq/tally/examples/saas` | A runnable app wiring all of it, and the Stripe/Paddle Swap Test |

The root module and the provider drivers have zero third-party dependencies. See [docs/stripe.md](docs/stripe.md), [examples/saas](examples/saas/README.md), and [skills/tally/SKILL.md](skills/tally/SKILL.md).

## Development

```sh
for m in . stripe paddle nock quiver portal sight examples/saas; do
  (cd $m && GOWORK=off CGO_ENABLED=0 go test -race ./...)
done
scripts/lint.sh   # golangci-lint v2.15.0
```

Set `FLETCH_TEST_POSTGRES_URL` (an admin URL) to run the `nock` store contract on Postgres as well as SQLite.

## Docs & agent skills

When `github.com/fletchhq/tally` is in a Fletch app's `go.mod`, `fletch ax sync` and `fletch docs` automatically discover and sync its `docs/` and `skills/`.

## License

MIT or Apache-2.0, at your option. See `LICENSE-MIT` and `LICENSE-APACHE`.

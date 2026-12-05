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
| `github.com/fletchhq/tally` | Root module; home of Cashier, Spark, and Sight as they land |
| `github.com/fletchhq/tally/stripe` | Stripe client: Checkout, Billing Portal, signed webhooks, idempotency keys |

Each module is standalone with zero third-party dependencies. See [docs/stripe.md](docs/stripe.md) and [skills/tally/SKILL.md](skills/tally/SKILL.md).

## Development

```sh
GOWORK=off CGO_ENABLED=0 go test -race ./...
(cd stripe && GOWORK=off CGO_ENABLED=0 go test -race ./...)
scripts/lint.sh   # golangci-lint v2.15.0
```

## Docs & agent skills

When `github.com/fletchhq/tally` is in a Fletch app's `go.mod`, `fletch ax sync` and `fletch docs` automatically discover and sync its `docs/` and `skills/`.

## License

MIT or Apache-2.0, at your option. See `LICENSE-MIT` and `LICENSE-APACHE`.

# Paddle Provider (`github.com/fletchhq/tally/paddle`)

`github.com/fletchhq/tally/paddle` implements Paddle Billing v2 as a Merchant-of-Record (MoR) provider. It depends only on the Go standard library and `github.com/fletchhq/tally`.

## Setup and sandbox mode

```go
client := paddle.New(
	os.Getenv("PADDLE_API_KEY"),
	paddle.Sandbox(), // omit in production (DefaultBaseURL = "https://api.paddle.com")
)

provider := paddle.NewProvider(
	client,
	os.Getenv("PADDLE_WEBHOOK_SECRET"),
	paddle.WithCheckoutURL(checkoutURL),
	paddle.WithVerifyOptions(verifyOpts),
)
```

Like the Stripe client, `paddle.Client`:

- Redacts the API key in `String()`.
- Refuses HTTP redirects so credentials never leak across hosts.

## Merchant-of-Record tax handling

Because Paddle acts as Merchant of Record, Paddle calculates, collects, and remits VAT and sales tax on every transaction. Tally surfaces those figures explicitly:

- `Invoice.Total` holds the **tax-inclusive grand total** in integer minor units.
- `Provider.InvoiceDetail` exposes the full breakdown: subtotal, discount, tax, grand total, and per-rate tax lines.
- Hosted invoice PDFs are fetched via `/transactions/{id}/invoice`.

Do not add your own tax calculation on top of `Invoice.Total`.

## Hosted checkout and payment updates

- **Checkout** returns Paddle's hosted `checkout.url`. Tally's portal renders this as an outlined secondary redirect button and never loads Paddle.js inline (keeping your app within PCI SAQ A).
- **Payment method updates** use Paddle's hosted `PaymentMethodUpdate` flow so card and payment details stay off your origin.

## Pause, unpause, and partial refunds

- `PauseSubscription` and `UnpauseSubscription` map directly to Paddle's pause lifecycle and preserve scheduled cancellations rather than silently dropping them.
- Partial refunds account for discounts on a pre-tax basis so refunded minor units stay aligned with Paddle's MoR ledger.

## Webhooks

Paddle signs webhooks with the `Paddle-Signature` header formatted as `ts=<unix>;h1=<hex>`, computed as HMAC-SHA256 over `<ts>:<rawBody>`.

Verification enforces:

- A 5-minute replay window around `ts`.
- Secret rotation (multiple active secrets supported via `WithVerifyOptions`).
- A 1 MiB request body cap.

Mount `svc.WebhookHandler()` on your webhook route and pair it with `tally/quiver` for transactional, deduplicated processing.

## Other MoR providers

- **Lemon Squeezy** is intentionally not built (shutting down 2027-03-31).
- **Polar** is demand-gated and not included in the current release.

## Swapping with Stripe

Because `tally/portal` and `tally/sight` talk only to `tally.Service`, moving between Paddle and Stripe is a provider configuration change. See `examples/saas/swap_test.go` for the automated swap test.

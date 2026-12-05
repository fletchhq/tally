# Stripe Provider (`github.com/fletchhq/tally/stripe`)

`github.com/fletchhq/tally/stripe` is a pure-Go Stripe provider depending only on the Go standard library and `github.com/fletchhq/tally`. It does not import `stripe-go`.

## Defaults and security behavior

| Constant | Value |
| --- | --- |
| `DefaultAPIVersion` | `"2025-11-17.clover"` |
| `DefaultBaseURL` | `"https://api.stripe.com"` |
| `DefaultTolerance` | `5 * time.Minute` |
| `MaxWebhookBody` | `1 << 20` (1 MiB) |

The HTTP client created by `stripe.New`:

- Redacts the secret key in `String()` so logs and `%v` formatting never leak credentials.
- Refuses HTTP redirects so API keys are never forwarded to another host.

## Setup

```go
client := stripe.New(
	os.Getenv("STRIPE_SECRET_KEY"),
	stripe.BaseURL(stripe.DefaultBaseURL),
	stripe.APIVersion(stripe.DefaultAPIVersion),
	stripe.HTTPClient(customHTTPClient),
)

provider := stripe.NewProvider(client, os.Getenv("STRIPE_WEBHOOK_SECRET"))
```

Pass `provider` directly to `tally.New(provider, store, ...)`.

## Flexible billing and metering

The provider targets Stripe's flexible billing model (`BillingMode: "flexible"`), matching `2025-11-17.clover`:

- **Metered plan swaps** add the new subscription item and delete the old item. Tally never sends `clear_usage`.
- **Swap previews** call `/v1/invoices/create_preview`.
- **Usage metering** uses `/v1/billing/meters` and `/v1/billing/meter_events`. Stripe removed legacy subscription item usage records in `2025-03-31.basil`; Tally does not call those endpoints.

## Supported capabilities

- **Checkout:** `CheckoutParams` supports recurring plans, seats, `CustomUnitAmount` (pay-what-you-want), `TaxIDCollection`, and `Discounts`.
- **Billing Portal:** `CreatePortalSession` opens Stripe's hosted customer portal for card updates and billing details.
- **Subscriptions:** create, swap, preview swap, seat quantity updates, cancel at period end or immediately, resume, pause/unpause, and sync.
- **Invoices:** list invoices and surface Stripe's hosted invoice PDFs.
- **Refunds:** full and partial refunds in integer minor units.
- **Catalog sync:** syncs `tally.Catalog` plans, add-ons, and versioned prices to Stripe Products and Prices (`svc.SyncCatalog`).

## Webhooks

Wire `svc.WebhookHandler()` directly into your HTTP router when using `tally.Service`. For standalone verification or custom handlers, the package exports:

- `stripe.Webhook(secret, fn)` — `http.Handler` that enforces `MaxWebhookBody`, verifies signatures, and invokes `fn`.
- `stripe.VerifySignature` — validates the `Stripe-Signature` header within `DefaultTolerance` (5 minutes).
- `stripe.ConstructEvent` — verifies and decodes a Stripe event payload.
- `stripe.SignPayload` — generates valid `Stripe-Signature` headers in tests.

Always route webhooks through `tally/quiver` (or an async dispatcher) in production so Stripe receives a fast `2xx` response and retries remain idempotent.

## Escape hatch (`Client.Do` + `NewForm`)

When you need a Stripe endpoint outside Tally's provider interface, call it directly through the configured client:

```go
form := stripe.NewForm()
form.Set("customer", customerID)
err := client.Do(ctx, http.MethodPost, "/v1/customer_sessions", form, &out)
```

`Client.Do` applies the configured API version, authentication header, redirect refusal, and error decoding.

## Swapping to Paddle

Your application code, `tally/portal`, and `tally/sight` stay unchanged if you move from Stripe to Paddle. See `examples/saas/swap_test.go` for a verified config-only swap between both providers.

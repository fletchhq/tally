# Stripe

`github.com/fletchhq/tally/stripe` is a small pure-Go Stripe helper: Checkout and Billing Portal sessions, signed webhook verification with a replay window, and idempotency keys. It talks to the REST API over `net/http` and depends only on the standard library. It is not a full SDK; reach other endpoints with `Client.Do`.

```go
import "github.com/fletchhq/tally/stripe"
```

## Client

```go
c := stripe.New(os.Getenv("STRIPE_SECRET_KEY"))
```

Options: `stripe.BaseURL(url)` (point tests at an `httptest` server), `stripe.APIVersion(v)` (default `stripe.DefaultAPIVersion`), and `stripe.HTTPClient(h)`. Printing a `*Client` redacts the key.

Every call takes optional `RequestOption`s: `stripe.WithIdempotencyKey(key)` and `stripe.WithStripeAccount(id)` for Connect. Use `stripe.NewIdempotencyKey()` for a random key or `stripe.IdempotencyKeyFor(orderID, "checkout")` for one that repeats when a request is retried after a crash.

Failures are `*stripe.Error` (status, code, message); `Retryable()` is true for 429 and 5xx.

For endpoints without a helper, build a body with `stripe.NewForm().Set("a[b]", v)` and call:

```go
var out struct{ ID string `json:"id"` }
err := c.Do(ctx, http.MethodPost, "/v1/customers", stripe.NewForm().Set("email", email), &out)
```

## Checkout

```go
s, err := c.CreateCheckoutSession(ctx, stripe.CheckoutParams{
	Mode:       "subscription",
	SuccessURL: "https://app.example.com/billing/success?session={CHECKOUT_SESSION_ID}",
	CancelURL:  "https://app.example.com/billing",
	LineItems:  []stripe.LineItem{{Price: "price_123", Quantity: 1}},
	CustomerEmail:     user.Email,
	ClientReferenceID: user.ID,
}, stripe.WithIdempotencyKey(stripe.IdempotencyKeyFor(user.ID, "checkout")))
if err != nil { /* ... */ }
http.Redirect(w, r, s.URL, http.StatusSeeOther)
```

`Mode` is `payment`, `subscription`, or `setup`. A `LineItem` is either an existing `Price` or ad-hoc price data (`Name`, `Currency`, `UnitAmount`, optional `Recurring`). `SubscriptionMetadata` is copied onto the created subscription.

## Billing Portal

```go
p, err := c.CreatePortalSession(ctx, stripe.PortalParams{
	Customer:  customerID,
	ReturnURL: "https://app.example.com/billing",
})
http.Redirect(w, r, p.URL, http.StatusSeeOther)
```

`Customer` is required; `Configuration` and `Locale` are optional.

## Webhooks

```go
mux.Handle("POST /stripe/webhook", stripe.Webhook(secret, func(ctx context.Context, e stripe.Event) error {
	switch e.Type {
	case "checkout.session.completed":
		var s stripe.CheckoutSession
		if err := json.Unmarshal(e.Data.Object, &s); err != nil {
			return err
		}
		return fulfil(ctx, e.ID, s)
	}
	return nil
}))
```

`Webhook` reads the raw body (413 over `stripe.MaxWebhookBody`, 1 MiB), verifies the `Stripe-Signature` header (400 on failure), and calls your function. A returned error becomes a 500 so Stripe retries. Stripe can deliver an event more than once, so make the function idempotent on `Event.ID`.

Outside HTTP, `stripe.ConstructEvent(payload, header, secret)` verifies and decodes, and `stripe.VerifySignature` only verifies. Both check the HMAC-SHA256 in constant time and reject timestamps outside `stripe.DefaultTolerance` (5 minutes; tune with `VerifyOptions`). The errors are `ErrNoSignature`, `ErrBadSignature`, and `ErrStale`. Always pass the exact bytes received, not re-encoded JSON.

## Testing

`stripe.SignPayload(payload, secret, time.Now())` returns a valid `Stripe-Signature` value:

```go
body := []byte(`{"id":"evt_1","type":"invoice.paid","data":{"object":{}}}`)
req := httptest.NewRequest(http.MethodPost, "/stripe/webhook", bytes.NewReader(body))
req.Header.Set("Stripe-Signature", stripe.SignPayload(body, "whsec_test", time.Now()))
```

For client calls, give `stripe.New` a `stripe.BaseURL(srv.URL)` pointing at an `httptest.Server`.

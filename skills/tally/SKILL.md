---
name: tally
description: "Use when adding Stripe Checkout, the Billing Portal, or signed Stripe webhooks with github.com/fletchhq/tally/stripe."
---

# Tally

Read when a change takes payments or handles Stripe events. Full guide: `docs/stripe.md`.

## Rules

- Import `github.com/fletchhq/tally/stripe`. It is stdlib-only; do not add a dependency or the official Stripe SDK for these flows.
- Create a client with `stripe.New(secretKey)`. Read the key from config, never a literal, and never log it.
- Checkout: `c.CreateCheckoutSession(ctx, stripe.CheckoutParams{...})`, then redirect to `session.URL`. Set `ClientReferenceID` so the webhook can find the user.
- Billing Portal: `c.CreatePortalSession(ctx, stripe.PortalParams{Customer: id, ReturnURL: ...})`.
- Pass `stripe.WithIdempotencyKey(stripe.IdempotencyKeyFor(...))` on creates that a retry could repeat.
- Webhooks: mount `stripe.Webhook(secret, fn)`. It verifies the signature on the raw body; do not parse the body first. `fn` must be idempotent on `Event.ID`; return an error only when Stripe should retry.
- Fulfil from webhooks, not from the success redirect.
- Tests: sign bodies with `stripe.SignPayload` and point `stripe.BaseURL` at an `httptest.Server`. Never call the real Stripe API.
- Other endpoints: `c.Do` with `stripe.NewForm()`.

## Done when

- [ ] `GOWORK=off CGO_ENABLED=0 go test -race ./...` passes in the root and in `stripe/`.
- [ ] Webhook handling is covered by a test with a signed payload and a bad signature.
- [ ] No secret key or webhook secret is in the diff.

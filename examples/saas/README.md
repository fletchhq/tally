# examples/saas

A runnable Homelytics-shaped SaaS on tally: teams subscribe to Starter, Pro,
per-seat Team, or the metered API plan, and buy prepaid API credit packs.

| Path | What it shows |
| --- | --- |
| `/billing` | `tally/portal` in Hybrid mode: plans, checkout hand-off, seats, cancel, invoices |
| `/admin` | the `tally/sight` plugin: KPIs, customers, subscriptions, audited actions including Grant credits |
| `/webhooks/billing` | the provider webhook, verified, stored once, and mirrored into `tally/nock` on SQLite |
| `/reports/market` | a page behind `tally.RequireFeature` (Pro and Team) |
| `/api/v1/listings/stats` | an API behind `RequireFeature` that spends one prepaid credit per call |
| `/credits` | the credit ledger and a one-off checkout for a 1,000-credit pack |

```sh
go run .                       # fake provider, no keys: http://127.0.0.1:8080
TALLY_PROVIDER=stripe APP_SECRET=$(openssl rand -hex 32) \
  STRIPE_SECRET_KEY=sk_test_... STRIPE_WEBHOOK_SECRET=whsec_... go run .
TALLY_PROVIDER=paddle APP_SECRET=$(openssl rand -hex 32) \
  PADDLE_API_KEY=... PADDLE_WEBHOOK_SECRET=... PADDLE_API_BASE=https://sandbox-api.paddle.com \
  PADDLE_CHECKOUT_URL=https://your-approved-domain/pay go run .
```

Other settings: `DATABASE_PATH` (default `saas.db`), `FLETCH_ADDR` or `PORT`,
`APP_URL` (external URL for provider return links), `TALLY_SYNC_CATALOG=0` to
skip creating the catalog at the provider on startup.

Sign-in is a demo cookie with three users: `ada` (Northside Realty), `bob`
(Granite Peak Group), and `opal` (staff, admin panel). Replace it with
`fletch/auth` sessions in a real app.

`swap_test.go` is the Swap Test: the same `Build`, portal, and Sight run the
whole flow (catalog sync, checkout, webhook, feature gate, admin credit grant,
API credit spend, credit pack purchase) against Stripe and Paddle API fakes,
with only `Config` telling them apart.

# Customer Billing Portal (`github.com/fletchhq/tally/portal`)

`github.com/fletchhq/tally/portal` provides a drop-in, customer-facing billing UI backed by `tally.Service`.

## Setup and options

```go
h := portal.New(svc,
	portal.WithBrand(brand),
	portal.WithTheme(theme),
	portal.WithMode(portal.Hybrid),
	portal.WithKinds(kinds...),
	portal.WithActorFunc(actorFromReq),
	portal.WithCSRF(csrfSecret),
	portal.WithPublicURL("https://app.example.com"),
	portal.WithReceiptRenderer(renderPDF),
	portal.WithStaticPrefix("/billing/static"),
)
```

| Option | Purpose |
| --- | --- |
| `WithBrand` | App name, logo, and support links |
| `WithTheme` | Theme configuration and tenant `--tally-accent` override |
| `WithMode` | `portal.Hybrid`, `portal.Hosted`, or `portal.Native` |
| `WithKinds` | Billable kinds exposed in the portal |
| `WithActorFunc` | Extracts the authenticated actor from the request |
| `WithCSRF` | CSRF signing secret (`[]byte`, fail-closed) |
| `WithPublicURL` | Canonical origin for return and cancel URLs |
| `WithReceiptRenderer` | Optional hook to render custom PDF receipts alongside provider invoices |
| `WithStaticPrefix` | Mount prefix for embedded static assets |

## Modes

- **`portal.Hybrid`** (recommended default): renders plan selection, seat changes, swap proration previews, banners, cancel/resume modals, and invoice history in-app, while redirecting to the provider's hosted page for card entry and payment-method updates.
- **`portal.Hosted`**: delegates subscription and payment management primarily to the provider's hosted billing portal.
- **`portal.Native`**: renders all non-card billing management inside the app while still keeping card collection on hosted provider pages.

## Design and visual rules

- **Monochrome default:** `--tally-accent` defaults to `#18181B`, matching Sight. Tenants can override `--tally-accent` for brand tinting.
- **Light and dark themes:** built with CSS `light-dark()` so light and dark modes stay consistent without duplicating stylesheets.
- **Button hierarchy:** any action that leaves your app for a hosted provider page (checkout, Stripe Billing Portal, Paddle payment update) renders as an **outlined secondary button** marked with `↗` and helper text (`Opens <Provider>'s secure page`). The **filled primary accent** button is reserved exclusively for in-app state changes (confirming a swap, updating seats, resuming a subscription).
- **Mobile responsive:** layouts adapt down to narrow mobile viewports without horizontal scroll.

## UI surfaces

- **Banner slot:** a single top-of-page slot driven by `svc.Banner(ctx, ref)` supporting all four tones (`BannerTrialing`, `BannerPastDue`, `BannerActionRequired`, `BannerGracePeriod`).
- **4-lane plan picker:** side-by-side plan comparison with a monthly/yearly interval toggle, seat stepper obeying `MinSeats`/`MaxSeats`, and live proration preview via `svc.PreviewSwap`.
- **Cancel and resume modals:** confirmation dialogs for canceling at period end and resuming during a grace period.
- **Invoices:** table of billing invoices with hosted provider PDF links and optional custom PDF receipts through `WithReceiptRenderer`.

## Security and PCI SAQ A compliance

`tally/portal` enforces strict browser and PCI boundaries:

- **PCI SAQ A hard rule:** the portal contains zero inline card number, expiry, or CVV inputs and loads zero Stripe.js or Paddle.js scripts. An automated PCI guard test fails the build if any template violates this rule.
- **Strict per-request nonce CSP:** every response mints a fresh CSP nonce. No `unsafe-inline` or `unsafe-eval`.
- **`@alpinejs/csp`:** interactive components register through `Alpine.data(...)` so scripts execute cleanly under a strict CSP.
- **Progressive HTML `<form>` fallback:** core billing actions work via standard HTML forms even when JavaScript is disabled.
- **Fail-closed authorization and CSRF:** missing `Authorize` checks or invalid CSRF tokens reject requests rather than falling through.

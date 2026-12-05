// Package tally is Fletch's unified billing toolkit: Cashier (subscriptions,
// invoices, meters, and entitlements), Spark (self-serve customer billing
// portal), and the Sight plugin (operator billing dashboard: KPIs, customers,
// subscriptions, audited actions). The root module is the home of those
// layers and, like every Fletch leaf, is pure Go and stdlib-only. Today it
// holds no exported API; the provider clients live in submodules and the
// higher layers land in later phases.
//
// The stripe submodule, github.com/fletchhq/tally/stripe, is the Stripe
// client: Checkout, the Billing Portal, and signed webhooks.
package tally

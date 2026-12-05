# Sight Admin Plugin (`github.com/fletchhq/tally/sight`)

`github.com/fletchhq/tally/sight` registers an admin billing section inside a Fletch Sight panel (`PluginID() == "tally"`).

## Registration

```go
panel := sight.New("admin",
	sight.WithPlugins(
		tallysight.Plugin(svc,
			tallysight.WithCurrency("USD"),
			tallysight.WithRefundLimit(50000, "tally:refund-large"),
			tallysight.WithAuditRecorder(auditRecorder),
			tallysight.WithStylesheet(customCSS),
			tallysight.WithPanelPath("/admin"),
		),
	),
)
```

| Option | Purpose |
| --- | --- |
| `WithCurrency` | Display currency for dashboard KPIs and charts |
| `WithRefundLimit(cents, largePerm)` | Requires `largePerm` in addition to `tally:refund` when a refund exceeds `cents` |
| `WithAuditRecorder` | Records every admin billing action to your audit log |
| `WithStylesheet` | Optional extra stylesheet hook |
| `WithPanelPath` | Base path where Sight is mounted |

## Local-only dashboard

The dashboard reads exclusively from your local Nock store and makes **zero provider API calls on page load**. That keeps admin navigation fast and prevents provider rate limits from affecting internal ops.

Dashboard widgets:

- **6 KPI cards:** MRR, ARR, Active, Trialing, Past due, Churn 30d.
- **MRR trend** series.
- **Plan mix** breakdown.
- **Needs Attention** table surfacing subscriptions that require operator follow-up.
- **Failed webhooks `NavBadge`** on the sidebar item showing unprocessed or failed webhook counts.

## Resources and lenses

| Resource | Details |
| --- | --- |
| **Subscriptions** | Polymorphic billable badge; lenses for `Trialing`, `Past due`, `On grace`, and `Comped`; detail view shows the Nock projection, last reconcile timestamp, and audit trail |
| **Customers** | Billable-to-provider customer mappings and linked subscriptions |
| **Invoices** | Read-only invoice list and detail view with links to hosted provider PDFs |
| **Webhook Events** | Lenses for `Failed` and `Unprocessed`, payload inspector, and replay action |

## Capability-gated RBAC actions

Every operator action is gated by an explicit permission string:

| Permission | Action |
| --- | --- |
| `tally:dashboard` | View the billing dashboard and KPIs |
| `tally:refund` | Issue refunds up to `WithRefundLimit` (larger refunds also require `largePerm`) |
| `tally:comp` | Grant complimentary access (`GrantComp`) |
| `tally:extend-trial` | Extend an active trial (`ExtendTrial`) |
| `tally:cancel` | Cancel a subscription |
| `tally:seats` | Adjust subscription seat quantity |
| `tally:replay` | Replay a failed or unprocessed webhook event (`ReplayWebhookEvent`) |
| `tally:sync` | Force a provider sync for a subscription (`SyncSubscription`) |
| `tally:pause` | Pause or unpause a subscription |
| `tally:grant-credits` | Grant credits to a billable (`GrantCredits`) |

**Capability gating:** Refund, Pause, and Grant credits actions are registered only when the active `Provider` or `Store` implements the corresponding capability (for example, `tally:grant-credits` appears only when the store implements `tally.CreditStore`). Operators never see dead buttons for unsupported features.

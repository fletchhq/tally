package tally

import (
	"context"
	"time"
)

// Store persists the local billing mirror. Methods called with the ctx
// that InTx passes to its function run inside that transaction. Lookups
// return ErrNotFound when there is no record. Save methods insert or update
// and fill in an empty ID.
type Store interface {
	// InTx runs fn in one transaction. tx is the store's transaction value
	// (a *nock.Transaction for tally/nock), handed to Dispatcher and
	// Listener so they can enqueue jobs atomically. A nested call joins the
	// outer transaction.
	InTx(ctx context.Context, fn func(ctx context.Context, tx any) error) error

	SaveCustomer(ctx context.Context, c *Customer) error
	Customer(ctx context.Context, id string) (Customer, error)
	CustomerByBillable(ctx context.Context, ref BillableRef, provider ProviderName) (Customer, error)
	CustomerByProviderID(ctx context.Context, provider ProviderName, providerID string) (Customer, error)
	ListCustomers(ctx context.Context, q CustomerQuery) ([]Customer, int, error)

	// SaveSubscription stores the subscription and replaces its items.
	SaveSubscription(ctx context.Context, s *Subscription) error
	Subscription(ctx context.Context, id string) (Subscription, error)
	// SubscriptionByProviderID locks the row for update inside a
	// transaction where the database supports it.
	SubscriptionByProviderID(ctx context.Context, provider ProviderName, providerID string) (Subscription, error)
	// SubscriptionsFor returns the billable's subscriptions, newest first.
	SubscriptionsFor(ctx context.Context, ref BillableRef) ([]Subscription, error)
	ListSubscriptions(ctx context.Context, q SubscriptionQuery) ([]Subscription, int, error)

	SaveInvoice(ctx context.Context, inv *Invoice) error
	Invoice(ctx context.Context, id string) (Invoice, error)
	InvoiceByProviderID(ctx context.Context, provider ProviderName, providerID string) (Invoice, error)
	ListInvoices(ctx context.Context, q InvoiceQuery) ([]Invoice, int, error)

	SavePriceMapping(ctx context.Context, m PriceMapping) error
	PriceMappings(ctx context.Context, provider ProviderName) ([]PriceMapping, error)

	// InsertWebhookEvent stores e unless (Provider, EventID) exists, and
	// reports whether it did. Either way e.ID is the stored event's ID.
	InsertWebhookEvent(ctx context.Context, e *WebhookEvent) (bool, error)
	WebhookEvent(ctx context.Context, id string) (WebhookEvent, error)
	// UpdateWebhookEvent stores ProcessedAt, Attempts, LastError and
	// ReplayedBy.
	UpdateWebhookEvent(ctx context.Context, e WebhookEvent) error
	ListWebhookEvents(ctx context.Context, q WebhookEventQuery) ([]WebhookEvent, int, error)

	// InsertUsage stores u unless its IdempotencyKey exists, and reports
	// whether it did.
	InsertUsage(ctx context.Context, u *UsageRecord) (bool, error)
	// PendingUsage returns unreported usage, oldest first.
	PendingUsage(ctx context.Context, limit int) ([]UsageRecord, error)
	// UpdateUsage stores ReportedAt, Attempts and LastError.
	UpdateUsage(ctx context.Context, u UsageRecord) error

	SaveGenericTrial(ctx context.Context, g GenericTrial) error
	GenericTrial(ctx context.Context, ref BillableRef) (GenericTrial, error)

	// Metrics computes the dashboard KPIs from local tables only.
	Metrics(ctx context.Context, q MetricsQuery) (Metrics, error)
}

// CustomerQuery filters ListCustomers. Search matches email, name, and
// billable ID, case-insensitively. Limit 0 means 50.
type CustomerQuery struct {
	Search   string
	Provider ProviderName
	Limit    int
	Offset   int
}

// Lens is a saved filter over subscriptions.
type Lens string

// The subscription lenses.
const (
	LensAll      Lens = ""
	LensTrialing Lens = "trialing"
	LensActive   Lens = "active"
	LensPastDue  Lens = "past_due"
	LensGrace    Lens = "grace"
	LensComped   Lens = "comped"
	LensEnded    Lens = "ended"
)

// SubscriptionQuery filters ListSubscriptions. Now anchors the time-based
// lenses. Search matches the customer's email, name, and billable ID, and
// the plan. Results are newest first.
type SubscriptionQuery struct {
	Status   []Status
	Lens     Lens
	Plan     string
	Billable BillableRef
	Search   string
	Now      time.Time
	Limit    int
	Offset   int
}

// InvoiceQuery filters ListInvoices. Results are newest first.
type InvoiceQuery struct {
	CustomerID     string
	Billable       BillableRef
	SubscriptionID string
	Status         InvoiceStatus
	Limit          int
	Offset         int
}

// WebhookEventQuery filters ListWebhookEvents. Results are newest first.
type WebhookEventQuery struct {
	Provider ProviderName
	Type     string
	// Unprocessed keeps events with no ProcessedAt.
	Unprocessed bool
	// Failed keeps unprocessed events with a LastError.
	Failed bool
	Limit  int
	Offset int
}

// MetricsQuery anchors Metrics.
type MetricsQuery struct {
	Now time.Time
	// Currency is the currency of MRR; other currencies are left out.
	// Empty means USD.
	Currency string
	// ChurnWindow is how far back churn counts. Zero means 30 days.
	ChurnWindow time.Duration
	// CreatedBy, when set, leaves out subscriptions created after it, for
	// figures as of a past time.
	CreatedBy time.Time
}

// PlanCount is one slice of the plan mix.
type PlanCount struct {
	Plan  string
	Count int
}

// Metrics are the billing KPIs, computed locally. MRR counts active and
// past-due subscriptions' licensed items (yearly divided by 12); trials,
// comps, and metered usage are left out.
type Metrics struct {
	MRR      Money
	ARR      Money
	Active   int
	Trialing int
	PastDue  int
	OnGrace  int
	Comped   int
	// Churned counts subscriptions that ended within the churn window.
	Churned int
	// PlanMix counts live subscriptions per plan, largest first.
	PlanMix []PlanCount
}

// ChurnRateBP is churn over the window in basis points: churned divided by
// churned plus those still paying.
func (m Metrics) ChurnRateBP() int {
	base := m.Churned + m.Active + m.PastDue
	if base == 0 {
		return 0
	}
	return m.Churned * 10000 / base
}

package tally

import (
	"maps"
	"slices"
	"time"
)

// Status is a subscription's provider status.
type Status string

// The subscription statuses.
const (
	StatusIncomplete        Status = "incomplete"
	StatusIncompleteExpired Status = "incomplete_expired"
	StatusTrialing          Status = "trialing"
	StatusActive            Status = "active"
	StatusPastDue           Status = "past_due"
	StatusUnpaid            Status = "unpaid"
	StatusCanceled          Status = "canceled"
	StatusPaused            Status = "paused"
)

// Ended reports whether s is final.
func (s Status) Ended() bool { return s == StatusCanceled || s == StatusIncompleteExpired }

// DefaultSubscriptionName is the name of a billable's main subscription.
const DefaultSubscriptionName = "default"

// Subscription is the local mirror of a provider subscription. It changes
// only from provider state (webhooks, SyncCheckout, Reconcile) and from
// local comps.
type Subscription struct {
	ID       string
	Billable BillableRef
	// CustomerID is the local Customer ID.
	CustomerID string
	// Name tells apart several subscriptions of one billable; usually
	// DefaultSubscriptionName.
	Name               string
	Plan               string
	Provider           ProviderName
	ProviderID         string
	ProviderCustomerID string
	Status             Status
	Quantity           int64
	Items              []SubscriptionItem
	TrialEndsAt        time.Time
	// EndsAt is when a subscription canceled at period end stops, or when
	// a canceled subscription stopped.
	EndsAt             time.Time
	CurrentPeriodStart time.Time
	CurrentPeriodEnd   time.Time
	CancelAtPeriodEnd  bool
	CanceledAt         time.Time
	// PastDueSince is when the subscription last became past due.
	PastDueSince time.Time
	// CompedUntil grants the plan for free until then.
	CompedUntil time.Time
	// BillingMode is the provider's billing mode, such as Stripe's
	// "flexible".
	BillingMode string
	Metadata    map[string]string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// SubscriptionItem is one price on a subscription.
type SubscriptionItem struct {
	ID              string
	ProviderItemID  string
	PriceLookupKey  string
	ProviderPriceID string
	Quantity        int64
	Metered         bool
	// UnitAmount and Interval are the price's, for local revenue metrics.
	UnitAmount Money
	Interval   Interval
}

// Clone returns a deep copy.
func (s Subscription) Clone() Subscription {
	s.Items = slices.Clone(s.Items)
	s.Metadata = maps.Clone(s.Metadata)
	return s
}

// OnTrial reports whether the trial is running at now.
func (s *Subscription) OnTrial(now time.Time) bool {
	return s.Status == StatusTrialing && !s.TrialEndsAt.IsZero() && now.Before(s.TrialEndsAt)
}

// OnGracePeriod reports whether the subscription was canceled at period end
// and the period has not ended at now.
func (s *Subscription) OnGracePeriod(now time.Time) bool {
	return !s.Status.Ended() && s.CancelAtPeriodEnd && !s.EndsAt.IsZero() && now.Before(s.EndsAt)
}

// Comped reports whether a comp covers now.
func (s *Subscription) Comped(now time.Time) bool {
	return !s.CompedUntil.IsZero() && now.Before(s.CompedUntil)
}

// Incomplete reports whether the first payment has not succeeded.
func (s *Subscription) Incomplete() bool { return s.Status == StatusIncomplete }

// PastDue reports whether a renewal payment failed: past due, or unpaid
// after the provider stopped retrying.
func (s *Subscription) PastDue() bool { return s.Status == StatusPastDue || s.Status == StatusUnpaid }

// Ended reports whether the subscription no longer grants anything at now.
func (s *Subscription) Ended(now time.Time) bool {
	if s.Comped(now) {
		return false
	}
	if s.Status.Ended() {
		return true
	}
	return !s.EndsAt.IsZero() && !now.Before(s.EndsAt)
}

// Recurring reports whether the subscription will renew: active or on
// trial, and not canceled at period end.
func (s *Subscription) Recurring(now time.Time) bool {
	return (s.Status == StatusActive || s.OnTrial(now)) && !s.CancelAtPeriodEnd
}

// Valid reports whether the subscription grants its plan at now: comped,
// on trial, active, on grace, or past due within policy.
func (s *Subscription) Valid(now time.Time, policy PastDuePolicy) bool {
	switch {
	case s.Comped(now):
		return true
	case s.Ended(now):
		return false
	case s.OnTrial(now), s.Status == StatusActive, s.OnGracePeriod(now):
		return true
	case s.Status == StatusPastDue:
		return policy.allows(s.PastDueSince, now)
	}
	return false
}

// PastDuePolicy decides whether a past-due subscription stays valid.
type PastDuePolicy struct {
	allow bool
	grace time.Duration
}

// The past-due policies. PastDueAllow is the default: the provider's
// retries decide when the subscription ends.
var (
	PastDueAllow = PastDuePolicy{allow: true}
	PastDueBlock = PastDuePolicy{}
)

// PastDueAllowFor keeps a past-due subscription valid for d after it
// became past due.
func PastDueAllowFor(d time.Duration) PastDuePolicy { return PastDuePolicy{allow: true, grace: d} }

// Grace returns the policy's grace period; zero means unbounded when the
// policy allows.
func (p PastDuePolicy) Grace() time.Duration { return p.grace }

func (p PastDuePolicy) allows(since, now time.Time) bool {
	if !p.allow {
		return false
	}
	if p.grace == 0 || since.IsZero() {
		return true
	}
	return now.Before(since.Add(p.grace))
}

// Customer links a billable to a provider customer.
type Customer struct {
	ID         string
	Billable   BillableRef
	Provider   ProviderName
	ProviderID string
	Email      string
	Name       string
	TaxExempt  bool
	Metadata   map[string]string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// InvoiceStatus is an invoice's provider status.
type InvoiceStatus string

// The invoice statuses.
const (
	InvoiceDraft         InvoiceStatus = "draft"
	InvoiceOpen          InvoiceStatus = "open"
	InvoicePaidStatus    InvoiceStatus = "paid"
	InvoiceVoid          InvoiceStatus = "void"
	InvoiceUncollectible InvoiceStatus = "uncollectible"
)

// Invoice is the local mirror of a provider invoice.
type Invoice struct {
	ID                     string
	CustomerID             string
	Billable               BillableRef
	SubscriptionID         string
	Provider               ProviderName
	ProviderID             string
	ProviderCustomerID     string
	ProviderSubscriptionID string
	Number                 string
	Status                 InvoiceStatus
	Total                  Money
	AmountPaid             Money
	AmountDue              Money
	AmountRefunded         Money
	HostedURL              string
	PDFURL                 string
	PeriodStart            time.Time
	PeriodEnd              time.Time
	PaidAt                 time.Time
	// ActionRequired is set while the payment waits for customer
	// authentication.
	ActionRequired bool
	CreatedAt      time.Time
}

// InvoicePreview is a computed invoice, such as the proration of a swap.
type InvoicePreview struct {
	Subtotal  Money
	Total     Money
	AmountDue Money
	Lines     []InvoiceLine
	PeriodEnd time.Time
}

// InvoiceLine is one line of an invoice or a preview.
type InvoiceLine struct {
	Description    string
	Amount         Money
	Quantity       int64
	PriceLookupKey string
	Proration      bool
}

// PriceMapping maps a catalog lookup key to a provider price.
type PriceMapping struct {
	LookupKey         string
	Provider          ProviderName
	ProviderPriceID   string
	ProviderProductID string
	Active            bool
}

// PaymentMethod is a customer's default payment method, for display.
type PaymentMethod struct {
	Type     string
	Brand    string
	Last4    string
	ExpMonth int
	ExpYear  int
}

// WebhookEvent is one received provider event in the webhook log.
type WebhookEvent struct {
	ID         string
	Provider   ProviderName
	EventID    string
	Type       string
	ObjectType ObjectType
	ObjectID   string
	Payload    []byte
	ReceivedAt time.Time
	// ProcessedAt is zero until the event is applied.
	ProcessedAt time.Time
	Attempts    int
	LastError   string
	// ReplayedBy names who last replayed the event by hand.
	ReplayedBy string
}

// UsageRecord is one metered usage report in the outbox.
type UsageRecord struct {
	ID         string
	CustomerID string
	Billable   BillableRef
	// Meter is the catalog meter key.
	Meter          string
	Quantity       int64
	IdempotencyKey string
	OccurredAt     time.Time
	// ReportedAt is zero until the provider accepted the record.
	ReportedAt time.Time
	Attempts   int
	LastError  string
}

// GenericTrial is a cardless trial, on the billable rather than on a
// subscription.
type GenericTrial struct {
	Billable    BillableRef
	Plan        string
	TrialEndsAt time.Time
	CreatedAt   time.Time
}

// Active reports whether the trial runs at now.
func (g GenericTrial) Active(now time.Time) bool { return now.Before(g.TrialEndsAt) }

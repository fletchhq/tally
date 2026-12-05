package tally

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// Errors returned by the Service, stores, and providers.
var (
	// ErrNotFound means the record does not exist.
	ErrNotFound = errors.New("tally: not found")
	// ErrUnsupported means the provider lacks the capability.
	ErrUnsupported = errors.New("tally: not supported by the provider")
	// ErrNoSubscription means the billable has no live subscription.
	ErrNoSubscription = errors.New("tally: no subscription")
	// ErrUnknownPlan means the plan or price is not in the catalog.
	ErrUnknownPlan = errors.New("tally: unknown plan")
	// ErrPriceNotSynced means a catalog price has no provider price yet;
	// run SyncCatalog.
	ErrPriceNotSynced = errors.New("tally: price not synced to the provider")
	// ErrUnknownKind means the billable type was not registered.
	ErrUnknownKind = errors.New("tally: unknown billable kind")
	// ErrForbidden means the caller may not manage the billable.
	ErrForbidden = errors.New("tally: forbidden")
	// ErrIneligible wraps an EligibilityFunc refusal.
	ErrIneligible = errors.New("tally: not eligible for plan")
	// ErrQuantity means a quantity is outside the plan's seat bounds.
	ErrQuantity = errors.New("tally: quantity outside plan bounds")
	// ErrNotOnGracePeriod means only a subscription on grace can resume.
	ErrNotOnGracePeriod = errors.New("tally: subscription is not on its grace period")
	// ErrTrialUsed means the billable already had a trial.
	ErrTrialUsed = errors.New("tally: trial already used")
	// ErrRefundTooLarge means the refund exceeds what was paid or the
	// configured limit.
	ErrRefundTooLarge = errors.New("tally: refund exceeds the allowed amount")
	// ErrBadSignature means a webhook failed verification.
	ErrBadSignature = errors.New("tally: webhook signature invalid")
	// ErrCardDeclined means the provider declined the payment.
	ErrCardDeclined = errors.New("tally: payment declined")
)

// ActionRequired is returned, as an error, when a payment needs customer
// authentication (SCA/3-D Secure). Send the customer to URL; ClientSecret is
// for apps that confirm with the provider's own script.
type ActionRequired struct {
	URL            string
	ClientSecret   string
	SubscriptionID string
}

func (a *ActionRequired) Error() string { return "tally: payment requires customer action" }

// Redirect is a provider-hosted page to send the customer to.
type Redirect struct {
	ID  string
	URL string
}

// CheckoutMode is what a checkout collects.
type CheckoutMode string

// The checkout modes.
const (
	CheckoutSubscription CheckoutMode = "subscription"
	CheckoutPayment      CheckoutMode = "payment"
	CheckoutSetup        CheckoutMode = "setup"
)

// CustomAmount lets the customer choose the amount (pay what you want).
type CustomAmount struct {
	Min       Money
	Max       Money
	Suggested Money
}

// Discount applies a coupon or a promotion code.
type Discount struct {
	Coupon        string
	PromotionCode string
}

// CouponCode returns a Discount for a provider coupon ID.
func CouponCode(id string) Discount { return Discount{Coupon: id} }

// PromotionCode returns a Discount for a provider promotion code ID.
func PromotionCode(id string) Discount { return Discount{PromotionCode: id} }

// CheckoutItem is one line of a provider checkout: a provider price, or an
// ad-hoc price.
type CheckoutItem struct {
	PriceID  string
	Quantity int64
	// Name and Amount describe an ad-hoc price when PriceID is empty.
	Name   string
	Amount Money
	// Interval makes an ad-hoc price recurring.
	Interval     Interval
	CustomAmount *CustomAmount
}

// ProviderCheckout is what a provider needs to start a checkout.
type ProviderCheckout struct {
	Mode                 CheckoutMode
	Customer             string
	Email                string
	Items                []CheckoutItem
	SuccessURL           string
	CancelURL            string
	TrialEnd             time.Time
	AllowPromotionCodes  bool
	Discounts            []Discount
	AutomaticTax         bool
	TaxIDCollection      bool
	Locale               string
	ClientReferenceID    string
	Metadata             map[string]string
	SubscriptionMetadata map[string]string
	IdempotencyKey       string
}

// CheckoutResult is a provider checkout session's outcome.
type CheckoutResult struct {
	ID                string
	Status            string
	PaymentStatus     string
	Customer          string
	SubscriptionID    string
	ClientReferenceID string
	Metadata          map[string]string
}

// ObjectType is the kind of provider object a webhook event is about.
type ObjectType string

// The object types the webhook pipeline acts on.
const (
	ObjectSubscription    ObjectType = "subscription"
	ObjectInvoice         ObjectType = "invoice"
	ObjectCheckoutSession ObjectType = "checkout_session"
	ObjectCustomer        ObjectType = "customer"
	ObjectOther           ObjectType = "other"
)

// DecodedEvent is a verified webhook event. The pipeline re-fetches the
// object from the provider before applying it, so the payload itself is
// kept only for the log.
type DecodedEvent struct {
	ID         string
	Type       string
	ObjectType ObjectType
	ObjectID   string
	Created    time.Time
}

// Well-known event types the pipeline turns into domain events. Providers
// map theirs to these in DecodedEvent.Type when they differ.
const (
	EventTrialWillEnd          = "customer.subscription.trial_will_end"
	EventInvoicePaymentFailed  = "invoice.payment_failed"
	EventInvoiceActionRequired = "invoice.payment_action_required"
)

// WebhookDecoder verifies and decodes a provider webhook request.
type WebhookDecoder interface {
	// Decode verifies the signature over the raw body and decodes the
	// event. A verification failure wraps ErrBadSignature.
	Decode(header http.Header, body []byte) (DecodedEvent, error)
}

// Provider is the contract every billing provider driver implements.
// Optional capabilities are separate interfaces, detected with type
// assertions.
type Provider interface {
	Name() ProviderName
	// EnsureCustomer returns the provider customer for b: existing when it
	// is set (updating email and name), otherwise a new one.
	EnsureCustomer(ctx context.Context, b Billable, existing string) (string, error)
	// Checkout starts a hosted checkout. A provider without hosted
	// checkout returns ErrUnsupported.
	Checkout(ctx context.Context, req ProviderCheckout) (Redirect, error)
	// Portal returns the provider's customer portal, or ErrUnsupported.
	Portal(ctx context.Context, customer, returnURL string) (Redirect, error)
	// Subscription fetches the current state of a subscription.
	Subscription(ctx context.Context, id string) (Subscription, error)
	// CheckoutSession fetches a checkout's outcome.
	CheckoutSession(ctx context.Context, id string) (CheckoutResult, error)
	Webhook() WebhookDecoder
}

// Proration says how a change is prorated.
type Proration string

// The proration behaviors.
const (
	// ProrationDefault leaves it to the provider (Stripe: create prorations
	// on the next invoice).
	ProrationDefault Proration = ""
	ProrationNone    Proration = "none"
	// ProrationNow invoices the proration at once.
	ProrationNow Proration = "always_invoice"
)

// SubscriptionPrice is one price a subscription should carry.
type SubscriptionPrice struct {
	PriceID  string
	Quantity int64
	Metered  bool
}

// CreateSubscription creates a subscription directly, with a stored
// payment method, without a checkout page.
type CreateSubscription struct {
	Customer string
	Prices   []SubscriptionPrice
	TrialEnd time.Time
	// PaymentMethod is a provider payment method token; empty uses the
	// customer's default.
	PaymentMethod  string
	Discounts      []Discount
	AutomaticTax   bool
	Metadata       map[string]string
	IdempotencyKey string
}

// SwapRequest sets a subscription's prices. Providers keep items whose
// price is unchanged, update licensed items in place, and replace metered
// items by adding the new one and removing the old one.
type SwapRequest struct {
	SubscriptionID string
	Prices         []SubscriptionPrice
	Proration      Proration
	// ResetBillingCycle starts a new period now.
	ResetBillingCycle bool
	Metadata          map[string]string
	IdempotencyKey    string
}

// SubscriptionManager changes subscriptions without a hosted page.
type SubscriptionManager interface {
	// CreateSubscription returns the created subscription. When the first
	// payment needs authentication it returns the incomplete subscription
	// and an *ActionRequired error.
	CreateSubscription(ctx context.Context, req CreateSubscription) (Subscription, error)
	SwapSubscription(ctx context.Context, req SwapRequest) (Subscription, error)
	PreviewSwap(ctx context.Context, req SwapRequest) (InvoicePreview, error)
	UpdateQuantity(ctx context.Context, subscriptionID string, quantity int64, p Proration, idempotencyKey string) (Subscription, error)
	CancelSubscription(ctx context.Context, subscriptionID string, atPeriodEnd bool) (Subscription, error)
	ResumeSubscription(ctx context.Context, subscriptionID string) (Subscription, error)
	ExtendTrial(ctx context.Context, subscriptionID string, until time.Time) (Subscription, error)
}

// MeterEvent is one usage report.
type MeterEvent struct {
	Customer string
	// EventName is the provider meter's event name.
	EventName string
	Quantity  int64
	// Identifier deduplicates the report at the provider.
	Identifier string
	Timestamp  time.Time
}

// UsageQuery asks for a customer's usage of a meter in [Start, End).
type UsageQuery struct {
	Customer  string
	EventName string
	Start     time.Time
	End       time.Time
}

// UsageSummary is aggregated usage.
type UsageSummary struct {
	Meter    string
	Quantity int64
	Start    time.Time
	End      time.Time
}

// Meterer reports metered usage.
type Meterer interface {
	ReportUsage(ctx context.Context, e MeterEvent) error
	UsageSummary(ctx context.Context, q UsageQuery) (UsageSummary, error)
}

// Page asks for one page of a list.
type Page struct {
	Limit int
	// After is the cursor: the last ID of the previous page.
	After string
}

// Invoicer lists and fetches invoices.
type Invoicer interface {
	Invoices(ctx context.Context, customer string, p Page) ([]Invoice, error)
	Invoice(ctx context.Context, id string) (Invoice, error)
	UpcomingInvoice(ctx context.Context, customer, subscriptionID string) (InvoicePreview, error)
}

// RefundRequest refunds part or all of a paid invoice.
type RefundRequest struct {
	Invoice        string
	Amount         Money
	Reason         string
	IdempotencyKey string
}

// Refund is an issued refund.
type Refund struct {
	ID      string
	Invoice string
	Amount  Money
	Status  string
}

// Refunder issues refunds.
type Refunder interface {
	Refund(ctx context.Context, req RefundRequest) (Refund, error)
}

// PaymentMethods reads payment methods.
type PaymentMethods interface {
	// DefaultPaymentMethod returns nil when the customer has none.
	DefaultPaymentMethod(ctx context.Context, customer string) (*PaymentMethod, error)
}

// SyncActionKind is what SyncCatalog does to one price.
type SyncActionKind string

// The sync actions.
const (
	SyncCreate  SyncActionKind = "create"
	SyncKeep    SyncActionKind = "keep"
	SyncArchive SyncActionKind = "archive"
)

// SyncAction is one step of a catalog sync.
type SyncAction struct {
	Kind            SyncActionKind
	LookupKey       string
	ProviderPriceID string
}

// SyncPlan is a catalog sync's steps and the resulting price mappings.
type SyncPlan struct {
	Actions  []SyncAction
	Mappings []PriceMapping
}

// SyncOptions configure SyncCatalog.
type SyncOptions struct {
	// DryRun plans without changing the provider.
	DryRun bool
	// Existing are the stored mappings; prices mapped there but missing
	// from the catalog are archived.
	Existing []PriceMapping
}

// CatalogSyncer creates and archives provider products and prices so the
// provider matches the catalog.
type CatalogSyncer interface {
	SyncCatalog(ctx context.Context, c *Catalog, opts SyncOptions) (SyncPlan, error)
}

// Pauser pauses and resumes collection.
type Pauser interface {
	PauseSubscription(ctx context.Context, subscriptionID string, resumesAt time.Time) (Subscription, error)
	UnpauseSubscription(ctx context.Context, subscriptionID string) (Subscription, error)
}

// SubscriptionLister walks the provider's subscriptions, for Reconcile.
type SubscriptionLister interface {
	// ListSubscriptionsSince calls fn for every subscription created at or
	// after since (all when since is zero), in no particular order.
	ListSubscriptionsSince(ctx context.Context, since time.Time, fn func(Subscription) error) error
}

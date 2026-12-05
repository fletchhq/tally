package tally

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// Unlimited is the Limit of exempt billables, and a value plans can set.
const Unlimited int64 = math.MaxInt64

// EventRef identifies a stored webhook event for a Dispatcher.
type EventRef struct {
	// ID is the local webhook event ID to pass to ProcessWebhookEvent.
	ID       string
	Provider ProviderName
	EventID  string
	Type     string
}

// Dispatcher hands a stored webhook event to background processing, inside
// the transaction that stored it, so the job exists exactly when the event
// does. tally/quiver provides one. With no Dispatcher events are processed
// inline in the webhook request.
type Dispatcher func(ctx context.Context, tx any, ref EventRef) error

// Service is the billing API an app calls.
type Service struct {
	provider  Provider
	store     Store
	catalog   *Catalog
	kinds     map[string]KindDef
	kindOrder []string
	dispatch  Dispatcher
	listeners []Listener
	now       func() time.Time
	pastDue   PastDuePolicy
	exempt    func(ctx context.Context, ref BillableRef) bool
	maxRefund Money
	// lowCredits is the WithLowBalanceThreshold value.
	lowCredits int64
}

// Option configures a Service.
type Option func(*Service)

// WithCatalog sets the plan catalog.
func WithCatalog(c *Catalog) Option { return func(s *Service) { s.catalog = c } }

// WithKinds registers billable kinds.
func WithKinds(kinds ...KindDef) Option {
	return func(s *Service) {
		for _, k := range kinds {
			if _, ok := s.kinds[k.Name]; !ok {
				s.kindOrder = append(s.kindOrder, k.Name)
			}
			s.kinds[k.Name] = k
		}
	}
}

// WithDispatcher processes webhook events in the background.
func WithDispatcher(d Dispatcher) Option { return func(s *Service) { s.dispatch = d } }

// WithListener adds domain event listeners.
func WithListener(ls ...Listener) Option {
	return func(s *Service) { s.listeners = append(s.listeners, ls...) }
}

// WithClock sets the clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithPastDuePolicy sets whether past-due subscriptions stay valid. The
// default is PastDueAllow.
func WithPastDuePolicy(p PastDuePolicy) Option { return func(s *Service) { s.pastDue = p } }

// WithExemptCheck marks billables (staff, demo accounts) that pass every
// entitlement check without a subscription.
func WithExemptCheck(fn func(ctx context.Context, ref BillableRef) bool) Option {
	return func(s *Service) { s.exempt = fn }
}

// WithMaxRefundAmount caps a single refund. Larger refunds return
// ErrRefundTooLarge. The zero Money means no cap beyond the amount paid.
func WithMaxRefundAmount(m Money) Option { return func(s *Service) { s.maxRefund = m } }

// New returns a Service over a provider and a store.
func New(provider Provider, store Store, opts ...Option) *Service {
	s := &Service{
		provider: provider, store: store, catalog: NewCatalog(),
		kinds: map[string]KindDef{}, now: time.Now, pastDue: PastDueAllow,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Provider returns the provider.
func (s *Service) Provider() Provider { return s.provider }

// Store returns the store.
func (s *Service) Store() Store { return s.store }

// Catalog returns the catalog.
func (s *Service) Catalog() *Catalog { return s.catalog }

// Now returns the service clock's time.
func (s *Service) Now() time.Time { return s.now() }

// PastDuePolicy returns the past-due policy.
func (s *Service) PastDuePolicy() PastDuePolicy { return s.pastDue }

// Kinds returns the registered billable kinds in registration order.
func (s *Service) Kinds() []KindDef {
	out := make([]KindDef, 0, len(s.kindOrder))
	for _, n := range s.kindOrder {
		out = append(out, s.kinds[n])
	}
	return out
}

// Resolve loads the Billable for ref through its kind's Resolver.
func (s *Service) Resolve(ctx context.Context, ref BillableRef) (Billable, error) {
	k, ok := s.kinds[ref.Type]
	if !ok || k.Resolver == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKind, ref.Type)
	}
	return k.Resolver(ctx, ref)
}

// Authorize checks that the caller in ctx may manage ref's billing. A kind
// without an Authorizer refuses.
func (s *Service) Authorize(ctx context.Context, ref BillableRef) error {
	k, ok := s.kinds[ref.Type]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownKind, ref.Type)
	}
	if k.authorize == nil {
		return ErrForbidden
	}
	if err := k.authorize(ctx, ref); err != nil {
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	return nil
}

// CheckEligible runs the kind's eligibility check for plan.
func (s *Service) CheckEligible(ctx context.Context, b Billable, plan *PlanDef) error {
	k := s.kinds[b.BillableRef().Type]
	if k.eligible == nil {
		return nil
	}
	if err := k.eligible(ctx, b, plan); err != nil {
		return fmt.Errorf("%w: %w", ErrIneligible, err)
	}
	return nil
}

func (s *Service) plan(key string) (*PlanDef, error) {
	d, ok := s.catalog.Plan(key)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownPlan, key)
	}
	return d, nil
}

func checkQuantity(d *PlanDef, q int64) error {
	if q < 1 || q < d.MinSeats || (d.MaxSeats > 0 && q > d.MaxSeats) {
		return fmt.Errorf("%w: %d for plan %q", ErrQuantity, q, d.Key)
	}
	return nil
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("tally: no randomness: " + err.Error())
	}
	return prefix + hex.EncodeToString(b[:])
}

// ensureCustomer returns the billable's customer, creating or updating it
// at the provider and in the store.
func (s *Service) ensureCustomer(ctx context.Context, b Billable) (Customer, error) {
	ref := b.BillableRef()
	c, err := s.store.CustomerByBillable(ctx, ref, s.provider.Name())
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Customer{}, err
	}
	if c.ProviderID != "" && c.Email == b.BillingEmail() && c.Name == b.BillingName() {
		return c, nil
	}
	pid, err := s.provider.EnsureCustomer(ctx, b, c.ProviderID)
	if err != nil {
		return Customer{}, err
	}
	now := s.now()
	if c.ID == "" {
		c = Customer{Billable: ref, Provider: s.provider.Name(), CreatedAt: now}
	}
	c.ProviderID, c.Email, c.Name, c.UpdatedAt = pid, b.BillingEmail(), b.BillingName(), now
	if err := s.store.SaveCustomer(ctx, &c); err != nil {
		return Customer{}, err
	}
	return c, nil
}

// Subscriptions returns the billable's subscriptions, newest first.
func (s *Service) Subscriptions(ctx context.Context, ref BillableRef) ([]Subscription, error) {
	return s.store.SubscriptionsFor(ctx, ref)
}

// ActiveSubscriptions returns the billable's valid subscriptions.
func (s *Service) ActiveSubscriptions(ctx context.Context, ref BillableRef) ([]Subscription, error) {
	subs, err := s.store.SubscriptionsFor(ctx, ref)
	if err != nil {
		return nil, err
	}
	now := s.now()
	return slices.DeleteFunc(subs, func(x Subscription) bool { return !x.Valid(now, s.pastDue) }), nil
}

// Current returns the billable's newest subscription called name that has
// not ended, or ErrNoSubscription.
func (s *Service) Current(ctx context.Context, ref BillableRef, name string) (Subscription, error) {
	if name == "" {
		name = DefaultSubscriptionName
	}
	subs, err := s.store.SubscriptionsFor(ctx, ref)
	if err != nil {
		return Subscription{}, err
	}
	now := s.now()
	for _, x := range subs {
		if x.Name == name && !x.Ended(now) {
			return x, nil
		}
	}
	return Subscription{}, ErrNoSubscription
}

func (s *Service) isExempt(ctx context.Context, ref BillableRef) bool {
	return s.exempt != nil && s.exempt(ctx, ref)
}

// grantedPlans returns the plans the billable holds now: those of valid
// subscriptions, and the plan of an active generic trial.
func (s *Service) grantedPlans(ctx context.Context, ref BillableRef) ([]*PlanDef, error) {
	subs, err := s.ActiveSubscriptions(ctx, ref)
	if err != nil {
		return nil, err
	}
	var out []*PlanDef
	for _, x := range subs {
		if d, ok := s.catalog.Plan(x.Plan); ok {
			out = append(out, d)
		}
	}
	g, err := s.store.GenericTrial(ctx, ref)
	switch {
	case err == nil && g.Active(s.now()):
		if d, ok := s.catalog.Plan(g.Plan); ok {
			out = append(out, d)
		}
	case err != nil && !errors.Is(err, ErrNotFound):
		return nil, err
	}
	return out, nil
}

// Subscribed reports whether the billable is exempt, has a valid
// subscription, or is on an active generic trial.
func (s *Service) Subscribed(ctx context.Context, ref BillableRef) (bool, error) {
	if s.isExempt(ctx, ref) {
		return true, nil
	}
	subs, err := s.ActiveSubscriptions(ctx, ref)
	if err != nil || len(subs) > 0 {
		return len(subs) > 0, err
	}
	g, err := s.store.GenericTrial(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && g.Active(s.now()), err
}

// OnPlan reports whether the billable holds plan, or is exempt.
func (s *Service) OnPlan(ctx context.Context, ref BillableRef, plan string) (bool, error) {
	if s.isExempt(ctx, ref) {
		return true, nil
	}
	plans, err := s.grantedPlans(ctx, ref)
	return slices.ContainsFunc(plans, func(d *PlanDef) bool { return d.Key == plan }), err
}

// Can reports whether any plan the billable holds grants feature. Exempt
// billables can do everything.
func (s *Service) Can(ctx context.Context, ref BillableRef, feature string) (bool, error) {
	if s.isExempt(ctx, ref) {
		return true, nil
	}
	plans, err := s.grantedPlans(ctx, ref)
	return slices.ContainsFunc(plans, func(d *PlanDef) bool { return d.HasFeature(feature) }), err
}

// Limit returns the largest value of a limit across the plans the billable
// holds: 0 when none sets it, Unlimited for exempt billables.
func (s *Service) Limit(ctx context.Context, ref BillableRef, key string) (int64, error) {
	if s.isExempt(ctx, ref) {
		return Unlimited, nil
	}
	plans, err := s.grantedPlans(ctx, ref)
	var best int64
	for _, d := range plans {
		if v, ok := d.LimitValue(key); ok && v > best {
			best = v
		}
	}
	return best, err
}

// BannerTone is the kind of billing banner to show.
type BannerTone string

// The banner tones, in priority order.
const (
	BannerActionRequired BannerTone = "action_required"
	BannerPastDue        BannerTone = "past_due"
	BannerGracePeriod    BannerTone = "grace_period"
	BannerTrialing       BannerTone = "trialing"
)

// Banner is the one billing notice to show a billable. ActionURL is a
// provider page when there is one (an invoice to pay or confirm); otherwise
// it is empty and the app links its own billing page.
type Banner struct {
	Tone        BannerTone
	Title       string
	Message     string
	ActionLabel string
	ActionURL   string
	EndsAt      time.Time
}

// Banner returns the billing notice for the billable's default
// subscription, or nil when there is nothing to say.
func (s *Service) Banner(ctx context.Context, ref BillableRef) (*Banner, error) {
	now := s.now()
	sub, err := s.Current(ctx, ref, "")
	if errors.Is(err, ErrNoSubscription) {
		g, gerr := s.store.GenericTrial(ctx, ref)
		if gerr == nil && g.Active(now) {
			return trialBanner(g.TrialEndsAt, now), nil
		}
		if gerr != nil && !errors.Is(gerr, ErrNotFound) {
			return nil, gerr
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if sub.Comped(now) {
		return nil, nil
	}
	switch {
	case sub.Incomplete():
		return &Banner{
			Tone: BannerActionRequired, Title: "Confirm your payment",
			Message:     "Your bank needs you to confirm the payment before your subscription starts.",
			ActionLabel: "Confirm payment", ActionURL: s.openInvoiceURL(ctx, sub),
		}, nil
	case sub.PastDue():
		inv := s.openInvoice(ctx, sub)
		if inv != nil && inv.ActionRequired {
			return &Banner{
				Tone: BannerActionRequired, Title: "Confirm your payment",
				Message:     "Your bank needs you to confirm your latest payment.",
				ActionLabel: "Confirm payment", ActionURL: inv.HostedURL,
			}, nil
		}
		b := &Banner{
			Tone: BannerPastDue, Title: "Payment failed",
			Message:     "We couldn't charge your card. Update your payment method to keep your subscription.",
			ActionLabel: "Update payment method",
		}
		if inv != nil {
			b.ActionURL = inv.HostedURL
		}
		if g := s.pastDue.Grace(); g > 0 && !sub.PastDueSince.IsZero() {
			b.EndsAt = sub.PastDueSince.Add(g)
		}
		return b, nil
	case sub.OnGracePeriod(now):
		return &Banner{
			Tone: BannerGracePeriod, Title: "Subscription canceled",
			Message:     fmt.Sprintf("Your subscription ends on %s. Resume it to keep access.", sub.EndsAt.Format("Jan 2, 2006")),
			ActionLabel: "Resume subscription", EndsAt: sub.EndsAt,
		}, nil
	case sub.OnTrial(now):
		return trialBanner(sub.TrialEndsAt, now), nil
	}
	return nil, nil
}

func trialBanner(ends, now time.Time) *Banner {
	days := int(math.Ceil(ends.Sub(now).Hours() / 24))
	msg := fmt.Sprintf("Your trial ends in %d days.", days)
	if days <= 1 {
		msg = "Your trial ends today."
	}
	return &Banner{
		Tone: BannerTrialing, Title: "Free trial", Message: msg,
		ActionLabel: "Choose a plan", EndsAt: ends,
	}
}

func (s *Service) openInvoice(ctx context.Context, sub Subscription) *Invoice {
	invs, _, err := s.store.ListInvoices(ctx, InvoiceQuery{SubscriptionID: sub.ID, Status: InvoiceOpen, Limit: 1})
	if err != nil || len(invs) == 0 {
		return nil
	}
	return &invs[0]
}

func (s *Service) openInvoiceURL(ctx context.Context, sub Subscription) string {
	if inv := s.openInvoice(ctx, sub); inv != nil {
		return inv.HostedURL
	}
	return ""
}

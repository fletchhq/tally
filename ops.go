package tally

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"
)

// ErrAlreadySubscribed means the billable already has a live subscription
// with that name.
var ErrAlreadySubscribed = errors.New("tally: already subscribed")

// CallOption adjusts one Service operation.
type CallOption func(*callConfig)

type callConfig struct {
	name       string
	interval   Interval
	quantity   int64
	proration  Proration
	skipTrial  bool
	trialUntil time.Time
	discounts  []Discount
	payment    string
	idem       string
	metadata   map[string]string
	resetCycle bool
}

func callOpts(opts []CallOption) callConfig {
	var c callConfig
	for _, o := range opts {
		o(&c)
	}
	if c.name == "" {
		c.name = DefaultSubscriptionName
	}
	return c
}

// Named picks the subscription by name; the default is "default".
func Named(name string) CallOption { return func(c *callConfig) { c.name = name } }

// Billed picks the billing interval; the default is monthly.
func Billed(i Interval) CallOption { return func(c *callConfig) { c.interval = i } }

// Seats sets the quantity.
func Seats(n int64) CallOption { return func(c *callConfig) { c.quantity = n } }

// NoProrate changes the subscription without proration.
func NoProrate() CallOption { return func(c *callConfig) { c.proration = ProrationNone } }

// ProrateNow invoices the proration at once.
func ProrateNow() CallOption { return func(c *callConfig) { c.proration = ProrationNow } }

// SkipTrial starts the subscription without the plan's trial.
func SkipTrial() CallOption { return func(c *callConfig) { c.skipTrial = true } }

// TrialUntil sets the trial end in place of the plan's trial length.
func TrialUntil(t time.Time) CallOption { return func(c *callConfig) { c.trialUntil = t } }

// WithDiscount applies a coupon or promotion code.
func WithDiscount(d Discount) CallOption {
	return func(c *callConfig) { c.discounts = append(c.discounts, d) }
}

// WithPaymentMethod charges a stored provider payment method token.
func WithPaymentMethod(token string) CallOption { return func(c *callConfig) { c.payment = token } }

// IdempotencyKey makes a retried call safe at the provider, and dedupes
// usage reports.
func IdempotencyKey(k string) CallOption { return func(c *callConfig) { c.idem = k } }

// WithMetadata adds provider metadata.
func WithMetadata(m map[string]string) CallOption {
	return func(c *callConfig) {
		if c.metadata == nil {
			c.metadata = map[string]string{}
		}
		maps.Copy(c.metadata, m)
	}
}

// ResetBillingCycle starts a new billing period with a swap.
func ResetBillingCycle() CallOption { return func(c *callConfig) { c.resetCycle = true } }

// Metadata keys tally sets on provider subscriptions, so a subscription can
// be tied to its billable even before the customer is known locally.
const (
	MetaBillable = "tally_billable"
	MetaPlan     = "tally_plan"
	MetaName     = "tally_name"
)

func subscriptionMeta(ref BillableRef, plan, name string, extra map[string]string) map[string]string {
	m := map[string]string{MetaBillable: ref.String(), MetaPlan: plan, MetaName: name}
	for k, v := range extra {
		if _, reserved := m[k]; !reserved {
			m[k] = v
		}
	}
	return m
}

func (s *Service) trialEnd(ctx context.Context, b Billable, d *PlanDef, c callConfig) (time.Time, error) {
	if c.skipTrial {
		return time.Time{}, nil
	}
	if !c.trialUntil.IsZero() {
		return c.trialUntil, nil
	}
	if d.TrialDays <= 0 {
		return time.Time{}, nil
	}
	ref := b.BillableRef()
	g, err := s.store.GenericTrial(ctx, ref)
	switch {
	case err == nil:
		if g.Active(s.now()) {
			return g.TrialEndsAt, nil
		}
		return time.Time{}, nil
	case !errors.Is(err, ErrNotFound):
		return time.Time{}, err
	}
	subs, err := s.store.SubscriptionsFor(ctx, ref)
	if err != nil {
		return time.Time{}, err
	}
	for _, x := range subs {
		if !x.TrialEndsAt.IsZero() {
			return time.Time{}, nil
		}
	}
	return trialEndAt(b, s.now(), d.TrialDays), nil
}

// trialEndAt is days from now, at the end of that day in the billable's
// time zone when it has one.
func trialEndAt(b Billable, now time.Time, days int) time.Time {
	l, ok := b.(BillingLocaler)
	if !ok || l.BillingTimeZone() == nil {
		return now.AddDate(0, 0, days)
	}
	t := now.In(l.BillingTimeZone()).AddDate(0, 0, days)
	return time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, t.Location()).UTC()
}

func (s *Service) providerPrices(ctx context.Context, defs []*PriceDef, qty int64) ([]SubscriptionPrice, error) {
	ms, err := s.store.PriceMappings(ctx, s.provider.Name())
	if err != nil {
		return nil, err
	}
	byKey := map[string]PriceMapping{}
	for _, m := range ms {
		byKey[m.LookupKey] = m
	}
	out := make([]SubscriptionPrice, 0, len(defs))
	for _, d := range defs {
		m, ok := byKey[d.LookupKey()]
		if !ok || m.ProviderPriceID == "" {
			return nil, fmt.Errorf("%w: %s", ErrPriceNotSynced, d.LookupKey())
		}
		sp := SubscriptionPrice{PriceID: m.ProviderPriceID, Metered: d.Metered}
		if !d.Metered {
			sp.Quantity = qty
		}
		out = append(out, sp)
	}
	return out, nil
}

func (s *Service) manager() (SubscriptionManager, error) {
	m, ok := s.provider.(SubscriptionManager)
	if !ok {
		return nil, fmt.Errorf("%w: subscription management", ErrUnsupported)
	}
	return m, nil
}

func defaultQuantity(d *PlanDef, q int64) int64 {
	if q > 0 {
		return q
	}
	return max(1, d.MinSeats)
}

func intervalOr(i Interval) Interval {
	if i == "" {
		return IntervalMonth
	}
	return i
}

// CheckoutRequest starts a hosted checkout. Set Plan for a subscription;
// set Mode CheckoutPayment and Items for a one-off payment, such as pay
// what you want with CheckoutItem.CustomAmount.
type CheckoutRequest struct {
	Plan     string
	Interval Interval
	Quantity int64
	// Name is the subscription's name; empty means "default".
	Name                string
	Mode                CheckoutMode
	Items               []CheckoutItem
	SuccessURL          string
	CancelURL           string
	SkipTrial           bool
	AllowPromotionCodes bool
	Discounts           []Discount
	AutomaticTax        bool
	TaxIDCollection     bool
	Locale              string
	Metadata            map[string]string
	IdempotencyKey      string
}

// Checkout starts a provider-hosted checkout for the billable and returns
// where to send the customer.
func (s *Service) Checkout(ctx context.Context, ref BillableRef, req CheckoutRequest) (Redirect, error) {
	b, err := s.Resolve(ctx, ref)
	if err != nil {
		return Redirect{}, err
	}
	pc := ProviderCheckout{
		Mode: req.Mode, Items: append([]CheckoutItem(nil), req.Items...),
		SuccessURL: req.SuccessURL, CancelURL: req.CancelURL,
		AllowPromotionCodes: req.AllowPromotionCodes, Discounts: req.Discounts,
		AutomaticTax: req.AutomaticTax, TaxIDCollection: req.TaxIDCollection,
		Locale: req.Locale, ClientReferenceID: ref.String(), Metadata: req.Metadata,
		IdempotencyKey: req.IdempotencyKey,
	}
	if pc.Locale == "" {
		if l, ok := b.(BillingLocaler); ok {
			pc.Locale = l.BillingLocale()
		}
	}
	if req.Plan != "" {
		d, err := s.plan(req.Plan)
		if err != nil {
			return Redirect{}, err
		}
		if err := s.CheckEligible(ctx, b, d); err != nil {
			return Redirect{}, err
		}
		qty := defaultQuantity(d, req.Quantity)
		if err := checkQuantity(d, qty); err != nil {
			return Redirect{}, err
		}
		name := req.Name
		if name == "" {
			name = DefaultSubscriptionName
		}
		if _, err := s.Current(ctx, ref, name); err == nil {
			return Redirect{}, ErrAlreadySubscribed
		}
		c := callConfig{skipTrial: req.SkipTrial}
		if pc.TrialEnd, err = s.trialEnd(ctx, b, d, c); err != nil {
			return Redirect{}, err
		}
		prices, err := s.providerPrices(ctx, d.SubscribePrices(intervalOr(req.Interval)), qty)
		if err != nil {
			return Redirect{}, err
		}
		for _, p := range prices {
			pc.Items = append(pc.Items, CheckoutItem{PriceID: p.PriceID, Quantity: p.Quantity})
		}
		pc.Mode = CheckoutSubscription
		pc.SubscriptionMetadata = subscriptionMeta(ref, d.Key, name, nil)
	}
	if pc.Mode == "" {
		pc.Mode = CheckoutPayment
	}
	cust, err := s.ensureCustomer(ctx, b)
	if err != nil {
		return Redirect{}, err
	}
	pc.Customer, pc.Email = cust.ProviderID, cust.Email
	return s.provider.Checkout(ctx, pc)
}

// Portal returns the provider's customer portal for the billable.
func (s *Service) Portal(ctx context.Context, ref BillableRef, returnURL string) (Redirect, error) {
	c, err := s.store.CustomerByBillable(ctx, ref, s.provider.Name())
	if err != nil {
		return Redirect{}, err
	}
	return s.provider.Portal(ctx, c.ProviderID, returnURL)
}

// Subscribe creates a subscription with a stored payment method. When the
// payment needs authentication it returns the incomplete subscription and
// an *ActionRequired error.
func (s *Service) Subscribe(ctx context.Context, ref BillableRef, plan string, opts ...CallOption) (Subscription, error) {
	c := callOpts(opts)
	mgr, err := s.manager()
	if err != nil {
		return Subscription{}, err
	}
	b, err := s.Resolve(ctx, ref)
	if err != nil {
		return Subscription{}, err
	}
	d, err := s.plan(plan)
	if err != nil {
		return Subscription{}, err
	}
	if err := s.CheckEligible(ctx, b, d); err != nil {
		return Subscription{}, err
	}
	qty := defaultQuantity(d, c.quantity)
	if err := checkQuantity(d, qty); err != nil {
		return Subscription{}, err
	}
	if _, err := s.Current(ctx, ref, c.name); err == nil {
		return Subscription{}, ErrAlreadySubscribed
	}
	trialEnd, err := s.trialEnd(ctx, b, d, c)
	if err != nil {
		return Subscription{}, err
	}
	prices, err := s.providerPrices(ctx, d.SubscribePrices(intervalOr(c.interval)), qty)
	if err != nil {
		return Subscription{}, err
	}
	cust, err := s.ensureCustomer(ctx, b)
	if err != nil {
		return Subscription{}, err
	}
	remote, cerr := mgr.CreateSubscription(ctx, CreateSubscription{
		Customer: cust.ProviderID, Prices: prices, TrialEnd: trialEnd,
		PaymentMethod: c.payment, Discounts: c.discounts,
		Metadata: subscriptionMeta(ref, d.Key, c.name, c.metadata), IdempotencyKey: c.idem,
	})
	var ar *ActionRequired
	if cerr != nil && !errors.As(cerr, &ar) {
		return Subscription{}, cerr
	}
	sub, err := s.recordSubscription(ctx, remote, "")
	if err != nil {
		return Subscription{}, err
	}
	return sub, cerr
}

func (s *Service) providerSub(ctx context.Context, ref BillableRef, name string) (Subscription, error) {
	sub, err := s.Current(ctx, ref, name)
	if err != nil {
		return Subscription{}, err
	}
	if sub.ProviderID == "" {
		return Subscription{}, fmt.Errorf("%w: subscription %s is a local comp", ErrUnsupported, sub.ID)
	}
	return sub, nil
}

func currentInterval(sub Subscription) Interval {
	for _, it := range sub.Items {
		if !it.Metered && it.Interval != "" {
			return it.Interval
		}
	}
	return IntervalMonth
}

func (s *Service) swapRequest(ctx context.Context, ref BillableRef, plan string, c callConfig) (SwapRequest, error) {
	sub, err := s.providerSub(ctx, ref, c.name)
	if err != nil {
		return SwapRequest{}, err
	}
	b, err := s.Resolve(ctx, ref)
	if err != nil {
		return SwapRequest{}, err
	}
	d, err := s.plan(plan)
	if err != nil {
		return SwapRequest{}, err
	}
	if err := s.CheckEligible(ctx, b, d); err != nil {
		return SwapRequest{}, err
	}
	qty := sub.Quantity
	if c.quantity > 0 {
		qty = c.quantity
	}
	qty = defaultQuantity(d, qty)
	if err := checkQuantity(d, qty); err != nil {
		return SwapRequest{}, err
	}
	interval := c.interval
	if interval == "" {
		interval = currentInterval(sub)
	}
	prices, err := s.providerPrices(ctx, d.SubscribePrices(interval), qty)
	if err != nil {
		return SwapRequest{}, err
	}
	return SwapRequest{
		SubscriptionID: sub.ProviderID, Prices: prices, Proration: c.proration,
		ResetBillingCycle: c.resetCycle, IdempotencyKey: c.idem,
		Metadata: subscriptionMeta(ref, d.Key, sub.Name, c.metadata),
	}, nil
}

// Swap moves the billable's subscription to another plan, keeping the
// interval unless Billed says otherwise.
func (s *Service) Swap(ctx context.Context, ref BillableRef, plan string, opts ...CallOption) (Subscription, error) {
	mgr, err := s.manager()
	if err != nil {
		return Subscription{}, err
	}
	req, err := s.swapRequest(ctx, ref, plan, callOpts(opts))
	if err != nil {
		return Subscription{}, err
	}
	remote, err := mgr.SwapSubscription(ctx, req)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// PreviewSwap returns the invoice a Swap with the same arguments would
// produce, such as its proration.
func (s *Service) PreviewSwap(ctx context.Context, ref BillableRef, plan string, opts ...CallOption) (InvoicePreview, error) {
	mgr, err := s.manager()
	if err != nil {
		return InvoicePreview{}, err
	}
	req, err := s.swapRequest(ctx, ref, plan, callOpts(opts))
	if err != nil {
		return InvoicePreview{}, err
	}
	return mgr.PreviewSwap(ctx, req)
}

// UpdateQuantity sets the seat count within the plan's bounds.
func (s *Service) UpdateQuantity(ctx context.Context, ref BillableRef, qty int64, opts ...CallOption) (Subscription, error) {
	c := callOpts(opts)
	mgr, err := s.manager()
	if err != nil {
		return Subscription{}, err
	}
	sub, err := s.providerSub(ctx, ref, c.name)
	if err != nil {
		return Subscription{}, err
	}
	if d, ok := s.catalog.Plan(sub.Plan); ok {
		if err := checkQuantity(d, qty); err != nil {
			return Subscription{}, err
		}
	} else if qty < 1 {
		return Subscription{}, fmt.Errorf("%w: %d", ErrQuantity, qty)
	}
	remote, err := mgr.UpdateQuantity(ctx, sub.ProviderID, qty, c.proration, c.idem)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// IncrementQuantity adds n seats.
func (s *Service) IncrementQuantity(ctx context.Context, ref BillableRef, n int64, opts ...CallOption) (Subscription, error) {
	sub, err := s.Current(ctx, ref, callOpts(opts).name)
	if err != nil {
		return Subscription{}, err
	}
	return s.UpdateQuantity(ctx, ref, sub.Quantity+n, opts...)
}

// DecrementQuantity removes n seats.
func (s *Service) DecrementQuantity(ctx context.Context, ref BillableRef, n int64, opts ...CallOption) (Subscription, error) {
	return s.IncrementQuantity(ctx, ref, -n, opts...)
}

// Cancel cancels the subscription at the end of its period; it stays
// valid on its grace period until then.
func (s *Service) Cancel(ctx context.Context, ref BillableRef, opts ...CallOption) (Subscription, error) {
	return s.cancel(ctx, ref, true, callOpts(opts))
}

// CancelNow cancels the subscription at once.
func (s *Service) CancelNow(ctx context.Context, ref BillableRef, opts ...CallOption) (Subscription, error) {
	return s.cancel(ctx, ref, false, callOpts(opts))
}

func (s *Service) cancel(ctx context.Context, ref BillableRef, atPeriodEnd bool, c callConfig) (Subscription, error) {
	sub, err := s.Current(ctx, ref, c.name)
	if err != nil {
		return Subscription{}, err
	}
	if sub.ProviderID == "" {
		return s.endComp(ctx, sub)
	}
	mgr, err := s.manager()
	if err != nil {
		return Subscription{}, err
	}
	remote, err := mgr.CancelSubscription(ctx, sub.ProviderID, atPeriodEnd)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// Resume undoes a cancellation at period end while on the grace period.
func (s *Service) Resume(ctx context.Context, ref BillableRef, opts ...CallOption) (Subscription, error) {
	c := callOpts(opts)
	mgr, err := s.manager()
	if err != nil {
		return Subscription{}, err
	}
	sub, err := s.providerSub(ctx, ref, c.name)
	if err != nil {
		return Subscription{}, err
	}
	if !sub.OnGracePeriod(s.now()) {
		return Subscription{}, ErrNotOnGracePeriod
	}
	remote, err := mgr.ResumeSubscription(ctx, sub.ProviderID)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// ExtendTrial moves the trial end of the billable's trialing subscription,
// or of its generic trial.
func (s *Service) ExtendTrial(ctx context.Context, ref BillableRef, until time.Time, opts ...CallOption) (Subscription, error) {
	c := callOpts(opts)
	sub, err := s.Current(ctx, ref, c.name)
	if errors.Is(err, ErrNoSubscription) {
		g, gerr := s.store.GenericTrial(ctx, ref)
		if gerr != nil {
			if errors.Is(gerr, ErrNotFound) {
				return Subscription{}, ErrNoSubscription
			}
			return Subscription{}, gerr
		}
		g.TrialEndsAt = until
		return Subscription{}, s.store.SaveGenericTrial(ctx, g)
	}
	if err != nil {
		return Subscription{}, err
	}
	mgr, err := s.manager()
	if err != nil {
		return Subscription{}, err
	}
	if sub.ProviderID == "" {
		return Subscription{}, fmt.Errorf("%w: subscription %s is a local comp", ErrUnsupported, sub.ID)
	}
	remote, err := mgr.ExtendTrial(ctx, sub.ProviderID, until)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// StartGenericTrial starts a cardless trial of plan for days. A billable
// gets one trial.
func (s *Service) StartGenericTrial(ctx context.Context, ref BillableRef, plan string, days int) (GenericTrial, error) {
	b, err := s.Resolve(ctx, ref)
	if err != nil {
		return GenericTrial{}, err
	}
	if _, err := s.plan(plan); err != nil {
		return GenericTrial{}, err
	}
	var g GenericTrial
	err = s.store.InTx(ctx, func(ctx context.Context, _ any) error {
		_, err := s.store.GenericTrial(ctx, ref)
		if err == nil {
			return ErrTrialUsed
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		subs, err := s.store.SubscriptionsFor(ctx, ref)
		if err != nil {
			return err
		}
		for _, x := range subs {
			if !x.TrialEndsAt.IsZero() {
				return ErrTrialUsed
			}
		}
		now := s.now()
		g = GenericTrial{Billable: ref, Plan: plan, TrialEndsAt: trialEndAt(b, now, days), CreatedAt: now}
		return s.store.SaveGenericTrial(ctx, g)
	})
	return g, err
}

// GrantComp gives the billable plan for free until a time: on its current
// subscription when it has one, otherwise as a local subscription with no
// provider side. actor is recorded in the metadata.
func (s *Service) GrantComp(ctx context.Context, ref BillableRef, plan string, until time.Time, actor string) (Subscription, error) {
	if _, err := s.plan(plan); err != nil {
		return Subscription{}, err
	}
	now := s.now()
	var out Subscription
	err := s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		sub, err := s.Current(ctx, ref, "")
		var prev *Subscription
		switch {
		case err == nil:
			p := sub.Clone()
			prev = &p
		case errors.Is(err, ErrNoSubscription):
			sub = Subscription{
				Billable: ref, Name: DefaultSubscriptionName, Plan: plan, Provider: s.provider.Name(),
				Status: StatusActive, Quantity: 1, CreatedAt: now, EndsAt: until,
			}
			if c, cerr := s.store.CustomerByBillable(ctx, ref, s.provider.Name()); cerr == nil {
				sub.CustomerID = c.ID
			}
		default:
			return err
		}
		sub.CompedUntil, sub.UpdatedAt = until, now
		if sub.Metadata == nil {
			sub.Metadata = map[string]string{}
		}
		sub.Metadata["tally_comped_by"] = actor
		if err := s.store.SaveSubscription(ctx, &sub); err != nil {
			return err
		}
		out = sub
		events := Apply(prev, sub)
		if prev == nil {
			events = append(events, Comped{SubscriptionEvent{sub.Clone(), now}, until})
		}
		return s.fire(ctx, tx, events)
	})
	return out, err
}

func (s *Service) endComp(ctx context.Context, sub Subscription) (Subscription, error) {
	err := s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		prev := sub.Clone()
		now := s.now()
		sub.Status, sub.EndsAt, sub.CanceledAt, sub.CompedUntil, sub.UpdatedAt = StatusCanceled, now, now, now, now
		if err := s.store.SaveSubscription(ctx, &sub); err != nil {
			return err
		}
		return s.fire(ctx, tx, Apply(&prev, sub))
	})
	return sub, err
}

// Refund refunds amount of a paid invoice (by local ID), up to what was paid
// and not yet refunded, and up to WithMaxRefundAmount. actor is recorded on
// the Refunded event.
func (s *Service) Refund(ctx context.Context, invoiceID string, amount Money, reason, actor string, opts ...CallOption) (Refund, error) {
	c := callOpts(opts)
	rf, ok := s.provider.(Refunder)
	if !ok {
		return Refund{}, fmt.Errorf("%w: refunds", ErrUnsupported)
	}
	inv, err := s.store.Invoice(ctx, invoiceID)
	if err != nil {
		return Refund{}, err
	}
	if amount.Amount <= 0 || amount.Currency != inv.AmountPaid.Currency {
		return Refund{}, fmt.Errorf("%w: %s is not a positive %s amount", ErrRefundTooLarge, amount.Format(), inv.AmountPaid.Currency)
	}
	if amount.Amount > inv.AmountPaid.Amount-inv.AmountRefunded.Amount {
		return Refund{}, fmt.Errorf("%w: %s exceeds the %s left on invoice %s", ErrRefundTooLarge,
			amount.Format(), Money{inv.AmountPaid.Amount - inv.AmountRefunded.Amount, amount.Currency}.Format(), inv.ID)
	}
	if s.maxRefund.Amount > 0 && (amount.Currency != s.maxRefund.Currency || amount.Amount > s.maxRefund.Amount) {
		return Refund{}, fmt.Errorf("%w: %s exceeds the limit of %s", ErrRefundTooLarge, amount.Format(), s.maxRefund.Format())
	}
	key := c.idem
	if key == "" {
		key = "tally-refund-" + inv.ID + "-" + strconv.FormatInt(inv.AmountRefunded.Amount, 10) + "-" + strconv.FormatInt(amount.Amount, 10)
	}
	r, err := rf.Refund(ctx, RefundRequest{Invoice: inv.ProviderID, Amount: amount, Reason: reason, IdempotencyKey: key})
	if err != nil {
		return Refund{}, err
	}
	err = s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		cur, err := s.store.Invoice(ctx, inv.ID)
		if err != nil {
			return err
		}
		cur.AmountRefunded = Money{cur.AmountRefunded.Amount + amount.Amount, amount.Currency}
		if err := s.store.SaveInvoice(ctx, &cur); err != nil {
			return err
		}
		return s.fire(ctx, tx, []DomainEvent{Refunded{InvoiceEvent{cur, s.now()}, amount, reason, actor}})
	})
	return r, err
}

func (s *Service) meterEvent(meter string) (string, error) {
	for _, p := range s.catalog.Prices() {
		if p.Metered && p.MeterKey == meter {
			return p.MeterEvent, nil
		}
	}
	return "", fmt.Errorf("%w: no metered price for meter %q", ErrUnknownPlan, meter)
}

// ReportUsage records quantity units of meter in the usage outbox.
// DrainUsage sends them to the provider. A repeated IdempotencyKey is
// recorded once.
func (s *Service) ReportUsage(ctx context.Context, ref BillableRef, meter string, quantity int64, opts ...CallOption) error {
	c := callOpts(opts)
	if _, err := s.meterEvent(meter); err != nil {
		return err
	}
	cust, err := s.store.CustomerByBillable(ctx, ref, s.provider.Name())
	if errors.Is(err, ErrNotFound) {
		return ErrNoSubscription
	}
	if err != nil {
		return err
	}
	key := c.idem
	if key == "" {
		key = newID("usage_")
	}
	u := UsageRecord{
		CustomerID: cust.ID, Billable: ref, Meter: meter, Quantity: quantity,
		IdempotencyKey: key, OccurredAt: s.now(),
	}
	_, err = s.store.InsertUsage(ctx, &u)
	return err
}

// DrainUsage sends up to limit pending usage records to the provider and
// returns how many it sent. Failed records stay pending with their error.
func (s *Service) DrainUsage(ctx context.Context, limit int) (int, error) {
	m, ok := s.provider.(Meterer)
	if !ok {
		return 0, fmt.Errorf("%w: metering", ErrUnsupported)
	}
	if limit <= 0 {
		limit = 100
	}
	pending, err := s.store.PendingUsage(ctx, limit)
	if err != nil {
		return 0, err
	}
	sent := 0
	var errs []error
	for _, u := range pending {
		rerr := s.reportOne(ctx, m, u)
		u.Attempts++
		if rerr != nil {
			u.LastError = rerr.Error()
			errs = append(errs, rerr)
		} else {
			u.ReportedAt, u.LastError = s.now(), ""
			sent++
		}
		if err := s.store.UpdateUsage(ctx, u); err != nil {
			errs = append(errs, err)
		}
	}
	return sent, errors.Join(errs...)
}

func (s *Service) reportOne(ctx context.Context, m Meterer, u UsageRecord) error {
	event, err := s.meterEvent(u.Meter)
	if err != nil {
		return err
	}
	cust, err := s.store.Customer(ctx, u.CustomerID)
	if err != nil {
		return err
	}
	return m.ReportUsage(ctx, MeterEvent{
		Customer: cust.ProviderID, EventName: event, Quantity: u.Quantity,
		Identifier: u.IdempotencyKey, Timestamp: u.OccurredAt,
	})
}

// UsageSummary returns the provider's aggregated usage of meter in
// [start, end).
func (s *Service) UsageSummary(ctx context.Context, ref BillableRef, meter string, start, end time.Time) (UsageSummary, error) {
	m, ok := s.provider.(Meterer)
	if !ok {
		return UsageSummary{}, fmt.Errorf("%w: metering", ErrUnsupported)
	}
	event, err := s.meterEvent(meter)
	if err != nil {
		return UsageSummary{}, err
	}
	cust, err := s.store.CustomerByBillable(ctx, ref, s.provider.Name())
	if err != nil {
		return UsageSummary{}, err
	}
	sum, err := m.UsageSummary(ctx, UsageQuery{Customer: cust.ProviderID, EventName: event, Start: start, End: end})
	sum.Meter = meter
	return sum, err
}

// Invoices returns the billable's invoices from the local mirror, newest
// first.
func (s *Service) Invoices(ctx context.Context, ref BillableRef, limit, offset int) ([]Invoice, int, error) {
	return s.store.ListInvoices(ctx, InvoiceQuery{Billable: ref, Limit: limit, Offset: offset})
}

// DefaultPaymentMethod returns the billable's default payment method, or
// nil.
func (s *Service) DefaultPaymentMethod(ctx context.Context, ref BillableRef) (*PaymentMethod, error) {
	pm, ok := s.provider.(PaymentMethods)
	if !ok {
		return nil, fmt.Errorf("%w: payment methods", ErrUnsupported)
	}
	c, err := s.store.CustomerByBillable(ctx, ref, s.provider.Name())
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pm.DefaultPaymentMethod(ctx, c.ProviderID)
}

// SyncCatalog makes the provider's products and prices match the catalog
// and stores the price mappings. With dryRun it only plans.
func (s *Service) SyncCatalog(ctx context.Context, dryRun bool) (SyncPlan, error) {
	cs, ok := s.provider.(CatalogSyncer)
	if !ok {
		return SyncPlan{}, fmt.Errorf("%w: catalog sync", ErrUnsupported)
	}
	existing, err := s.store.PriceMappings(ctx, s.provider.Name())
	if err != nil {
		return SyncPlan{}, err
	}
	plan, err := cs.SyncCatalog(ctx, s.catalog, SyncOptions{DryRun: dryRun, Existing: existing})
	if err != nil || dryRun {
		return plan, err
	}
	err = s.store.InTx(ctx, func(ctx context.Context, _ any) error {
		for _, m := range plan.Mappings {
			if err := s.store.SavePriceMapping(ctx, m); err != nil {
				return err
			}
		}
		return nil
	})
	return plan, err
}

// SyncSubscription re-fetches one subscription, by local ID, from the
// provider and mirrors it: Reconcile for a single record.
func (s *Service) SyncSubscription(ctx context.Context, id string) (Subscription, error) {
	sub, err := s.store.Subscription(ctx, id)
	if err != nil {
		return Subscription{}, err
	}
	if sub.ProviderID == "" {
		return Subscription{}, fmt.Errorf("%w: subscription %s is a local comp", ErrUnsupported, sub.ID)
	}
	remote, err := s.provider.Subscription(ctx, sub.ProviderID)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

func (s *Service) pauser() (Pauser, error) {
	p, ok := s.provider.(Pauser)
	if !ok {
		return nil, fmt.Errorf("%w: pausing", ErrUnsupported)
	}
	return p, nil
}

// Pause stops collection on the billable's subscription until resumesAt,
// or until Unpause when resumesAt is zero.
func (s *Service) Pause(ctx context.Context, ref BillableRef, resumesAt time.Time, opts ...CallOption) (Subscription, error) {
	p, err := s.pauser()
	if err != nil {
		return Subscription{}, err
	}
	sub, err := s.providerSub(ctx, ref, callOpts(opts).name)
	if err != nil {
		return Subscription{}, err
	}
	remote, err := p.PauseSubscription(ctx, sub.ProviderID, resumesAt)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// Unpause resumes collection on a paused subscription.
func (s *Service) Unpause(ctx context.Context, ref BillableRef, opts ...CallOption) (Subscription, error) {
	p, err := s.pauser()
	if err != nil {
		return Subscription{}, err
	}
	sub, err := s.providerSub(ctx, ref, callOpts(opts).name)
	if err != nil {
		return Subscription{}, err
	}
	remote, err := p.UnpauseSubscription(ctx, sub.ProviderID)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

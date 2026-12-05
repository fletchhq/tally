package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/tally"
)

// Provider adapts a Client to tally.Provider and every capability Stripe
// has: subscriptions, metering through Billing Meters, invoices, refunds,
// payment methods, catalog sync, and listing for Reconcile. Subscriptions
// are created in flexible billing mode.
type Provider struct {
	c             *Client
	secret        string
	verify        VerifyOptions
	portalConfig  string
	productPrefix string

	mu     sync.Mutex
	meters map[string]string
}

var (
	_ tally.Provider            = (*Provider)(nil)
	_ tally.SubscriptionManager = (*Provider)(nil)
	_ tally.Meterer             = (*Provider)(nil)
	_ tally.Invoicer            = (*Provider)(nil)
	_ tally.Refunder            = (*Provider)(nil)
	_ tally.PaymentMethods      = (*Provider)(nil)
	_ tally.CatalogSyncer       = (*Provider)(nil)
	_ tally.SubscriptionLister  = (*Provider)(nil)
)

// ProviderOption configures a Provider.
type ProviderOption func(*Provider)

// WithVerifyOptions sets the webhook verification options, such as the
// tolerance or a test clock.
func WithVerifyOptions(o VerifyOptions) ProviderOption { return func(p *Provider) { p.verify = o } }

// WithPortalConfiguration sets the Billing Portal configuration ID.
func WithPortalConfiguration(id string) ProviderOption {
	return func(p *Provider) { p.portalConfig = id }
}

// WithProductPrefix sets the prefix of the product IDs SyncCatalog creates,
// one per plan: "<prefix><plan key>". The default is "tally_".
func WithProductPrefix(prefix string) ProviderOption {
	return func(p *Provider) { p.productPrefix = prefix }
}

// NewProvider returns a tally.Provider over c. webhookSecret is the
// endpoint's signing secret ("whsec_...").
func NewProvider(c *Client, webhookSecret string, opts ...ProviderOption) *Provider {
	p := &Provider{c: c, secret: webhookSecret, productPrefix: "tally_", meters: map[string]string{}}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Client returns the underlying client, for endpoints the adapter does not
// cover.
func (p *Provider) Client() *Client { return p.c }

// Name implements tally.Provider.
func (p *Provider) Name() tally.ProviderName { return tally.ProviderStripe }

func idem(key string) []RequestOption {
	if key == "" {
		return nil
	}
	return []RequestOption{WithIdempotencyKey(key)}
}

func unix(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func money(amount int64, currency string) tally.Money {
	return tally.Money{Amount: amount, Currency: strings.ToUpper(currency)}
}

func notFound(err error) error {
	var se *Error
	if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %w", tally.ErrNotFound, err)
	}
	return err
}

// EnsureCustomer implements tally.Provider. A new customer carries the
// billable in metadata, its locale, and its address when the Billable has
// them.
func (p *Provider) EnsureCustomer(ctx context.Context, b tally.Billable, existing string) (string, error) {
	cp := CustomerParams{Email: b.BillingEmail(), Name: b.BillingName()}
	if existing != "" {
		c, err := p.c.UpdateCustomer(ctx, existing, cp)
		if err != nil {
			return "", notFound(err)
		}
		return c.ID, nil
	}
	ref := b.BillableRef()
	cp.Metadata = map[string]string{tally.MetaBillable: ref.String()}
	if l, ok := b.(tally.BillingLocaler); ok && l.BillingLocale() != "" {
		cp.PreferredLocales = []string{l.BillingLocale()}
	}
	if a, ok := b.(tally.BillingAddresser); ok {
		ad := a.BillingAddress()
		cp.Address = &Address{Line1: ad.Line1, Line2: ad.Line2, City: ad.City, State: ad.State, PostalCode: ad.PostalCode, Country: ad.Country}
	}
	c, err := p.c.CreateCustomer(ctx, cp, WithIdempotencyKey(IdempotencyKeyFor("tally-customer", ref.String(), cp.Email, cp.Name)))
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

// Checkout implements tally.Provider.
func (p *Provider) Checkout(ctx context.Context, req tally.ProviderCheckout) (tally.Redirect, error) {
	cp := CheckoutParams{
		Mode: string(req.Mode), SuccessURL: req.SuccessURL, CancelURL: req.CancelURL,
		Customer: req.Customer, ClientReferenceID: req.ClientReferenceID,
		Metadata: req.Metadata, AllowPromotionCodes: req.AllowPromotionCodes, AutomaticTax: req.AutomaticTax,
		TaxIDCollection: req.TaxIDCollection, Locale: req.Locale,
	}
	if req.Customer == "" {
		cp.CustomerEmail = req.Email
	}
	if req.Mode == tally.CheckoutSubscription {
		cp.SubscriptionMetadata = req.SubscriptionMetadata
		if !req.TrialEnd.IsZero() {
			cp.TrialEnd = req.TrialEnd.Unix()
		}
	}
	for _, d := range req.Discounts {
		cp.Discounts = append(cp.Discounts, Discount{Coupon: d.Coupon, PromotionCode: d.PromotionCode})
	}
	for _, it := range req.Items {
		li := LineItem{Price: it.PriceID, Quantity: it.Quantity, Name: it.Name, Currency: it.Amount.Currency,
			UnitAmount: it.Amount.Amount, Recurring: string(it.Interval)}
		if it.PriceID != "" && it.Quantity == 0 {
			li.Metered = true
		}
		if ca := it.CustomAmount; ca != nil {
			li.CustomAmount = &CustomUnitAmount{Minimum: ca.Min.Amount, Maximum: ca.Max.Amount, Preset: ca.Suggested.Amount}
			if li.Currency == "" {
				li.Currency = ca.Suggested.Currency
			}
		}
		cp.LineItems = append(cp.LineItems, li)
	}
	s, err := p.c.CreateCheckoutSession(ctx, cp, idem(req.IdempotencyKey)...)
	if err != nil {
		return tally.Redirect{}, err
	}
	return tally.Redirect{ID: s.ID, URL: s.URL}, nil
}

// Portal implements tally.Provider.
func (p *Provider) Portal(ctx context.Context, customer, returnURL string) (tally.Redirect, error) {
	s, err := p.c.CreatePortalSession(ctx, PortalParams{Customer: customer, ReturnURL: returnURL, Configuration: p.portalConfig})
	if err != nil {
		return tally.Redirect{}, err
	}
	return tally.Redirect{ID: s.ID, URL: s.URL}, nil
}

// ToTally converts a Stripe subscription to tally's mirror form.
func ToTally(s *Subscription) tally.Subscription {
	out := tally.Subscription{
		Provider: tally.ProviderStripe, ProviderID: s.ID, ProviderCustomerID: s.Customer,
		Status: tally.Status(s.Status), TrialEndsAt: unix(s.TrialEnd), CancelAtPeriodEnd: s.CancelAtPeriodEnd,
		CanceledAt: unix(s.CanceledAt), CreatedAt: unix(s.Created), Metadata: s.Metadata, Quantity: 1,
	}
	if s.BillingMode != nil {
		out.BillingMode = s.BillingMode.Type
	}
	licensed := false
	for _, it := range s.Items.Data {
		ti := tally.SubscriptionItem{
			ProviderItemID: it.ID, ProviderPriceID: it.Price.ID, PriceLookupKey: it.Price.LookupKey,
			Quantity: it.Quantity, Metered: it.Price.Metered(), UnitAmount: money(it.Price.UnitAmount, it.Price.Currency),
		}
		if it.Price.Recurring != nil {
			ti.Interval = tally.Interval(it.Price.Recurring.Interval)
		}
		if ti.Metered {
			ti.Quantity = 0
		} else if !licensed {
			licensed, out.Quantity = true, it.Quantity
		}
		if out.CurrentPeriodEnd.IsZero() || unix(it.CurrentPeriodEnd).Before(out.CurrentPeriodEnd) {
			out.CurrentPeriodStart, out.CurrentPeriodEnd = unix(it.CurrentPeriodStart), unix(it.CurrentPeriodEnd)
		}
		out.Items = append(out.Items, ti)
	}
	switch {
	case out.Status.Ended():
		out.EndsAt = unix(s.EndedAt)
		if out.EndsAt.IsZero() {
			out.EndsAt = unix(s.CanceledAt)
		}
	case s.CancelAtPeriodEnd:
		out.EndsAt = out.CurrentPeriodEnd
	case s.CancelAt > 0:
		out.EndsAt = unix(s.CancelAt)
	}
	return out
}

// InvoiceToTally converts a Stripe invoice to tally's mirror form.
func InvoiceToTally(in *Invoice) tally.Invoice {
	return tally.Invoice{
		Provider: tally.ProviderStripe, ProviderID: in.ID, ProviderCustomerID: in.Customer,
		ProviderSubscriptionID: in.SubscriptionID(), Number: in.Number, Status: tally.InvoiceStatus(in.Status),
		Total: money(in.Total, in.Currency), AmountPaid: money(in.AmountPaid, in.Currency),
		AmountDue: money(in.AmountDue, in.Currency), AmountRefunded: money(0, in.Currency),
		HostedURL: in.HostedInvoiceURL, PDFURL: in.InvoicePDF, PeriodStart: unix(in.PeriodStart),
		PeriodEnd: unix(in.PeriodEnd), PaidAt: unix(in.StatusTransitions.PaidAt), CreatedAt: unix(in.Created),
	}
}

// Subscription implements tally.Provider.
func (p *Provider) Subscription(ctx context.Context, id string) (tally.Subscription, error) {
	s, err := p.c.GetSubscription(ctx, id)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// CheckoutSession implements tally.Provider.
func (p *Provider) CheckoutSession(ctx context.Context, id string) (tally.CheckoutResult, error) {
	s, err := p.c.GetCheckoutSession(ctx, id)
	if err != nil {
		return tally.CheckoutResult{}, notFound(err)
	}
	return tally.CheckoutResult{
		ID: s.ID, Status: s.Status, PaymentStatus: s.PaymentStatus, Customer: s.Customer,
		SubscriptionID: s.Subscription, ClientReferenceID: s.ClientReferenceID, Metadata: s.Metadata,
	}, nil
}

type decoder struct{ p *Provider }

// Webhook implements tally.Provider: Stripe-Signature verification with the
// replay window, then the event's object type and ID.
func (p *Provider) Webhook() tally.WebhookDecoder { return decoder{p} }

func (d decoder) Decode(h http.Header, body []byte) (tally.DecodedEvent, error) {
	e, err := ConstructEvent(body, h.Get("Stripe-Signature"), d.p.secret, d.p.verify)
	if err != nil {
		if errors.Is(err, ErrNoSignature) || errors.Is(err, ErrBadSignature) || errors.Is(err, ErrStale) {
			return tally.DecodedEvent{}, fmt.Errorf("%w: %w", tally.ErrBadSignature, err)
		}
		return tally.DecodedEvent{}, err
	}
	var obj struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	if err := json.Unmarshal(e.Data.Object, &obj); err != nil {
		return tally.DecodedEvent{}, fmt.Errorf("stripe: event %s object: %w", e.ID, err)
	}
	ot := tally.ObjectOther
	switch obj.Object {
	case "subscription":
		ot = tally.ObjectSubscription
	case "invoice":
		ot = tally.ObjectInvoice
	case "checkout.session":
		ot = tally.ObjectCheckoutSession
	case "customer":
		ot = tally.ObjectCustomer
	}
	return tally.DecodedEvent{ID: e.ID, Type: e.Type, ObjectType: ot, ObjectID: obj.ID, Created: unix(e.Created)}, nil
}

func proration(pr tally.Proration) string {
	switch pr {
	case tally.ProrationNone:
		return "none"
	case tally.ProrationNow:
		return "always_invoice"
	}
	return "create_prorations"
}

func createItems(prices []tally.SubscriptionPrice) []SubscriptionItemParams {
	out := make([]SubscriptionItemParams, 0, len(prices))
	for _, sp := range prices {
		it := SubscriptionItemParams{Price: sp.PriceID}
		if !sp.Metered {
			it.Quantity = max(1, sp.Quantity)
		}
		out = append(out, it)
	}
	return out
}

func cardError(err error) error {
	var se *Error
	if errors.As(err, &se) && se.Type == "card_error" {
		return fmt.Errorf("%w: %w", tally.ErrCardDeclined, err)
	}
	return err
}

// CreateSubscription implements tally.SubscriptionManager. It charges the
// stored payment method with payment_behavior=allow_incomplete: when the
// first payment needs authentication or fails, the subscription is
// incomplete and the error is an *tally.ActionRequired pointing at the
// hosted invoice, where the customer confirms or pays.
func (p *Provider) CreateSubscription(ctx context.Context, req tally.CreateSubscription) (tally.Subscription, error) {
	sp := SubscriptionParams{
		Customer: req.Customer, Items: createItems(req.Prices), DefaultPaymentMethod: req.PaymentMethod,
		PaymentBehavior: "allow_incomplete", BillingMode: "flexible", AutomaticTax: req.AutomaticTax,
		Metadata: req.Metadata, Expand: []string{"latest_invoice.confirmation_secret"},
	}
	if !req.TrialEnd.IsZero() {
		sp.TrialEnd = req.TrialEnd.Unix()
	}
	for _, d := range req.Discounts {
		sp.Discounts = append(sp.Discounts, Discount{Coupon: d.Coupon, PromotionCode: d.PromotionCode})
	}
	s, err := p.c.CreateSubscription(ctx, sp, idem(req.IdempotencyKey)...)
	if err != nil {
		return tally.Subscription{}, cardError(err)
	}
	out := ToTally(s)
	if s.Status == string(tally.StatusIncomplete) {
		ar := &tally.ActionRequired{SubscriptionID: s.ID}
		if inv := s.LatestInvoice.Object; inv != nil {
			ar.URL = inv.HostedInvoiceURL
			if inv.ConfirmationSecret != nil {
				ar.ClientSecret = inv.ConfirmationSecret.ClientSecret
			}
		}
		return out, ar
	}
	return out, nil
}

// swapItems maps a target price set onto a subscription's items: unchanged
// prices are kept, a licensed item changes price in place, and metered
// items are added new and the old ones deleted, never cleared.
func (p *Provider) swapItems(s *Subscription, prices []tally.SubscriptionPrice) []SubscriptionItemParams {
	old := s.Items.Data
	used := make([]bool, len(old))
	var out []SubscriptionItemParams
	for _, sp := range prices {
		idx := -1
		for i, it := range old {
			if !used[i] && it.Price.ID == sp.PriceID {
				idx = i
				break
			}
		}
		if idx < 0 && !sp.Metered {
			for i, it := range old {
				if !used[i] && !it.Price.Metered() {
					idx = i
					break
				}
			}
		}
		it := SubscriptionItemParams{Price: sp.PriceID}
		if !sp.Metered {
			it.Quantity = max(1, sp.Quantity)
		}
		if idx >= 0 {
			used[idx] = true
			it.ID = old[idx].ID
		}
		out = append(out, it)
	}
	for i, it := range old {
		if !used[i] {
			out = append(out, SubscriptionItemParams{ID: it.ID, Deleted: true})
		}
	}
	return out
}

// SwapSubscription implements tally.SubscriptionManager.
func (p *Provider) SwapSubscription(ctx context.Context, req tally.SwapRequest) (tally.Subscription, error) {
	cur, err := p.c.GetSubscription(ctx, req.SubscriptionID)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	s, err := p.c.UpdateSubscription(ctx, req.SubscriptionID, SubscriptionParams{
		Items: p.swapItems(cur, req.Prices), ProrationBehavior: proration(req.Proration),
		BillingCycleAnchorNow: req.ResetBillingCycle, Metadata: req.Metadata,
	}, idem(req.IdempotencyKey)...)
	if err != nil {
		return tally.Subscription{}, cardError(err)
	}
	return ToTally(s), nil
}

func previewToTally(in *Invoice) tally.InvoicePreview {
	pv := tally.InvoicePreview{
		Subtotal: money(in.Subtotal, in.Currency), Total: money(in.Total, in.Currency),
		AmountDue: money(in.AmountDue, in.Currency), PeriodEnd: unix(in.PeriodEnd),
	}
	for _, l := range in.Lines.Data {
		line := tally.InvoiceLine{Description: l.Description, Amount: money(l.Amount, l.Currency), Quantity: l.Quantity}
		if l.Parent != nil && l.Parent.SubscriptionItemDetails != nil {
			line.Proration = l.Parent.SubscriptionItemDetails.Proration
		}
		pv.Lines = append(pv.Lines, line)
	}
	return pv
}

// PreviewSwap implements tally.SubscriptionManager through
// /v1/invoices/create_preview.
func (p *Provider) PreviewSwap(ctx context.Context, req tally.SwapRequest) (tally.InvoicePreview, error) {
	cur, err := p.c.GetSubscription(ctx, req.SubscriptionID)
	if err != nil {
		return tally.InvoicePreview{}, notFound(err)
	}
	in, err := p.c.CreateInvoicePreview(ctx, InvoicePreviewParams{
		Customer: cur.Customer, Subscription: cur.ID, Items: p.swapItems(cur, req.Prices),
		ProrationBehavior: proration(req.Proration), BillingCycleAnchorNow: req.ResetBillingCycle,
	})
	if err != nil {
		return tally.InvoicePreview{}, err
	}
	return previewToTally(in), nil
}

// UpdateQuantity implements tally.SubscriptionManager on the licensed item.
func (p *Provider) UpdateQuantity(ctx context.Context, id string, qty int64, pr tally.Proration, key string) (tally.Subscription, error) {
	cur, err := p.c.GetSubscription(ctx, id)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	for _, it := range cur.Items.Data {
		if it.Price.Metered() {
			continue
		}
		s, err := p.c.UpdateSubscription(ctx, id, SubscriptionParams{
			Items: []SubscriptionItemParams{{ID: it.ID, Quantity: qty}}, ProrationBehavior: proration(pr),
		}, idem(key)...)
		if err != nil {
			return tally.Subscription{}, cardError(err)
		}
		return ToTally(s), nil
	}
	return tally.Subscription{}, fmt.Errorf("stripe: subscription %s has no licensed item", id)
}

// CancelSubscription implements tally.SubscriptionManager.
func (p *Provider) CancelSubscription(ctx context.Context, id string, atPeriodEnd bool) (tally.Subscription, error) {
	var s *Subscription
	var err error
	if atPeriodEnd {
		yes := true
		s, err = p.c.UpdateSubscription(ctx, id, SubscriptionParams{CancelAtPeriodEnd: &yes})
	} else {
		s, err = p.c.CancelSubscription(ctx, id)
	}
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// ResumeSubscription implements tally.SubscriptionManager.
func (p *Provider) ResumeSubscription(ctx context.Context, id string) (tally.Subscription, error) {
	no := false
	s, err := p.c.UpdateSubscription(ctx, id, SubscriptionParams{CancelAtPeriodEnd: &no})
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// ExtendTrial implements tally.SubscriptionManager.
func (p *Provider) ExtendTrial(ctx context.Context, id string, until time.Time) (tally.Subscription, error) {
	s, err := p.c.UpdateSubscription(ctx, id, SubscriptionParams{TrialEnd: until.Unix(), ProrationBehavior: "none"})
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// ReportUsage implements tally.Meterer with a Billing Meter event. A
// repeated Identifier that Stripe reports as a duplicate is success.
func (p *Provider) ReportUsage(ctx context.Context, e tally.MeterEvent) error {
	mp := MeterEventParams{EventName: e.EventName, Customer: e.Customer, Value: e.Quantity, Identifier: e.Identifier}
	if !e.Timestamp.IsZero() {
		mp.Timestamp = e.Timestamp.Unix()
	}
	_, err := p.c.CreateMeterEvent(ctx, mp)
	var se *Error
	if errors.As(err, &se) && se.Code == "resource_already_exists" {
		return nil
	}
	return err
}

func (p *Provider) meterIDs(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	after := ""
	for {
		l, err := p.c.ListMeters(ctx, 100, after)
		if err != nil {
			return nil, err
		}
		for _, m := range l.Data {
			if m.Status != "inactive" {
				out[m.EventName] = m.ID
			}
			after = m.ID
		}
		if !l.HasMore || len(l.Data) == 0 {
			return out, nil
		}
	}
}

func (p *Provider) meterID(ctx context.Context, event string) (string, error) {
	p.mu.Lock()
	id, ok := p.meters[event]
	p.mu.Unlock()
	if ok {
		return id, nil
	}
	ids, err := p.meterIDs(ctx)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, v := range ids {
		p.meters[k] = v
	}
	if id, ok = p.meters[event]; !ok {
		return "", fmt.Errorf("%w: meter for event %q", tally.ErrNotFound, event)
	}
	return id, nil
}

// UsageSummary implements tally.Meterer with meter event summaries.
func (p *Provider) UsageSummary(ctx context.Context, q tally.UsageQuery) (tally.UsageSummary, error) {
	id, err := p.meterID(ctx, q.EventName)
	if err != nil {
		return tally.UsageSummary{}, err
	}
	l, err := p.c.MeterEventSummaries(ctx, id, q.Customer, q.Start.Unix(), q.End.Unix())
	if err != nil {
		return tally.UsageSummary{}, err
	}
	var sum float64
	for _, s := range l.Data {
		sum += s.AggregatedValue
	}
	return tally.UsageSummary{Meter: q.EventName, Quantity: int64(sum), Start: q.Start, End: q.End}, nil
}

// Invoices implements tally.Invoicer.
func (p *Provider) Invoices(ctx context.Context, customer string, pg tally.Page) ([]tally.Invoice, error) {
	l, err := p.c.ListInvoices(ctx, ListInvoicesParams{Customer: customer, Limit: pg.Limit, StartingAfter: pg.After})
	if err != nil {
		return nil, err
	}
	out := make([]tally.Invoice, 0, len(l.Data))
	for i := range l.Data {
		out = append(out, InvoiceToTally(&l.Data[i]))
	}
	return out, nil
}

// Invoice implements tally.Invoicer.
func (p *Provider) Invoice(ctx context.Context, id string) (tally.Invoice, error) {
	in, err := p.c.GetInvoice(ctx, id)
	if err != nil {
		return tally.Invoice{}, notFound(err)
	}
	return InvoiceToTally(in), nil
}

// UpcomingInvoice implements tally.Invoicer.
func (p *Provider) UpcomingInvoice(ctx context.Context, customer, subscriptionID string) (tally.InvoicePreview, error) {
	in, err := p.c.CreateInvoicePreview(ctx, InvoicePreviewParams{Customer: customer, Subscription: subscriptionID})
	if err != nil {
		return tally.InvoicePreview{}, err
	}
	return previewToTally(in), nil
}

var refundReasons = map[string]bool{"duplicate": true, "fraudulent": true, "requested_by_customer": true}

// Refund implements tally.Refunder: it refunds the invoice's paid payment
// intent. Reasons Stripe does not accept go into metadata.
func (p *Provider) Refund(ctx context.Context, req tally.RefundRequest) (tally.Refund, error) {
	in, err := p.c.GetInvoice(ctx, req.Invoice, "payments")
	if err != nil {
		return tally.Refund{}, notFound(err)
	}
	if !strings.EqualFold(in.Currency, req.Amount.Currency) {
		return tally.Refund{}, fmt.Errorf("%w: invoice %s is in %s", tally.ErrRefundTooLarge, in.ID, in.Currency)
	}
	var pi string
	if in.Payments != nil {
		for _, pay := range in.Payments.Data {
			if pay.Status == "paid" && pay.Payment.PaymentIntent != "" {
				pi = pay.Payment.PaymentIntent
				break
			}
		}
	}
	if pi == "" {
		return tally.Refund{}, fmt.Errorf("stripe: invoice %s has no paid payment to refund", in.ID)
	}
	rp := RefundParams{PaymentIntent: pi, Amount: req.Amount.Amount, Metadata: map[string]string{"tally_invoice": in.ID}}
	if refundReasons[req.Reason] {
		rp.Reason = req.Reason
	} else if req.Reason != "" {
		rp.Metadata["reason"] = req.Reason
	}
	r, err := p.c.CreateRefund(ctx, rp, idem(req.IdempotencyKey)...)
	if err != nil {
		var se *Error
		if errors.As(err, &se) && se.StatusCode == http.StatusBadRequest && se.Code == "charge_exceeds_refundable_amount" {
			return tally.Refund{}, fmt.Errorf("%w: %w", tally.ErrRefundTooLarge, err)
		}
		return tally.Refund{}, err
	}
	return tally.Refund{ID: r.ID, Invoice: in.ID, Amount: money(r.Amount, r.Currency), Status: r.Status}, nil
}

// DefaultPaymentMethod implements tally.PaymentMethods from the customer's
// invoice settings.
func (p *Provider) DefaultPaymentMethod(ctx context.Context, customer string) (*tally.PaymentMethod, error) {
	c, err := p.c.GetCustomer(ctx, customer, "invoice_settings.default_payment_method")
	if err != nil {
		return nil, notFound(err)
	}
	pm := c.InvoiceSettings.DefaultPaymentMethod.Object
	if pm == nil {
		return nil, nil
	}
	out := &tally.PaymentMethod{Type: pm.Type}
	if pm.Card != nil {
		out.Brand, out.Last4, out.ExpMonth, out.ExpYear = pm.Card.Brand, pm.Card.Last4, pm.Card.ExpMonth, pm.Card.ExpYear
	}
	return out, nil
}

func (p *Provider) activePrices(ctx context.Context, keys []string) (map[string]Price, error) {
	out := map[string]Price{}
	yes := true
	for len(keys) > 0 {
		n := min(10, len(keys))
		l, err := p.c.ListPrices(ctx, ListPricesParams{LookupKeys: keys[:n], Active: &yes, Limit: 100})
		if err != nil {
			return nil, err
		}
		for _, pr := range l.Data {
			out[pr.LookupKey] = pr
		}
		keys = keys[n:]
	}
	return out, nil
}

func (p *Provider) ensureProduct(ctx context.Context, d *tally.PlanDef) (string, error) {
	id := p.productPrefix + d.Key
	if _, err := p.c.GetProduct(ctx, id); err == nil {
		return id, nil
	} else if !errors.Is(notFound(err), tally.ErrNotFound) {
		return "", err
	}
	_, err := p.c.CreateProduct(ctx, ProductParams{ID: id, Name: d.Name, Description: d.Description, Metadata: map[string]string{"tally_plan": d.Key}},
		WithIdempotencyKey(IdempotencyKeyFor("tally-product", id)))
	return id, err
}

// SyncCatalog implements tally.CatalogSyncer. Each plan is a product with
// ID <prefix><plan>; each catalog price is a Stripe price with the catalog
// lookup key, found by lookup key or created. Metered prices get a billing
// meter per event name. Mapped prices missing from the catalog are
// archived, never deleted.
func (p *Provider) SyncCatalog(ctx context.Context, c *tally.Catalog, opts tally.SyncOptions) (tally.SyncPlan, error) {
	var keys []string
	for _, d := range c.Prices() {
		keys = append(keys, d.LookupKey())
	}
	existing, err := p.activePrices(ctx, keys)
	if err != nil {
		return tally.SyncPlan{}, err
	}
	meters, err := p.meterIDs(ctx)
	if err != nil {
		return tally.SyncPlan{}, err
	}
	products := map[string]string{}
	var plan tally.SyncPlan
	for _, d := range c.Prices() {
		key := d.LookupKey()
		if pr, ok := existing[key]; ok {
			plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncKeep, LookupKey: key, ProviderPriceID: pr.ID})
			plan.Mappings = append(plan.Mappings, tally.PriceMapping{LookupKey: key, Provider: tally.ProviderStripe, ProviderPriceID: pr.ID, ProviderProductID: pr.Product, Active: true})
			continue
		}
		m := tally.PriceMapping{LookupKey: key, Provider: tally.ProviderStripe, Active: true}
		if !opts.DryRun {
			pr, err := p.createPrice(ctx, c, d, products, meters)
			if err != nil {
				return plan, err
			}
			m.ProviderPriceID, m.ProviderProductID = pr.ID, pr.Product
		}
		plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncCreate, LookupKey: key, ProviderPriceID: m.ProviderPriceID})
		plan.Mappings = append(plan.Mappings, m)
	}
	for _, m := range opts.Existing {
		if _, ok := c.Price(m.LookupKey); ok || !m.Active || m.ProviderPriceID == "" {
			continue
		}
		plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncArchive, LookupKey: m.LookupKey, ProviderPriceID: m.ProviderPriceID})
		if !opts.DryRun {
			if _, err := p.c.ArchivePrice(ctx, m.ProviderPriceID); err != nil {
				return plan, err
			}
		}
		m.Active = false
		plan.Mappings = append(plan.Mappings, m)
	}
	return plan, nil
}

func (p *Provider) createPrice(ctx context.Context, c *tally.Catalog, d *tally.PriceDef, products, meters map[string]string) (*Price, error) {
	prod, ok := products[d.Plan]
	if !ok {
		def, _ := c.Plan(d.Plan)
		var err error
		if prod, err = p.ensureProduct(ctx, def); err != nil {
			return nil, err
		}
		products[d.Plan] = prod
	}
	pp := PriceParams{
		Product: prod, Currency: d.Currency(), UnitAmount: d.Amount.Amount, LookupKey: d.LookupKey(),
		Recurring: &Recurring{Interval: string(d.Interval)},
		Metadata:  map[string]string{"tally_plan": d.Plan, "tally_version": strconv.Itoa(d.Version)},
	}
	if d.Metered {
		mid, ok := meters[d.MeterEvent]
		if !ok {
			m, err := p.c.CreateMeter(ctx, d.MeterKey, d.MeterEvent, WithIdempotencyKey(IdempotencyKeyFor("tally-meter", d.MeterEvent)))
			if err != nil {
				return nil, err
			}
			mid, meters[d.MeterEvent] = m.ID, m.ID
		}
		pp.UnitAmount = d.UnitAmount.Amount
		pp.Recurring.UsageType, pp.Recurring.Meter = "metered", mid
	}
	return p.c.CreatePrice(ctx, pp, WithIdempotencyKey(IdempotencyKeyFor("tally-price", d.LookupKey())))
}

// ListSubscriptionsSince implements tally.SubscriptionLister with
// status=all and created[gte]. Stripe cannot filter by update time, so
// Reconcile re-fetches the subscriptions it already mirrors separately.
func (p *Provider) ListSubscriptionsSince(ctx context.Context, since time.Time, fn func(tally.Subscription) error) error {
	lp := ListSubscriptionsParams{Status: "all", Limit: 100}
	if !since.IsZero() {
		lp.CreatedGTE = since.Unix()
	}
	for {
		l, err := p.c.ListSubscriptions(ctx, lp)
		if err != nil {
			return err
		}
		for i := range l.Data {
			if err := fn(ToTally(&l.Data[i])); err != nil {
				return err
			}
			lp.StartingAfter = l.Data[i].ID
		}
		if !l.HasMore || len(l.Data) == 0 {
			return nil
		}
	}
}

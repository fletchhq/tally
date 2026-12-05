package paddle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/tally"
)

// Custom data keys tally writes on Paddle objects.
const (
	CustomLookupKey = "tally_lookup_key"
	CustomPlan      = "tally_plan"
	CustomVersion   = "tally_version"
	CustomMetered   = "tally_metered"
	// CustomTrialEnd is a Unix time on a transaction: the subscription it
	// creates starts a trial that ends then. Paddle itself takes trials
	// from the price; this key asks for a per-subscription end date.
	CustomTrialEnd = "tally_trial_end"
	// CustomClientReference carries ProviderCheckout.ClientReferenceID.
	CustomClientReference = "tally_client_reference_id"
)

// Provider adapts a Client to tally.Provider and the capabilities Paddle
// has: subscriptions, MoR invoices with tax and hosted PDFs, refunds as
// adjustments, payment methods, catalog sync, pause, and listing for
// Reconcile. Paddle has no usage metering, so Provider is not a
// tally.Meterer.
type Provider struct {
	c           *Client
	secret      string
	verify      VerifyOptions
	checkoutURL string
}

var (
	_ tally.Provider            = (*Provider)(nil)
	_ tally.SubscriptionManager = (*Provider)(nil)
	_ tally.Invoicer            = (*Provider)(nil)
	_ tally.Refunder            = (*Provider)(nil)
	_ tally.PaymentMethods      = (*Provider)(nil)
	_ tally.CatalogSyncer       = (*Provider)(nil)
	_ tally.Pauser              = (*Provider)(nil)
	_ tally.SubscriptionLister  = (*Provider)(nil)
)

// ProviderOption configures a Provider.
type ProviderOption func(*Provider)

// WithVerifyOptions sets the webhook verification options, such as the
// tolerance or a test clock.
func WithVerifyOptions(o VerifyOptions) ProviderOption { return func(p *Provider) { p.verify = o } }

// WithCheckoutURL sets the page on an approved domain that hosts Paddle.js,
// where a transaction's hosted checkout opens. Without it Checkout uses
// the request's SuccessURL.
func WithCheckoutURL(u string) ProviderOption { return func(p *Provider) { p.checkoutURL = u } }

// NewProvider returns a tally.Provider over c. webhookSecret is the
// notification destination's secret key.
func NewProvider(c *Client, webhookSecret string, opts ...ProviderOption) *Provider {
	p := &Provider{c: c, secret: webhookSecret}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Client returns the underlying client, for endpoints the adapter does not
// cover.
func (p *Provider) Client() *Client { return p.c }

// Name implements tally.Provider.
func (p *Provider) Name() tally.ProviderName { return tally.ProviderPaddle }

func money(amount Minor, currency string) tally.Money {
	return tally.Money{Amount: int64(amount), Currency: strings.ToUpper(currency)}
}

func notFound(err error) error {
	var pe *Error
	if errors.As(err, &pe) && pe.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %w", tally.ErrNotFound, err)
	}
	return err
}

func merge(maps ...map[string]string) CustomData {
	out := CustomData{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var customerID = regexp.MustCompile(`ctm_[0-9a-zA-Z]+`)

// ConflictingCustomer returns the ID of the customer that holds the email
// when err is Paddle's duplicate-customer conflict.
func ConflictingCustomer(err error) (string, bool) {
	var pe *Error
	if !errors.As(err, &pe) || pe.StatusCode != http.StatusConflict {
		return "", false
	}
	id := customerID.FindString(pe.Detail)
	return id, id != ""
}

// EnsureCustomer implements tally.Provider. A new customer carries the
// billable in custom data. When Paddle reports the email is taken, the
// existing customer is adopted unless it belongs to another billable.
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
	cp.CustomData = CustomData{tally.MetaBillable: ref.String()}
	if l, ok := b.(tally.BillingLocaler); ok && l.BillingLocale() != "" {
		cp.Locale = l.BillingLocale()
	}
	c, err := p.c.CreateCustomer(ctx, cp)
	if err == nil {
		return c.ID, nil
	}
	id, ok := ConflictingCustomer(err)
	if !ok {
		return "", err
	}
	cur, gerr := p.c.GetCustomer(ctx, id)
	if gerr != nil {
		return "", gerr
	}
	if owner := cur.CustomData[tally.MetaBillable]; owner != "" && owner != ref.String() {
		return "", fmt.Errorf("paddle: email %s belongs to customer %s of another billable", cp.Email, id)
	}
	cp.CustomData = CustomData{tally.MetaBillable: ref.String()}
	if _, err := p.c.UpdateCustomer(ctx, id, cp); err != nil {
		return "", err
	}
	return id, nil
}

func adHoc(it tally.CheckoutItem) (TransactionItem, error) {
	amount := it.Amount
	cd := CustomData(nil)
	if ca := it.CustomAmount; ca != nil {
		if amount.Amount == 0 {
			amount = ca.Suggested
		}
		cd = CustomData{"tally_custom_min": strconv.FormatInt(ca.Min.Amount, 10), "tally_custom_max": strconv.FormatInt(ca.Max.Amount, 10)}
	}
	if it.Name == "" || amount.Currency == "" || amount.Amount <= 0 {
		return TransactionItem{}, errors.New("paddle: an item needs a PriceID or a Name and an Amount")
	}
	np := &NonCatalogPrice{Description: it.Name, Name: it.Name, CustomData: cd,
		UnitPrice: UnitPrice{Amount: Minor(amount.Amount), CurrencyCode: strings.ToUpper(amount.Currency)}}
	np.Product.Name, np.Product.TaxCategory = it.Name, "standard"
	if it.Interval != "" {
		np.BillingCycle = &Cycle{Interval: string(it.Interval), Frequency: 1}
	}
	return TransactionItem{Price: np, Quantity: max(1, it.Quantity)}, nil
}

// Checkout implements tally.Provider with a transaction whose hosted
// checkout URL the customer pays at. Paddle has no setup-only checkout:
// CheckoutSetup returns tally.ErrUnsupported; use Portal or
// PaymentMethodUpdate instead.
func (p *Provider) Checkout(ctx context.Context, req tally.ProviderCheckout) (tally.Redirect, error) {
	if req.Mode == tally.CheckoutSetup {
		return tally.Redirect{}, tally.ErrUnsupported
	}
	if len(req.Items) == 0 {
		return tally.Redirect{}, errors.New("paddle: checkout needs at least one item")
	}
	tp := TransactionParams{CustomerID: req.Customer, CollectionMode: "automatic"}
	extra := map[string]string{}
	if req.ClientReferenceID != "" {
		extra[CustomClientReference] = req.ClientReferenceID
	}
	if !req.TrialEnd.IsZero() {
		extra[CustomTrialEnd] = strconv.FormatInt(req.TrialEnd.Unix(), 10)
	}
	tp.CustomData = merge(req.Metadata, req.SubscriptionMetadata, extra)
	for _, it := range req.Items {
		if it.PriceID != "" {
			tp.Items = append(tp.Items, TransactionItem{PriceID: it.PriceID, Quantity: max(1, it.Quantity)})
			continue
		}
		ti, err := adHoc(it)
		if err != nil {
			return tally.Redirect{}, err
		}
		tp.Items = append(tp.Items, ti)
	}
	for _, d := range req.Discounts {
		if id := cmpOr(d.Coupon, d.PromotionCode); id != "" {
			tp.DiscountID = id
			break
		}
	}
	tp.Checkout = &CheckoutSettings{URL: cmpOr(p.checkoutURL, req.SuccessURL)}
	tx, err := p.c.CreateTransaction(ctx, tp)
	if err != nil {
		return tally.Redirect{}, err
	}
	return tally.Redirect{ID: tx.ID, URL: tx.CheckoutURL()}, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Portal implements tally.Provider with a customer portal session. Paddle's
// portal has no return URL.
func (p *Provider) Portal(ctx context.Context, customer, _ string) (tally.Redirect, error) {
	s, err := p.c.CreatePortalSession(ctx, customer)
	if err != nil {
		return tally.Redirect{}, notFound(err)
	}
	return tally.Redirect{ID: s.ID, URL: s.URLs.General.Overview}, nil
}

// PaymentMethodUpdate returns Paddle's hosted page where the customer
// replaces a subscription's payment method.
func (p *Provider) PaymentMethodUpdate(ctx context.Context, subscriptionID string) (tally.Redirect, error) {
	tx, err := p.c.GetPaymentMethodUpdateTransaction(ctx, subscriptionID)
	if err != nil {
		return tally.Redirect{}, notFound(err)
	}
	return tally.Redirect{ID: tx.ID, URL: tx.CheckoutURL()}, nil
}

func utc(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

// ToTally converts a Paddle subscription to tally's mirror form.
func ToTally(s *Subscription) tally.Subscription {
	out := tally.Subscription{
		Provider: tally.ProviderPaddle, ProviderID: s.ID, ProviderCustomerID: s.CustomerID,
		Status: tally.Status(s.Status), CreatedAt: utc(s.CreatedAt), Quantity: 1, Metadata: map[string]string(s.CustomData),
	}
	if s.Status == "paused" {
		out.Status = tally.StatusPaused
	}
	licensed := false
	for _, it := range s.Items {
		if it.Status == "inactive" {
			continue
		}
		ti := tally.SubscriptionItem{
			ProviderPriceID: it.Price.ID, PriceLookupKey: it.Price.CustomData[CustomLookupKey], Quantity: it.Quantity,
			Metered: it.Price.CustomData[CustomMetered] == "true", UnitAmount: money(it.Price.UnitPrice.Amount, it.Price.UnitPrice.CurrencyCode),
		}
		if it.Price.BillingCycle != nil {
			ti.Interval = tally.Interval(it.Price.BillingCycle.Interval)
		}
		if ti.Metered {
			ti.Quantity = 0
		} else if !licensed {
			licensed, out.Quantity = true, it.Quantity
		}
		if it.TrialDates != nil && !it.TrialDates.EndsAt.IsZero() && out.TrialEndsAt.IsZero() {
			out.TrialEndsAt = utc(it.TrialDates.EndsAt)
		}
		out.Items = append(out.Items, ti)
	}
	if cp := s.CurrentBillingPeriod; cp != nil {
		out.CurrentPeriodStart, out.CurrentPeriodEnd = utc(cp.StartsAt), utc(cp.EndsAt)
	}
	sc := s.ScheduledChange
	switch {
	case out.Status.Ended():
		out.CanceledAt = utc(s.CanceledAt)
		out.EndsAt = out.CanceledAt
	case sc != nil && sc.Action == "cancel":
		out.CancelAtPeriodEnd = true
		out.EndsAt = utc(sc.EffectiveAt)
	}
	return out
}

func invoiceStatus(s string) tally.InvoiceStatus {
	switch s {
	case "draft":
		return tally.InvoiceDraft
	case "paid", "completed":
		return tally.InvoicePaidStatus
	case "canceled":
		return tally.InvoiceVoid
	}
	return tally.InvoiceOpen
}

// InvoiceToTally converts a Paddle transaction to tally's mirror form. Total
// is the grand total the customer pays, tax included; pdfURL is the hosted
// invoice PDF ("" when there is none).
func InvoiceToTally(tx *Transaction, pdfURL string) tally.Invoice {
	cur := cmpOr(tx.Details.Totals.CurrencyCode, tx.CurrencyCode)
	total := tx.Details.Totals.GrandTotal
	in := tally.Invoice{
		Provider: tally.ProviderPaddle, ProviderID: tx.ID, ProviderCustomerID: tx.CustomerID,
		ProviderSubscriptionID: tx.SubscriptionID, Number: tx.InvoiceNumber, Status: invoiceStatus(tx.Status),
		Total: money(total, cur), AmountPaid: money(0, cur), AmountDue: money(0, cur), AmountRefunded: money(0, cur),
		PDFURL: pdfURL, CreatedAt: utc(tx.CreatedAt),
	}
	switch in.Status {
	case tally.InvoicePaidStatus:
		in.AmountPaid, in.PaidAt = money(total, cur), utc(tx.BilledAt)
	case tally.InvoiceOpen:
		in.AmountDue, in.HostedURL = money(total, cur), tx.CheckoutURL()
	}
	if bp := tx.BillingPeriod; bp != nil {
		in.PeriodStart, in.PeriodEnd = utc(bp.StartsAt), utc(bp.EndsAt)
	}
	return in
}

// TaxLine is the tax Paddle collected at one rate.
type TaxLine struct {
	// Rate is the tax rate as a decimal string, such as "0.2".
	Rate string
	Tax  tally.Money
}

// InvoiceDetail is an invoice with the merchant-of-record breakdown: Paddle
// collects and remits the tax, so the customer's Total includes it.
type InvoiceDetail struct {
	tally.Invoice
	Subtotal tally.Money
	Discount tally.Money
	Tax      tally.Money
	// GrandTotal is what the customer pays: Subtotal - Discount + Tax.
	GrandTotal tally.Money
	TaxRates   []TaxLine
}

func detailOf(tx *Transaction, in tally.Invoice) InvoiceDetail {
	t := tx.Details.Totals
	cur := cmpOr(t.CurrencyCode, tx.CurrencyCode)
	d := InvoiceDetail{Invoice: in, Subtotal: money(t.Subtotal, cur), Discount: money(t.Discount, cur),
		Tax: money(t.Tax, cur), GrandTotal: money(t.GrandTotal, cur)}
	for _, r := range tx.Details.TaxRatesUsed {
		d.TaxRates = append(d.TaxRates, TaxLine{Rate: r.TaxRate, Tax: money(r.Totals.Tax, cur)})
	}
	return d
}

func hasInvoice(tx *Transaction) bool { return tx.InvoiceNumber != "" }

func (p *Provider) invoiceOf(ctx context.Context, tx *Transaction) (tally.Invoice, error) {
	pdf := ""
	if hasInvoice(tx) {
		var err error
		if pdf, err = p.c.GetTransactionInvoice(ctx, tx.ID); err != nil {
			return tally.Invoice{}, notFound(err)
		}
	}
	return InvoiceToTally(tx, pdf), nil
}

// InvoiceDetail returns an invoice with its tax breakdown.
func (p *Provider) InvoiceDetail(ctx context.Context, id string) (InvoiceDetail, error) {
	tx, err := p.c.GetTransaction(ctx, id)
	if err != nil {
		return InvoiceDetail{}, notFound(err)
	}
	in, err := p.invoiceOf(ctx, tx)
	if err != nil {
		return InvoiceDetail{}, err
	}
	return detailOf(tx, in), nil
}

// Subscription implements tally.Provider.
func (p *Provider) Subscription(ctx context.Context, id string) (tally.Subscription, error) {
	s, err := p.c.GetSubscription(ctx, id)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// CheckoutSession implements tally.Provider over the checkout's transaction.
func (p *Provider) CheckoutSession(ctx context.Context, id string) (tally.CheckoutResult, error) {
	tx, err := p.c.GetTransaction(ctx, id)
	if err != nil {
		return tally.CheckoutResult{}, notFound(err)
	}
	res := tally.CheckoutResult{ID: tx.ID, Status: "open", PaymentStatus: "unpaid", Customer: tx.CustomerID,
		SubscriptionID: tx.SubscriptionID, ClientReferenceID: tx.CustomData[CustomClientReference], Metadata: map[string]string(tx.CustomData)}
	switch tx.Status {
	case "completed", "paid":
		res.Status, res.PaymentStatus = "complete", "paid"
	case "canceled":
		res.Status = "expired"
	}
	return res, nil
}

type decoder struct{ p *Provider }

// Webhook implements tally.Provider: Paddle-Signature verification with the
// replay window, then the event's object type and ID.
func (p *Provider) Webhook() tally.WebhookDecoder { return decoder{p} }

func objectTypeOf(eventType string) tally.ObjectType {
	segs := strings.Split(eventType, ".")
	switch {
	case slices.Contains(segs, "subscription"):
		return tally.ObjectSubscription
	case slices.Contains(segs, "transaction"):
		return tally.ObjectInvoice
	case slices.Contains(segs, "customer"):
		return tally.ObjectCustomer
	}
	return tally.ObjectOther
}

func (d decoder) Decode(h http.Header, body []byte) (tally.DecodedEvent, error) {
	e, err := ConstructEvent(body, h.Get("Paddle-Signature"), d.p.secret, d.p.verify)
	if err != nil {
		if errors.Is(err, ErrNoSignature) || errors.Is(err, ErrBadSignature) || errors.Is(err, ErrStale) {
			return tally.DecodedEvent{}, fmt.Errorf("%w: %w", tally.ErrBadSignature, err)
		}
		return tally.DecodedEvent{}, err
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(e.Data, &obj); err != nil {
		return tally.DecodedEvent{}, fmt.Errorf("paddle: event %s data: %w", e.EventID, err)
	}
	typ := e.EventType
	if typ == "transaction.payment_failed" {
		typ = tally.EventInvoicePaymentFailed
	}
	return tally.DecodedEvent{ID: e.EventID, Type: typ, ObjectType: objectTypeOf(e.EventType), ObjectID: obj.ID, Created: utc(e.OccurredAt)}, nil
}

func prorationMode(pr tally.Proration, reset bool) string {
	switch {
	case reset:
		return FullImmediately
	case pr == tally.ProrationNone:
		return DoNotBill
	case pr == tally.ProrationNow:
		return ProratedImmediately
	}
	return ProratedNextBillingPeriod
}

func itemParams(prices []tally.SubscriptionPrice) []SubscriptionItemParams {
	out := make([]SubscriptionItemParams, 0, len(prices))
	for _, sp := range prices {
		out = append(out, SubscriptionItemParams{PriceID: sp.PriceID, Quantity: max(1, sp.Quantity)})
	}
	return out
}

func txItems(prices []tally.SubscriptionPrice) []TransactionItem {
	out := make([]TransactionItem, 0, len(prices))
	for _, sp := range prices {
		out = append(out, TransactionItem{PriceID: sp.PriceID, Quantity: max(1, sp.Quantity)})
	}
	return out
}

// CreateSubscription implements tally.SubscriptionManager. Paddle creates
// subscriptions from transactions: this creates an automatically collected
// transaction, which Paddle charges to the customer's saved payment method.
// When the charge fails the error wraps tally.ErrCardDeclined; when the
// customer has no usable payment method the subscription is incomplete and
// the error is an *tally.ActionRequired pointing at the hosted checkout.
func (p *Provider) CreateSubscription(ctx context.Context, req tally.CreateSubscription) (tally.Subscription, error) {
	extra := map[string]string{}
	if !req.TrialEnd.IsZero() {
		extra[CustomTrialEnd] = strconv.FormatInt(req.TrialEnd.Unix(), 10)
	}
	tp := TransactionParams{CustomerID: req.Customer, Items: txItems(req.Prices), CollectionMode: "automatic", CustomData: merge(req.Metadata, extra)}
	for _, d := range req.Discounts {
		if id := cmpOr(d.Coupon, d.PromotionCode); id != "" {
			tp.DiscountID = id
			break
		}
	}
	tx, err := p.c.CreateTransaction(ctx, tp)
	if err != nil {
		return tally.Subscription{}, err
	}
	if tx.SubscriptionID != "" && (tx.Status == "completed" || tx.Status == "paid") {
		s, err := p.c.GetSubscription(ctx, tx.SubscriptionID)
		if err != nil {
			return tally.Subscription{}, notFound(err)
		}
		return ToTally(s), nil
	}
	pending := tally.Subscription{Provider: tally.ProviderPaddle, ProviderCustomerID: req.Customer, Status: tally.StatusIncomplete, Quantity: 1, Metadata: req.Metadata}
	for _, pa := range tx.Payments {
		if pa.Status == "error" || pa.Status == "declined" {
			return pending, fmt.Errorf("%w: transaction %s", tally.ErrCardDeclined, tx.ID)
		}
	}
	return pending, &tally.ActionRequired{URL: tx.CheckoutURL(), SubscriptionID: tx.SubscriptionID}
}

// SwapSubscription implements tally.SubscriptionManager. Paddle replaces
// the item list, so the new prices are the whole list.
func (p *Provider) SwapSubscription(ctx context.Context, req tally.SwapRequest) (tally.Subscription, error) {
	s, err := p.c.UpdateSubscription(ctx, req.SubscriptionID, SubscriptionUpdate{
		Items: itemParams(req.Prices), ProrationBillingMode: prorationMode(req.Proration, req.ResetBillingCycle), CustomData: req.Metadata,
	})
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

func previewToTally(pv *SubscriptionPreview) tally.InvoicePreview {
	tx := pv.ImmediateTransaction
	if tx == nil {
		tx = pv.NextTransaction
	}
	var out tally.InvoicePreview
	if pv.NextTransaction != nil && pv.NextTransaction.BillingPeriod != nil {
		out.PeriodEnd = utc(pv.NextTransaction.BillingPeriod.EndsAt)
	}
	if tx == nil {
		return out
	}
	t := tx.Details.Totals
	cur := cmpOr(t.CurrencyCode, tx.CurrencyCode)
	out.Subtotal, out.Total = money(t.Subtotal, cur), money(t.GrandTotal, cur)
	out.AmountDue = money(max(0, t.GrandTotal), cur)
	if pv.UpdateSummary != nil && pv.ImmediateTransaction != nil {
		r := pv.UpdateSummary.Result
		out.Total = money(r.Amount, cmpOr(r.CurrencyCode, cur))
		if r.Action == "credit" {
			out.Total.Amount = -out.Total.Amount
		}
		out.AmountDue = money(Minor(max(0, out.Total.Amount)), cur)
	}
	for _, l := range tx.Details.LineItems {
		out.Lines = append(out.Lines, tally.InvoiceLine{Description: l.Product.Name, Amount: money(l.Totals.Total, cur), Quantity: l.Quantity, Proration: l.Proration != nil})
	}
	return out
}

// PreviewSwap implements tally.SubscriptionManager through Paddle's
// subscription preview.
func (p *Provider) PreviewSwap(ctx context.Context, req tally.SwapRequest) (tally.InvoicePreview, error) {
	pv, err := p.c.PreviewUpdateSubscription(ctx, req.SubscriptionID, SubscriptionUpdate{
		Items: itemParams(req.Prices), ProrationBillingMode: prorationMode(req.Proration, req.ResetBillingCycle),
	})
	if err != nil {
		return tally.InvoicePreview{}, notFound(err)
	}
	return previewToTally(pv), nil
}

// UpdateQuantity implements tally.SubscriptionManager on the licensed item.
func (p *Provider) UpdateQuantity(ctx context.Context, id string, qty int64, pr tally.Proration, _ string) (tally.Subscription, error) {
	cur, err := p.c.GetSubscription(ctx, id)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	var items []SubscriptionItemParams
	done := false
	for _, it := range cur.Items {
		if it.Status == "inactive" {
			continue
		}
		q := it.Quantity
		if !done && it.Price.CustomData[CustomMetered] != "true" {
			q, done = qty, true
		}
		items = append(items, SubscriptionItemParams{PriceID: it.Price.ID, Quantity: q})
	}
	if !done {
		return tally.Subscription{}, fmt.Errorf("paddle: subscription %s has no licensed item", id)
	}
	s, err := p.c.UpdateSubscription(ctx, id, SubscriptionUpdate{Items: items, ProrationBillingMode: prorationMode(pr, false)})
	if err != nil {
		return tally.Subscription{}, err
	}
	return ToTally(s), nil
}

// CancelSubscription implements tally.SubscriptionManager.
func (p *Provider) CancelSubscription(ctx context.Context, id string, atPeriodEnd bool) (tally.Subscription, error) {
	when := Immediately
	if atPeriodEnd {
		when = NextBillingPeriod
	}
	s, err := p.c.CancelSubscription(ctx, id, when)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// ResumeSubscription implements tally.SubscriptionManager: it removes a
// scheduled cancellation.
func (p *Provider) ResumeSubscription(ctx context.Context, id string) (tally.Subscription, error) {
	s, err := p.c.UpdateSubscription(ctx, id, SubscriptionUpdate{ClearScheduledChange: true})
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// ExtendTrial implements tally.SubscriptionManager by moving the next
// billing date of the trialing subscription.
func (p *Provider) ExtendTrial(ctx context.Context, id string, until time.Time) (tally.Subscription, error) {
	s, err := p.c.UpdateSubscription(ctx, id, SubscriptionUpdate{NextBilledAt: until})
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// PauseSubscription implements tally.Pauser: it pauses now, until resumesAt
// when that is set.
func (p *Provider) PauseSubscription(ctx context.Context, id string, resumesAt time.Time) (tally.Subscription, error) {
	s, err := p.c.PauseSubscription(ctx, id, Immediately, resumesAt)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	return ToTally(s), nil
}

// UnpauseSubscription implements tally.Pauser: it resumes a paused
// subscription, or removes a scheduled pause.
func (p *Provider) UnpauseSubscription(ctx context.Context, id string) (tally.Subscription, error) {
	cur, err := p.c.GetSubscription(ctx, id)
	if err != nil {
		return tally.Subscription{}, notFound(err)
	}
	var s *Subscription
	switch {
	case cur.Status == "paused":
		s, err = p.c.ResumeSubscription(ctx, id)
	case cur.ScheduledChange != nil && cur.ScheduledChange.Action == "pause":
		s, err = p.c.UpdateSubscription(ctx, id, SubscriptionUpdate{ClearScheduledChange: true})
	default:
		return ToTally(cur), nil
	}
	if err != nil {
		return tally.Subscription{}, err
	}
	return ToTally(s), nil
}

// Invoices implements tally.Invoicer over transactions, newest first.
func (p *Provider) Invoices(ctx context.Context, customer string, pg tally.Page) ([]tally.Invoice, error) {
	txs, err := p.c.ListTransactions(ctx, ListTransactionsParams{CustomerID: customer, Limit: pg.Limit, After: pg.After})
	if err != nil {
		return nil, err
	}
	out := make([]tally.Invoice, 0, len(txs))
	for i := range txs {
		in, err := p.invoiceOf(ctx, &txs[i])
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, nil
}

// Invoice implements tally.Invoicer.
func (p *Provider) Invoice(ctx context.Context, id string) (tally.Invoice, error) {
	tx, err := p.c.GetTransaction(ctx, id)
	if err != nil {
		return tally.Invoice{}, notFound(err)
	}
	return p.invoiceOf(ctx, tx)
}

// UpcomingInvoice implements tally.Invoicer with the subscription's next
// transaction.
func (p *Provider) UpcomingInvoice(ctx context.Context, _, subscriptionID string) (tally.InvoicePreview, error) {
	s, err := p.c.GetSubscription(ctx, subscriptionID, "next_transaction")
	if err != nil {
		return tally.InvoicePreview{}, notFound(err)
	}
	if s.NextTransaction == nil {
		return tally.InvoicePreview{}, fmt.Errorf("%w: %s has no upcoming transaction", tally.ErrNoSubscription, subscriptionID)
	}
	return previewToTally(&SubscriptionPreview{NextTransaction: s.NextTransaction}), nil
}

func ratio(amount, num, den Minor) Minor {
	if den <= 0 {
		return amount
	}
	return Minor((int64(amount)*int64(num) + int64(den)/2) / int64(den))
}

// Refund implements tally.Refunder with a refund adjustment on the paid
// transaction. Paddle takes partial amounts per line before tax, so the
// requested amount, which includes tax, is spread over the lines.
func (p *Provider) Refund(ctx context.Context, req tally.RefundRequest) (tally.Refund, error) {
	tx, err := p.c.GetTransaction(ctx, req.Invoice)
	if err != nil {
		return tally.Refund{}, notFound(err)
	}
	if invoiceStatus(tx.Status) != tally.InvoicePaidStatus {
		return tally.Refund{}, fmt.Errorf("paddle: transaction %s is not paid", tx.ID)
	}
	cur := cmpOr(tx.Details.Totals.CurrencyCode, tx.CurrencyCode)
	if !strings.EqualFold(cur, req.Amount.Currency) {
		return tally.Refund{}, fmt.Errorf("%w: transaction %s is in %s", tally.ErrRefundTooLarge, tx.ID, cur)
	}
	adjs, err := p.c.ListAdjustments(ctx, tx.ID)
	if err != nil {
		return tally.Refund{}, err
	}
	var refunded Minor
	byLine := map[string]Minor{}
	for _, a := range adjs {
		if a.Action != "refund" || a.Status == "rejected" {
			continue
		}
		refunded += a.Totals.Total
		for _, it := range a.Items {
			byLine[it.ItemID] += it.Totals.Total
		}
	}
	paid, amount := tx.Details.Totals.GrandTotal, Minor(req.Amount.Amount)
	if amount <= 0 || amount > paid-refunded {
		return tally.Refund{}, fmt.Errorf("%w: %d requested, %d left on %s", tally.ErrRefundTooLarge, amount, paid-refunded, tx.ID)
	}
	reason := cmpOr(req.Reason, "Refund requested")
	params := AdjustmentParams{Action: "refund", TransactionID: tx.ID, Reason: reason, Type: "full"}
	if refunded != 0 || amount != paid {
		params.Type = "partial"
		left := amount
		for _, l := range tx.Details.LineItems {
			avail := l.Totals.Total - byLine[l.ID]
			take := min(left, avail)
			if take <= 0 {
				continue
			}
			preTax := max(l.Totals.Total-l.Totals.Tax, 0)
			net := ratio(take, preTax, l.Totals.Total)
			params.Items = append(params.Items, AdjustmentItemParams{ItemID: l.ID, Type: "partial", Amount: net})
			left -= take
		}
		if left > 0 {
			return tally.Refund{}, fmt.Errorf("%w: %d cannot be spread over the lines of %s", tally.ErrRefundTooLarge, left, tx.ID)
		}
	}
	a, err := p.c.CreateAdjustment(ctx, params)
	if err != nil {
		return tally.Refund{}, err
	}
	got := money(a.Totals.Total, cmpOr(a.Totals.CurrencyCode, cur))
	if a.Totals.Total == 0 {
		got = req.Amount
	}
	return tally.Refund{ID: a.ID, Invoice: tx.ID, Amount: got, Status: a.Status}, nil
}

// DefaultPaymentMethod implements tally.PaymentMethods with the customer's
// most recently saved payment method.
func (p *Provider) DefaultPaymentMethod(ctx context.Context, customer string) (*tally.PaymentMethod, error) {
	pms, err := p.c.ListPaymentMethods(ctx, customer)
	if err != nil {
		return nil, notFound(err)
	}
	if len(pms) == 0 {
		return nil, nil
	}
	pm := pms[0]
	out := &tally.PaymentMethod{Type: pm.Type}
	if c := pm.Card; c != nil {
		out.Brand, out.Last4, out.ExpMonth, out.ExpYear = c.Type, c.Last4, c.ExpiryMonth, c.ExpiryYear
	}
	return out, nil
}

// SyncCatalog implements tally.CatalogSyncer. Each plan is a product tagged
// tally_plan; each catalog price is a Paddle price tagged tally_lookup_key,
// found by that key or created. Metered prices are created as licensed
// prices flagged tally_metered, since Paddle cannot meter usage. Mapped
// prices missing from the catalog are archived, never deleted.
func (p *Provider) SyncCatalog(ctx context.Context, c *tally.Catalog, opts tally.SyncOptions) (tally.SyncPlan, error) {
	prices, err := p.c.ListPrices(ctx)
	if err != nil {
		return tally.SyncPlan{}, err
	}
	existing := map[string]Price{}
	for _, pr := range prices {
		if k := pr.CustomData[CustomLookupKey]; k != "" {
			existing[k] = pr
		}
	}
	prods, err := p.c.ListProducts(ctx)
	if err != nil {
		return tally.SyncPlan{}, err
	}
	products := map[string]string{}
	for _, pd := range prods {
		if k := pd.CustomData[CustomPlan]; k != "" {
			products[k] = pd.ID
		}
	}
	var plan tally.SyncPlan
	for _, d := range c.Prices() {
		key := d.LookupKey()
		if pr, ok := existing[key]; ok {
			plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncKeep, LookupKey: key, ProviderPriceID: pr.ID})
			plan.Mappings = append(plan.Mappings, tally.PriceMapping{LookupKey: key, Provider: tally.ProviderPaddle, ProviderPriceID: pr.ID, ProviderProductID: pr.ProductID, Active: true})
			continue
		}
		m := tally.PriceMapping{LookupKey: key, Provider: tally.ProviderPaddle, Active: true}
		if !opts.DryRun {
			pr, err := p.createPrice(ctx, c, d, products)
			if err != nil {
				return plan, err
			}
			m.ProviderPriceID, m.ProviderProductID = pr.ID, pr.ProductID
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
			if _, err := p.c.UpdatePrice(ctx, m.ProviderPriceID, PriceUpdate{Status: "archived"}); err != nil {
				return plan, err
			}
		}
		m.Active = false
		plan.Mappings = append(plan.Mappings, m)
	}
	return plan, nil
}

func (p *Provider) createPrice(ctx context.Context, c *tally.Catalog, d *tally.PriceDef, products map[string]string) (*Price, error) {
	prod, ok := products[d.Plan]
	if !ok {
		def, _ := c.Plan(d.Plan)
		pd, err := p.c.CreateProduct(ctx, ProductParams{Name: def.Name, Description: def.Description, CustomData: CustomData{CustomPlan: d.Plan}})
		if err != nil {
			return nil, err
		}
		prod = pd.ID
		products[d.Plan] = prod
	}
	amount := d.Amount
	cd := CustomData{CustomLookupKey: d.LookupKey(), CustomPlan: d.Plan, CustomVersion: strconv.Itoa(d.Version)}
	if d.Metered {
		amount = d.UnitAmount
		cd[CustomMetered] = "true"
	}
	return p.c.CreatePrice(ctx, PriceParams{
		ProductID: prod, Description: d.LookupKey(), UnitPrice: UnitPrice{Amount: Minor(amount.Amount), CurrencyCode: d.Currency()},
		BillingCycle: &Cycle{Interval: string(d.Interval), Frequency: 1}, CustomData: cd,
	})
}

// ListSubscriptionsSince implements tally.SubscriptionLister. Paddle cannot
// filter by creation time, so it walks every page and filters here.
func (p *Provider) ListSubscriptionsSince(ctx context.Context, since time.Time, fn func(tally.Subscription) error) error {
	lp := ListSubscriptionsParams{Limit: 200}
	for {
		l, more, err := p.c.ListSubscriptions(ctx, lp)
		if err != nil {
			return err
		}
		for i := range l {
			if !since.IsZero() && l[i].CreatedAt.Before(since) {
				continue
			}
			if err := fn(ToTally(&l[i])); err != nil {
				return err
			}
		}
		if !more || len(l) == 0 {
			return nil
		}
		lp.After = l[len(l)-1].ID
	}
}

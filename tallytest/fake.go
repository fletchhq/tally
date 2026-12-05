package tallytest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"time"

	"github.com/fletchhq/tally"
)

// FakeEvent is a webhook event the FakeProvider emitted.
type FakeEvent struct {
	ID         string
	Type       string
	ObjectType tally.ObjectType
	ObjectID   string
	Created    time.Time
	Payload    []byte
}

type fakeCustomer struct {
	id, email, name string
}

type fakeSub struct {
	sub              tally.Subscription
	percentOff       int64
	pastDueSince     time.Time
	trialWillEndSent bool
	pendingProration int64
}

type fakePrice struct {
	id, product, lookup string
	amount              tally.Money
	interval            tally.Interval
	metered             bool
	meterEvent          string
	active              bool
}

type fakeSession struct {
	res tally.CheckoutResult
	req tally.ProviderCheckout
}

type fakeUsage struct {
	customer, event string
	quantity        int64
	at              time.Time
}

// FakeProvider is an in-memory billing provider implementing every tally
// capability. IDs are deterministic (cus_test_0001, sub_test_0001, ...).
// Time moves only through its Clock: AdvanceTo runs trials, renewals,
// cancellations at period end, and dunning in order, emitting webhook
// events that Deliver posts, signed, to a handler.
type FakeProvider struct {
	mu        sync.Mutex
	clock     *Clock
	secret    string
	seq       map[string]int
	customers map[string]*fakeCustomer
	subs      map[string]*fakeSub
	subOrder  []string
	invoices  map[string]*tally.Invoice
	invOrder  []string
	sessions  map[string]*fakeSession
	prices    map[string]*fakePrice
	products  map[string]string
	usage     []fakeUsage
	usageIDs  map[string]bool
	coupons   map[string]int64
	events    []FakeEvent
	pending   int
	decline   int
	action    int
	// DunningPeriod is how long a subscription stays past due before it
	// is canceled. The default is 14 days.
	DunningPeriod time.Duration
}

var (
	_ tally.Provider            = (*FakeProvider)(nil)
	_ tally.SubscriptionManager = (*FakeProvider)(nil)
	_ tally.Meterer             = (*FakeProvider)(nil)
	_ tally.Invoicer            = (*FakeProvider)(nil)
	_ tally.Refunder            = (*FakeProvider)(nil)
	_ tally.PaymentMethods      = (*FakeProvider)(nil)
	_ tally.CatalogSyncer       = (*FakeProvider)(nil)
	_ tally.Pauser              = (*FakeProvider)(nil)
	_ tally.SubscriptionLister  = (*FakeProvider)(nil)
)

// FakeWebhookSecret is the FakeProvider's signing secret.
const FakeWebhookSecret = "whsec_tallytest"

// NewFakeProvider returns an empty FakeProvider on clock.
func NewFakeProvider(clock *Clock) *FakeProvider {
	return &FakeProvider{
		clock: clock, secret: FakeWebhookSecret, seq: map[string]int{},
		customers: map[string]*fakeCustomer{}, subs: map[string]*fakeSub{},
		invoices: map[string]*tally.Invoice{}, sessions: map[string]*fakeSession{},
		prices: map[string]*fakePrice{}, products: map[string]string{},
		usageIDs: map[string]bool{}, coupons: map[string]int64{},
		DunningPeriod: 14 * 24 * time.Hour,
	}
}

func (f *FakeProvider) id(prefix string) string {
	f.seq[prefix]++
	return fmt.Sprintf("%s_test_%04d", prefix, f.seq[prefix])
}

func (f *FakeProvider) now() time.Time { return f.clock.Now() }

func objectName(t tally.ObjectType) string {
	switch t {
	case tally.ObjectCheckoutSession:
		return "checkout.session"
	case tally.ObjectOther:
		return "charge"
	}
	return string(t)
}

func (f *FakeProvider) emit(typ string, ot tally.ObjectType, oid string) {
	id := f.id("evt")
	now := f.now()
	payload, _ := json.Marshal(map[string]any{
		"id": id, "object": "event", "type": typ, "created": now.Unix(),
		"data": map[string]any{"object": map[string]any{"id": oid, "object": objectName(ot)}},
	})
	f.events = append(f.events, FakeEvent{ID: id, Type: typ, ObjectType: ot, ObjectID: oid, Created: now, Payload: payload})
}

// DeclineNext makes the next charge fail.
func (f *FakeProvider) DeclineNext() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decline++
}

// RequireAction makes the next charge need customer authentication (SCA).
func (f *FakeProvider) RequireAction() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.action++
}

// AddCoupon defines a coupon (or promotion code) taking percentOff off
// licensed charges.
func (f *FakeProvider) AddCoupon(id string, percentOff int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.coupons[id] = percentOff
}

// Events returns every event emitted so far.
func (f *FakeProvider) Events() []FakeEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// TakeEvents returns the events emitted since the last TakeEvents.
func (f *FakeProvider) TakeEvents() []FakeEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.events[f.pending:])
	f.pending = len(f.events)
	return out
}

// Request returns e as a signed webhook request.
func (f *FakeProvider) Request(e FakeEvent) *http.Request {
	return SignedRequest(tally.ProviderFake, f.secret, e.Payload, f.now())
}

// Deliver posts the events emitted since the last TakeEvents to h, in
// order, and returns an error for the first answer that is not 200.
func (f *FakeProvider) Deliver(h http.Handler) error {
	for _, e := range f.TakeEvents() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, f.Request(e))
		if w.Code != http.StatusOK {
			return fmt.Errorf("tallytest: deliver %s %s: %d %s", e.Type, e.ID, w.Code, w.Body.String())
		}
	}
	return nil
}

// Name implements tally.Provider.
func (f *FakeProvider) Name() tally.ProviderName { return tally.ProviderFake }

// EnsureCustomer implements tally.Provider.
func (f *FakeProvider) EnsureCustomer(_ context.Context, b tally.Billable, existing string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.customers[existing]; ok {
		c.email, c.name = b.BillingEmail(), b.BillingName()
		return c.id, nil
	}
	if existing != "" {
		return "", fmt.Errorf("%w: customer %s", tally.ErrNotFound, existing)
	}
	c := &fakeCustomer{id: f.id("cus"), email: b.BillingEmail(), name: b.BillingName()}
	f.customers[c.id] = c
	return c.id, nil
}

// Checkout implements tally.Provider.
func (f *FakeProvider) Checkout(_ context.Context, req tally.ProviderCheckout) (tally.Redirect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.SuccessURL == "" {
		return tally.Redirect{}, errors.New("tallytest: checkout needs a success URL")
	}
	if req.Customer != "" && f.customers[req.Customer] == nil {
		return tally.Redirect{}, fmt.Errorf("%w: customer %s", tally.ErrNotFound, req.Customer)
	}
	for _, it := range req.Items {
		if it.PriceID != "" && f.prices[it.PriceID] == nil {
			return tally.Redirect{}, fmt.Errorf("%w: price %s", tally.ErrNotFound, it.PriceID)
		}
		if ca := it.CustomAmount; ca != nil && ca.Max.Amount > 0 && ca.Min.Amount > ca.Max.Amount {
			return tally.Redirect{}, errors.New("tallytest: custom amount min exceeds max")
		}
	}
	id := f.id("cs")
	f.sessions[id] = &fakeSession{
		res: tally.CheckoutResult{ID: id, Status: "open", PaymentStatus: "unpaid", Customer: req.Customer,
			ClientReferenceID: req.ClientReferenceID, Metadata: maps.Clone(req.Metadata)},
		req: req,
	}
	return tally.Redirect{ID: id, URL: "https://fake.tally.test/checkout/" + id}, nil
}

// CompleteCheckout finishes a checkout session as if the customer paid: a
// subscription checkout creates the subscription.
func (f *FakeProvider) CompleteCheckout(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok || s.res.Status != "open" {
		return fmt.Errorf("%w: open checkout %s", tally.ErrNotFound, id)
	}
	if s.req.Mode == tally.CheckoutSubscription {
		var prices []tally.SubscriptionPrice
		for _, it := range s.req.Items {
			p := f.prices[it.PriceID]
			prices = append(prices, tally.SubscriptionPrice{PriceID: it.PriceID, Quantity: it.Quantity, Metered: p != nil && p.metered})
		}
		sub, err := f.create(tally.CreateSubscription{
			Customer: s.req.Customer, Prices: prices, TrialEnd: s.req.TrialEnd,
			Discounts: s.req.Discounts, Metadata: s.req.SubscriptionMetadata,
		})
		if err != nil {
			return err
		}
		s.res.SubscriptionID = sub.ProviderID
	}
	s.res.Status, s.res.PaymentStatus = "complete", "paid"
	f.emit("checkout.session.completed", tally.ObjectCheckoutSession, id)
	return nil
}

// Portal implements tally.Provider.
func (f *FakeProvider) Portal(_ context.Context, customer, _ string) (tally.Redirect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.customers[customer] == nil {
		return tally.Redirect{}, fmt.Errorf("%w: customer %s", tally.ErrNotFound, customer)
	}
	id := f.id("bps")
	return tally.Redirect{ID: id, URL: "https://fake.tally.test/portal/" + id}, nil
}

func (f *FakeProvider) snapshot(fs *fakeSub) tally.Subscription {
	s := fs.sub.Clone()
	s.Quantity = 1
	for _, it := range s.Items {
		if !it.Metered {
			s.Quantity = it.Quantity
			break
		}
	}
	return s
}

func (f *FakeProvider) sub(id string) (*fakeSub, error) {
	fs, ok := f.subs[id]
	if !ok {
		return nil, fmt.Errorf("%w: subscription %s", tally.ErrNotFound, id)
	}
	return fs, nil
}

// Subscription implements tally.Provider.
func (f *FakeProvider) Subscription(_ context.Context, id string) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.sub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	return f.snapshot(fs), nil
}

// CheckoutSession implements tally.Provider.
func (f *FakeProvider) CheckoutSession(_ context.Context, id string) (tally.CheckoutResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		return tally.CheckoutResult{}, fmt.Errorf("%w: checkout %s", tally.ErrNotFound, id)
	}
	r := s.res
	r.Metadata = maps.Clone(r.Metadata)
	return r, nil
}

type fakeDecoder struct{ f *FakeProvider }

// Webhook implements tally.Provider. It verifies Stripe-style signatures
// with FakeWebhookSecret and a five-minute tolerance.
func (f *FakeProvider) Webhook() tally.WebhookDecoder { return fakeDecoder{f} }

func (d fakeDecoder) Decode(h http.Header, body []byte) (tally.DecodedEvent, error) {
	if !verifyStripeSignature(body, h.Get("Stripe-Signature"), d.f.secret, d.f.now(), 5*time.Minute) {
		return tally.DecodedEvent{}, tally.ErrBadSignature
	}
	return DecodeStripeShaped(body)
}

// DecodeStripeShaped decodes a Stripe-shaped event body: id, type, created,
// and data.object's id and object.
func DecodeStripeShaped(body []byte) (tally.DecodedEvent, error) {
	var e struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Created int64  `json:"created"`
		Data    struct {
			Object struct {
				ID     string `json:"id"`
				Object string `json:"object"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return tally.DecodedEvent{}, err
	}
	if e.ID == "" || e.Type == "" {
		return tally.DecodedEvent{}, errors.New("tallytest: event has no id or type")
	}
	ot := tally.ObjectOther
	switch e.Data.Object.Object {
	case "subscription":
		ot = tally.ObjectSubscription
	case "invoice":
		ot = tally.ObjectInvoice
	case "checkout.session":
		ot = tally.ObjectCheckoutSession
	case "customer":
		ot = tally.ObjectCustomer
	}
	return tally.DecodedEvent{ID: e.ID, Type: e.Type, ObjectType: ot, ObjectID: e.Data.Object.ID, Created: time.Unix(e.Created, 0).UTC()}, nil
}

func (f *FakeProvider) item(sp tally.SubscriptionPrice) (tally.SubscriptionItem, error) {
	p, ok := f.prices[sp.PriceID]
	if !ok {
		return tally.SubscriptionItem{}, fmt.Errorf("%w: price %s", tally.ErrNotFound, sp.PriceID)
	}
	it := tally.SubscriptionItem{
		ProviderItemID: f.id("si"), ProviderPriceID: p.id, PriceLookupKey: p.lookup,
		Metered: p.metered, UnitAmount: p.amount, Interval: p.interval,
	}
	if !p.metered {
		it.Quantity = max(1, sp.Quantity)
	}
	return it, nil
}

func (f *FakeProvider) licensed(items []tally.SubscriptionItem, percentOff int64) (int64, string) {
	var sum int64
	cur := "USD"
	for _, it := range items {
		if !it.Metered {
			sum += it.UnitAmount.Amount * it.Quantity
			cur = it.UnitAmount.Currency
		}
	}
	return sum - sum*percentOff/100, cur
}

func (f *FakeProvider) metered(fs *fakeSub, start, end time.Time) int64 {
	var sum int64
	for _, it := range fs.sub.Items {
		if !it.Metered {
			continue
		}
		p := f.prices[it.ProviderPriceID]
		for _, u := range f.usage {
			if u.customer == fs.sub.ProviderCustomerID && u.event == p.meterEvent && !u.at.Before(start) && u.at.Before(end) {
				sum += u.quantity * p.amount.Amount
			}
		}
	}
	return sum
}

func periodAfter(items []tally.SubscriptionItem, from time.Time) time.Time {
	for _, it := range items {
		if !it.Metered && it.Interval == tally.IntervalYear {
			return from.AddDate(1, 0, 0)
		}
	}
	return from.AddDate(0, 1, 0)
}

type outcome int

const (
	paid outcome = iota
	declined
	needsAction
)

// charge invoices amount for fs and attempts payment.
func (f *FakeProvider) charge(fs *fakeSub, amount int64, currency string, start, end time.Time) (*tally.Invoice, outcome) {
	id := f.id("in")
	now := f.now()
	inv := &tally.Invoice{
		Provider: tally.ProviderFake, ProviderID: id, ProviderCustomerID: fs.sub.ProviderCustomerID,
		ProviderSubscriptionID: fs.sub.ProviderID, Number: fmt.Sprintf("TEST-%04d", f.seq["in"]),
		Status: tally.InvoiceOpen, Total: tally.Money{Amount: amount, Currency: currency},
		AmountDue: tally.Money{Amount: amount, Currency: currency}, AmountPaid: tally.Money{Currency: currency},
		AmountRefunded: tally.Money{Currency: currency},
		HostedURL:      "https://fake.tally.test/invoices/" + id, PDFURL: "https://fake.tally.test/invoices/" + id + ".pdf",
		PeriodStart: start, PeriodEnd: end, CreatedAt: now,
	}
	f.invoices[id] = inv
	f.invOrder = append(f.invOrder, id)
	out := paid
	switch {
	case amount <= 0:
	case f.decline > 0:
		f.decline--
		out = declined
	case f.action > 0:
		f.action--
		out = needsAction
	}
	switch out {
	case paid:
		inv.Status, inv.AmountPaid.Amount, inv.AmountDue.Amount, inv.PaidAt = tally.InvoicePaidStatus, amount, 0, now
		f.emit("invoice.paid", tally.ObjectInvoice, id)
	case declined:
		f.emit(tally.EventInvoicePaymentFailed, tally.ObjectInvoice, id)
	case needsAction:
		inv.ActionRequired = true
		f.emit(tally.EventInvoiceActionRequired, tally.ObjectInvoice, id)
	}
	return inv, out
}

func (f *FakeProvider) percentOff(ds []tally.Discount) (int64, error) {
	var pct int64
	for _, d := range ds {
		code := d.Coupon
		if code == "" {
			code = d.PromotionCode
		}
		p, ok := f.coupons[code]
		if !ok {
			return 0, fmt.Errorf("%w: coupon %q", tally.ErrNotFound, code)
		}
		pct = max(pct, p)
	}
	return pct, nil
}

// CreateSubscription implements tally.SubscriptionManager.
func (f *FakeProvider) CreateSubscription(_ context.Context, req tally.CreateSubscription) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.create(req)
}

func (f *FakeProvider) create(req tally.CreateSubscription) (tally.Subscription, error) {
	if f.customers[req.Customer] == nil {
		return tally.Subscription{}, fmt.Errorf("%w: customer %s", tally.ErrNotFound, req.Customer)
	}
	if len(req.Prices) == 0 {
		return tally.Subscription{}, errors.New("tallytest: subscription needs a price")
	}
	pct, err := f.percentOff(req.Discounts)
	if err != nil {
		return tally.Subscription{}, err
	}
	now := f.now()
	fs := &fakeSub{percentOff: pct, sub: tally.Subscription{
		ProviderID: f.id("sub"), ProviderCustomerID: req.Customer, Provider: tally.ProviderFake,
		Metadata: maps.Clone(req.Metadata), CreatedAt: now, CurrentPeriodStart: now, BillingMode: "flexible",
	}}
	for _, sp := range req.Prices {
		it, err := f.item(sp)
		if err != nil {
			return tally.Subscription{}, err
		}
		fs.sub.Items = append(fs.sub.Items, it)
	}
	if !req.TrialEnd.IsZero() && req.TrialEnd.After(now) {
		fs.sub.Status, fs.sub.TrialEndsAt, fs.sub.CurrentPeriodEnd = tally.StatusTrialing, req.TrialEnd, req.TrialEnd
	} else {
		if f.decline > 0 {
			f.decline--
			return tally.Subscription{}, tally.ErrCardDeclined
		}
		fs.sub.CurrentPeriodEnd = periodAfter(fs.sub.Items, now)
		amt, cur := f.licensed(fs.sub.Items, pct)
		inv, out := f.charge(fs, amt, cur, now, fs.sub.CurrentPeriodEnd)
		fs.sub.Status = tally.StatusActive
		if out == needsAction {
			fs.sub.Status = tally.StatusIncomplete
			f.subs[fs.sub.ProviderID] = fs
			f.subOrder = append(f.subOrder, fs.sub.ProviderID)
			f.emit("customer.subscription.created", tally.ObjectSubscription, fs.sub.ProviderID)
			return f.snapshot(fs), &tally.ActionRequired{
				URL: inv.HostedURL, ClientSecret: "pi_" + inv.ProviderID + "_secret", SubscriptionID: fs.sub.ProviderID,
			}
		}
	}
	f.subs[fs.sub.ProviderID] = fs
	f.subOrder = append(f.subOrder, fs.sub.ProviderID)
	f.emit("customer.subscription.created", tally.ObjectSubscription, fs.sub.ProviderID)
	return f.snapshot(fs), nil
}

func (f *FakeProvider) liveSub(id string) (*fakeSub, error) {
	fs, err := f.sub(id)
	if err != nil {
		return nil, err
	}
	if fs.sub.Status.Ended() {
		return nil, fmt.Errorf("tallytest: subscription %s has ended", id)
	}
	return fs, nil
}

// swapItems returns the items a SwapRequest leaves: unchanged prices are
// kept, licensed items change price in place, metered items are replaced.
func (f *FakeProvider) swapItems(fs *fakeSub, prices []tally.SubscriptionPrice) ([]tally.SubscriptionItem, error) {
	old := fs.sub.Items
	used := make([]bool, len(old))
	var out []tally.SubscriptionItem
	for _, sp := range prices {
		p, ok := f.prices[sp.PriceID]
		if !ok {
			return nil, fmt.Errorf("%w: price %s", tally.ErrNotFound, sp.PriceID)
		}
		idx := slices.IndexFunc(old, func(it tally.SubscriptionItem) bool { return it.ProviderPriceID == p.id })
		if idx < 0 && !p.metered {
			idx = slices.IndexFunc(old, func(it tally.SubscriptionItem) bool { return !it.Metered })
		}
		if idx >= 0 && !used[idx] {
			used[idx] = true
			it := old[idx]
			it.ProviderPriceID, it.PriceLookupKey, it.UnitAmount, it.Interval, it.Metered = p.id, p.lookup, p.amount, p.interval, p.metered
			if !p.metered {
				it.Quantity = max(1, sp.Quantity)
			}
			out = append(out, it)
			continue
		}
		it, err := f.item(sp)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, nil
}

func lookupOf(items []tally.SubscriptionItem) string {
	for _, it := range items {
		if !it.Metered {
			return it.PriceLookupKey
		}
	}
	return ""
}

func intervalOf(items []tally.SubscriptionItem) tally.Interval {
	for _, it := range items {
		if !it.Metered {
			return it.Interval
		}
	}
	return ""
}

// proration returns the lines of moving fs from its items to next now.
func (f *FakeProvider) proration(fs *fakeSub, next []tally.SubscriptionItem, reset bool) []tally.InvoiceLine {
	if fs.sub.Status == tally.StatusTrialing {
		return nil
	}
	now := f.now()
	total := fs.sub.CurrentPeriodEnd.Sub(fs.sub.CurrentPeriodStart)
	remaining := fs.sub.CurrentPeriodEnd.Sub(now)
	if total <= 0 || remaining <= 0 {
		return nil
	}
	oldAmt, cur := f.licensed(fs.sub.Items, fs.percentOff)
	newAmt, _ := f.licensed(next, fs.percentOff)
	var lines []tally.InvoiceLine
	if oldAmt > 0 {
		credit := oldAmt * int64(remaining/time.Second) / int64(total/time.Second)
		lines = append(lines, tally.InvoiceLine{Description: "Unused time on " + lookupOf(fs.sub.Items),
			Amount: tally.Money{Amount: -credit, Currency: cur}, PriceLookupKey: lookupOf(fs.sub.Items), Proration: true})
	}
	charge := newAmt * int64(remaining/time.Second) / int64(total/time.Second)
	if reset {
		charge = newAmt
	}
	if charge > 0 {
		lines = append(lines, tally.InvoiceLine{Description: "Remaining time on " + lookupOf(next),
			Amount: tally.Money{Amount: charge, Currency: cur}, PriceLookupKey: lookupOf(next), Proration: true})
	}
	return lines
}

func sumLines(lines []tally.InvoiceLine) (int64, string) {
	var sum int64
	cur := "USD"
	for _, l := range lines {
		sum += l.Amount.Amount
		cur = l.Amount.Currency
	}
	return sum, cur
}

// applyChange moves fs to next items with proration p.
func (f *FakeProvider) applyChange(fs *fakeSub, next []tally.SubscriptionItem, p tally.Proration, reset bool) {
	reset = reset || (intervalOf(fs.sub.Items) != "" && intervalOf(next) != "" && intervalOf(fs.sub.Items) != intervalOf(next))
	var net int64
	var cur string
	if p != tally.ProrationNone {
		net, cur = sumLines(f.proration(fs, next, reset))
	}
	fs.sub.Items = next
	now := f.now()
	if reset && fs.sub.Status != tally.StatusTrialing {
		fs.sub.CurrentPeriodStart, fs.sub.CurrentPeriodEnd = now, periodAfter(next, now)
	}
	switch {
	case net > 0 && (p == tally.ProrationNow || reset):
		if _, out := f.charge(fs, net, cur, now, fs.sub.CurrentPeriodEnd); out != paid {
			f.pastDue(fs)
		}
	default:
		fs.pendingProration += net
	}
}

func (f *FakeProvider) pastDue(fs *fakeSub) {
	if fs.sub.Status != tally.StatusPastDue {
		fs.pastDueSince = f.now()
	}
	fs.sub.Status = tally.StatusPastDue
}

// SwapSubscription implements tally.SubscriptionManager.
func (f *FakeProvider) SwapSubscription(_ context.Context, req tally.SwapRequest) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(req.SubscriptionID)
	if err != nil {
		return tally.Subscription{}, err
	}
	next, err := f.swapItems(fs, req.Prices)
	if err != nil {
		return tally.Subscription{}, err
	}
	f.applyChange(fs, next, req.Proration, req.ResetBillingCycle)
	if req.Metadata != nil {
		if fs.sub.Metadata == nil {
			fs.sub.Metadata = map[string]string{}
		}
		maps.Copy(fs.sub.Metadata, req.Metadata)
	}
	f.emit("customer.subscription.updated", tally.ObjectSubscription, fs.sub.ProviderID)
	return f.snapshot(fs), nil
}

// PreviewSwap implements tally.SubscriptionManager.
func (f *FakeProvider) PreviewSwap(_ context.Context, req tally.SwapRequest) (tally.InvoicePreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(req.SubscriptionID)
	if err != nil {
		return tally.InvoicePreview{}, err
	}
	next, err := f.swapItems(fs, req.Prices)
	if err != nil {
		return tally.InvoicePreview{}, err
	}
	// swapItems minted item IDs for the preview; they are never stored.
	var lines []tally.InvoiceLine
	if req.Proration != tally.ProrationNone {
		lines = f.proration(fs, next, req.ResetBillingCycle)
	}
	sum, cur := sumLines(lines)
	return tally.InvoicePreview{
		Subtotal: tally.Money{Amount: sum, Currency: cur}, Total: tally.Money{Amount: sum, Currency: cur},
		AmountDue: tally.Money{Amount: max(0, sum), Currency: cur}, Lines: lines, PeriodEnd: fs.sub.CurrentPeriodEnd,
	}, nil
}

// UpdateQuantity implements tally.SubscriptionManager.
func (f *FakeProvider) UpdateQuantity(_ context.Context, id string, qty int64, p tally.Proration, _ string) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	if qty < 1 {
		return tally.Subscription{}, fmt.Errorf("tallytest: quantity %d", qty)
	}
	next := slices.Clone(fs.sub.Items)
	i := slices.IndexFunc(next, func(it tally.SubscriptionItem) bool { return !it.Metered })
	if i < 0 {
		return tally.Subscription{}, errors.New("tallytest: subscription has no licensed item")
	}
	next[i].Quantity = qty
	f.applyChange(fs, next, p, false)
	f.emit("customer.subscription.updated", tally.ObjectSubscription, fs.sub.ProviderID)
	return f.snapshot(fs), nil
}

// CancelSubscription implements tally.SubscriptionManager.
func (f *FakeProvider) CancelSubscription(_ context.Context, id string, atPeriodEnd bool) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	now := f.now()
	fs.sub.CanceledAt = now
	if atPeriodEnd {
		fs.sub.CancelAtPeriodEnd, fs.sub.EndsAt = true, fs.sub.CurrentPeriodEnd
		f.emit("customer.subscription.updated", tally.ObjectSubscription, id)
	} else {
		f.end(fs, now)
	}
	return f.snapshot(fs), nil
}

func (f *FakeProvider) end(fs *fakeSub, at time.Time) {
	fs.sub.Status, fs.sub.EndsAt = tally.StatusCanceled, at
	if fs.sub.CanceledAt.IsZero() {
		fs.sub.CanceledAt = at
	}
	f.emit("customer.subscription.deleted", tally.ObjectSubscription, fs.sub.ProviderID)
}

// ResumeSubscription implements tally.SubscriptionManager.
func (f *FakeProvider) ResumeSubscription(_ context.Context, id string) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	fs.sub.CancelAtPeriodEnd, fs.sub.EndsAt, fs.sub.CanceledAt = false, time.Time{}, time.Time{}
	f.emit("customer.subscription.updated", tally.ObjectSubscription, id)
	return f.snapshot(fs), nil
}

// ExtendTrial implements tally.SubscriptionManager.
func (f *FakeProvider) ExtendTrial(_ context.Context, id string, until time.Time) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	if fs.sub.Status != tally.StatusTrialing || !until.After(f.now()) {
		return tally.Subscription{}, fmt.Errorf("tallytest: subscription %s is not trialing or %s is past", id, until)
	}
	fs.sub.TrialEndsAt, fs.sub.CurrentPeriodEnd = until, until
	if fs.sub.CancelAtPeriodEnd {
		fs.sub.EndsAt = until
	}
	fs.trialWillEndSent = false
	f.emit("customer.subscription.updated", tally.ObjectSubscription, id)
	return f.snapshot(fs), nil
}

// PauseSubscription implements tally.Pauser.
func (f *FakeProvider) PauseSubscription(_ context.Context, id string, _ time.Time) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	fs.sub.Status = tally.StatusPaused
	f.emit("customer.subscription.paused", tally.ObjectSubscription, id)
	return f.snapshot(fs), nil
}

// UnpauseSubscription implements tally.Pauser.
func (f *FakeProvider) UnpauseSubscription(_ context.Context, id string) (tally.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(id)
	if err != nil {
		return tally.Subscription{}, err
	}
	if fs.sub.Status != tally.StatusPaused {
		return tally.Subscription{}, fmt.Errorf("tallytest: subscription %s is not paused", id)
	}
	fs.sub.Status = tally.StatusActive
	f.emit("customer.subscription.resumed", tally.ObjectSubscription, id)
	return f.snapshot(fs), nil
}

// PayOpenInvoices pays a subscription's open invoices, as when the customer
// confirms an SCA payment or updates a card, and makes it active.
func (f *FakeProvider) PayOpenInvoices(subscriptionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(subscriptionID)
	if err != nil {
		return err
	}
	now := f.now()
	for _, id := range f.invOrder {
		inv := f.invoices[id]
		if inv.ProviderSubscriptionID != subscriptionID || inv.Status != tally.InvoiceOpen {
			continue
		}
		inv.Status, inv.AmountPaid.Amount, inv.AmountDue.Amount, inv.PaidAt, inv.ActionRequired = tally.InvoicePaidStatus, inv.Total.Amount, 0, now, false
		f.emit("invoice.paid", tally.ObjectInvoice, id)
	}
	if fs.sub.Status == tally.StatusPastDue || fs.sub.Status == tally.StatusIncomplete || fs.sub.Status == tally.StatusUnpaid {
		fs.sub.Status, fs.pastDueSince = tally.StatusActive, time.Time{}
		f.emit("customer.subscription.updated", tally.ObjectSubscription, subscriptionID)
	}
	return nil
}

type transition struct {
	at   time.Time
	fs   *fakeSub
	kind string
}

func (f *FakeProvider) nextTransition() (transition, bool) {
	var best transition
	found := false
	consider := func(at time.Time, fs *fakeSub, kind string) {
		if at.IsZero() || (found && !at.Before(best.at)) {
			return
		}
		best, found = transition{at, fs, kind}, true
	}
	for _, id := range f.subOrder {
		fs := f.subs[id]
		s := fs.sub
		switch s.Status {
		case tally.StatusTrialing:
			if !fs.trialWillEndSent && s.TrialEndsAt.Sub(s.CreatedAt) > 3*24*time.Hour {
				consider(s.TrialEndsAt.Add(-3*24*time.Hour), fs, "trial_will_end")
			}
			consider(s.TrialEndsAt, fs, "period_end")
		case tally.StatusActive, tally.StatusUnpaid:
			consider(s.CurrentPeriodEnd, fs, "period_end")
		case tally.StatusPastDue:
			consider(s.CurrentPeriodEnd, fs, "period_end")
			consider(fs.pastDueSince.Add(f.DunningPeriod), fs, "dunning")
		case tally.StatusIncomplete:
			consider(s.CreatedAt.Add(23*time.Hour), fs, "expire")
		}
	}
	return best, found
}

// AdvanceTo moves the clock to t, running every trial end, renewal,
// cancellation at period end, and dunning cancellation due on the way, in
// time order.
func (f *FakeProvider) AdvanceTo(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		tr, ok := f.nextTransition()
		if !ok || tr.at.After(t) {
			break
		}
		if tr.at.After(f.now()) {
			f.clock.Set(tr.at)
		}
		f.run(tr)
	}
	if t.After(f.now()) {
		f.clock.Set(t)
	}
}

// Advance moves the clock forward by d; see AdvanceTo.
func (f *FakeProvider) Advance(d time.Duration) { f.AdvanceTo(f.now().Add(d)) }

func (f *FakeProvider) run(tr transition) {
	fs := tr.fs
	id := fs.sub.ProviderID
	switch tr.kind {
	case "trial_will_end":
		fs.trialWillEndSent = true
		f.emit(tally.EventTrialWillEnd, tally.ObjectSubscription, id)
	case "expire":
		fs.sub.Status = tally.StatusIncompleteExpired
		f.emit("customer.subscription.updated", tally.ObjectSubscription, id)
	case "dunning":
		for _, iid := range f.invOrder {
			if inv := f.invoices[iid]; inv.ProviderSubscriptionID == id && inv.Status == tally.InvoiceOpen {
				inv.Status = tally.InvoiceUncollectible
			}
		}
		f.end(fs, tr.at)
	case "period_end":
		if fs.sub.CancelAtPeriodEnd {
			f.end(fs, tr.at)
			return
		}
		start := tr.at
		end := periodAfter(fs.sub.Items, start)
		amt, cur := f.licensed(fs.sub.Items, fs.percentOff)
		if fs.sub.Status != tally.StatusTrialing {
			amt += f.metered(fs, fs.sub.CurrentPeriodStart, start)
		}
		amt += fs.pendingProration
		fs.pendingProration = 0
		fs.sub.CurrentPeriodStart, fs.sub.CurrentPeriodEnd = start, end
		if _, out := f.charge(fs, amt, cur, start, end); out == paid {
			fs.sub.Status, fs.pastDueSince = tally.StatusActive, time.Time{}
		} else {
			f.pastDue(fs)
		}
		f.emit("customer.subscription.updated", tally.ObjectSubscription, id)
	}
}

// ReportUsage implements tally.Meterer. A repeated Identifier is ignored.
func (f *FakeProvider) ReportUsage(_ context.Context, e tally.MeterEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.customers[e.Customer] == nil {
		return fmt.Errorf("%w: customer %s", tally.ErrNotFound, e.Customer)
	}
	if e.Identifier == "" || e.EventName == "" {
		return errors.New("tallytest: meter event needs an identifier and an event name")
	}
	if f.usageIDs[e.Identifier] {
		return nil
	}
	f.usageIDs[e.Identifier] = true
	at := e.Timestamp
	if at.IsZero() {
		at = f.now()
	}
	f.usage = append(f.usage, fakeUsage{customer: e.Customer, event: e.EventName, quantity: e.Quantity, at: at})
	return nil
}

// UsageSummary implements tally.Meterer.
func (f *FakeProvider) UsageSummary(_ context.Context, q tally.UsageQuery) (tally.UsageSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sum int64
	for _, u := range f.usage {
		if u.customer == q.Customer && u.event == q.EventName && !u.at.Before(q.Start) && u.at.Before(q.End) {
			sum += u.quantity
		}
	}
	return tally.UsageSummary{Meter: q.EventName, Quantity: sum, Start: q.Start, End: q.End}, nil
}

// Invoices implements tally.Invoicer.
func (f *FakeProvider) Invoices(_ context.Context, customer string, p tally.Page) ([]tally.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tally.Invoice
	started := p.After == ""
	for i := len(f.invOrder) - 1; i >= 0; i-- {
		inv := f.invoices[f.invOrder[i]]
		if inv.ProviderCustomerID != customer {
			continue
		}
		if !started {
			started = inv.ProviderID == p.After
			continue
		}
		out = append(out, *inv)
		if p.Limit > 0 && len(out) == p.Limit {
			break
		}
	}
	return out, nil
}

// Invoice implements tally.Invoicer.
func (f *FakeProvider) Invoice(_ context.Context, id string) (tally.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv, ok := f.invoices[id]
	if !ok {
		return tally.Invoice{}, fmt.Errorf("%w: invoice %s", tally.ErrNotFound, id)
	}
	return *inv, nil
}

// UpcomingInvoice implements tally.Invoicer.
func (f *FakeProvider) UpcomingInvoice(_ context.Context, _, subscriptionID string) (tally.InvoicePreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, err := f.liveSub(subscriptionID)
	if err != nil {
		return tally.InvoicePreview{}, err
	}
	amt, cur := f.licensed(fs.sub.Items, fs.percentOff)
	lines := []tally.InvoiceLine{{Description: lookupOf(fs.sub.Items), Amount: tally.Money{Amount: amt, Currency: cur}, PriceLookupKey: lookupOf(fs.sub.Items)}}
	if m := f.metered(fs, fs.sub.CurrentPeriodStart, f.now()); m > 0 {
		lines = append(lines, tally.InvoiceLine{Description: "Usage", Amount: tally.Money{Amount: m, Currency: cur}})
	}
	if fs.pendingProration != 0 {
		lines = append(lines, tally.InvoiceLine{Description: "Proration", Amount: tally.Money{Amount: fs.pendingProration, Currency: cur}, Proration: true})
	}
	sum, _ := sumLines(lines)
	return tally.InvoicePreview{
		Subtotal: tally.Money{Amount: sum, Currency: cur}, Total: tally.Money{Amount: sum, Currency: cur},
		AmountDue: tally.Money{Amount: max(0, sum), Currency: cur}, Lines: lines, PeriodEnd: fs.sub.CurrentPeriodEnd,
	}, nil
}

// Refund implements tally.Refunder.
func (f *FakeProvider) Refund(_ context.Context, req tally.RefundRequest) (tally.Refund, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv, ok := f.invoices[req.Invoice]
	if !ok {
		return tally.Refund{}, fmt.Errorf("%w: invoice %s", tally.ErrNotFound, req.Invoice)
	}
	if inv.Status != tally.InvoicePaidStatus || req.Amount.Amount <= 0 ||
		req.Amount.Amount > inv.AmountPaid.Amount-inv.AmountRefunded.Amount {
		return tally.Refund{}, fmt.Errorf("%w: invoice %s", tally.ErrRefundTooLarge, inv.ProviderID)
	}
	inv.AmountRefunded.Amount += req.Amount.Amount
	id := f.id("re")
	f.emit("charge.refunded", tally.ObjectOther, id)
	return tally.Refund{ID: id, Invoice: inv.ProviderID, Amount: req.Amount, Status: "succeeded"}, nil
}

// DefaultPaymentMethod implements tally.PaymentMethods.
func (f *FakeProvider) DefaultPaymentMethod(_ context.Context, customer string) (*tally.PaymentMethod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.customers[customer] == nil {
		return nil, fmt.Errorf("%w: customer %s", tally.ErrNotFound, customer)
	}
	return &tally.PaymentMethod{Type: "card", Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2034}, nil
}

// SyncCatalog implements tally.CatalogSyncer.
func (f *FakeProvider) SyncCatalog(_ context.Context, c *tally.Catalog, opts tally.SyncOptions) (tally.SyncPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var plan tally.SyncPlan
	byLookup := map[string]*fakePrice{}
	for _, p := range f.prices {
		if p.active {
			byLookup[p.lookup] = p
		}
	}
	for _, d := range c.Prices() {
		key := d.LookupKey()
		if p, ok := byLookup[key]; ok {
			plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncKeep, LookupKey: key, ProviderPriceID: p.id})
			plan.Mappings = append(plan.Mappings, tally.PriceMapping{LookupKey: key, Provider: tally.ProviderFake, ProviderPriceID: p.id, ProviderProductID: p.product, Active: true})
			continue
		}
		var m tally.PriceMapping
		if !opts.DryRun {
			prod, ok := f.products[d.Plan]
			if !ok {
				prod = f.id("prod")
				f.products[d.Plan] = prod
			}
			p := &fakePrice{id: f.id("price"), product: prod, lookup: key, interval: d.Interval, metered: d.Metered, meterEvent: d.MeterEvent, active: true, amount: d.Amount}
			if d.Metered {
				p.amount = d.UnitAmount
			}
			f.prices[p.id] = p
			m = tally.PriceMapping{LookupKey: key, Provider: tally.ProviderFake, ProviderPriceID: p.id, ProviderProductID: prod, Active: true}
		} else {
			m = tally.PriceMapping{LookupKey: key, Provider: tally.ProviderFake, Active: true}
		}
		plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncCreate, LookupKey: key, ProviderPriceID: m.ProviderPriceID})
		plan.Mappings = append(plan.Mappings, m)
	}
	for _, m := range opts.Existing {
		if _, ok := c.Price(m.LookupKey); ok || !m.Active {
			continue
		}
		plan.Actions = append(plan.Actions, tally.SyncAction{Kind: tally.SyncArchive, LookupKey: m.LookupKey, ProviderPriceID: m.ProviderPriceID})
		if !opts.DryRun {
			if p := f.prices[m.ProviderPriceID]; p != nil {
				p.active = false
			}
		}
		m.Active = false
		plan.Mappings = append(plan.Mappings, m)
	}
	return plan, nil
}

// ListSubscriptionsSince implements tally.SubscriptionLister.
func (f *FakeProvider) ListSubscriptionsSince(_ context.Context, since time.Time, fn func(tally.Subscription) error) error {
	f.mu.Lock()
	var subs []tally.Subscription
	for _, id := range f.subOrder {
		if fs := f.subs[id]; !fs.sub.CreatedAt.Before(since) {
			subs = append(subs, f.snapshot(fs))
		}
	}
	f.mu.Unlock()
	for _, s := range subs {
		if err := fn(s); err != nil {
			return err
		}
	}
	return nil
}

// DropEvents discards the events emitted since the last TakeEvents, as if
// their deliveries were lost.
func (f *FakeProvider) DropEvents() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending = len(f.events)
}

// StripeShapedEvent returns a minimal Stripe-shaped event body, as the
// FakeProvider emits and DecodeStripeShaped reads.
func StripeShapedEvent(id, eventType string, ot tally.ObjectType, objectID string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": id, "object": "event", "type": eventType, "created": time.Now().Unix(),
		"data": map[string]any{"object": map[string]any{"id": objectID, "object": objectName(ot)}},
	})
	return b
}

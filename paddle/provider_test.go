package paddle

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"
)

const mockSecret = "pdl_ntfset_mock"

func (m *mockPaddle) provider(opts ...ProviderOption) *Provider {
	return NewProvider(m.client(), mockSecret, append([]ProviderOption{WithVerifyOptions(VerifyOptions{Now: m.clock})}, opts...)...)
}

func paddleEventBody(id, eventType string, _ tally.ObjectType, objectID string) []byte {
	b, _ := json.Marshal(map[string]any{"event_id": id, "event_type": eventType, "occurred_at": "2027-01-05T16:00:00Z",
		"notification_id": "ntf_1", "data": map[string]any{"id": objectID}})
	return b
}

func TestProviderContract(t *testing.T) {
	tallytest.RunProviderContract(t, func(t *testing.T) tallytest.ProviderHarness {
		t.Helper()
		m := newMockPaddle(t)
		return tallytest.ProviderHarness{
			Provider: m.provider(),
			Now:      m.clock,
			Sign: func(body []byte, at time.Time) http.Header {
				return http.Header{"Paddle-Signature": {SignPayload(body, mockSecret, at)}}
			},
			EventBody: paddleEventBody,
		}
	})
}

func syncedService(t *testing.T, m *mockPaddle, st tally.Store, people *tallytest.Billables) *tally.Service {
	t.Helper()
	svc := tally.New(m.provider(), st, tally.WithCatalog(tallytest.ContractCatalog()), tally.WithClock(m.clock),
		tally.WithKinds(tally.Kind("user", people.Resolve)))
	if _, err := svc.SyncCatalog(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	return svc
}

func oneUser(t *testing.T, m *mockPaddle) (*tally.Service, tally.BillableRef) {
	t.Helper()
	people := &tallytest.Billables{}
	u := tally.Ref("user", "1")
	people.Add(tallytest.Billable{Ref: u, Email: "a@example.com", Name: "Ada", Locale: "fr"})
	return syncedService(t, m, tallytest.NewMemoryStore(), people), u
}

func TestSubscriptionRequests(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	svc, u := oneUser(t, m)

	if _, err := svc.Subscribe(ctx, u, "api"); err != nil {
		t.Fatal(err)
	}
	tx := m.sent("POST", "/transactions")[0]
	if tx["collection_mode"] != "automatic" || tx["customer_id"] == "" {
		t.Fatalf("transaction body %v", tx)
	}
	if cd := tx["custom_data"].(map[string]any); cd[tally.MetaBillable] != "user:1" || cd[tally.MetaPlan] != "api" {
		t.Fatalf("custom data %v", cd)
	}
	if _, err := svc.Swap(ctx, u, "basic"); err != nil {
		t.Fatal(err)
	}
	patches := m.sent("PATCH", "/subscriptions/sub_mock0001")
	swap := patches[len(patches)-1]
	items := swap["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["quantity"] != float64(1) || swap["proration_billing_mode"] != ProratedNextBillingPeriod {
		t.Fatalf("swap body %v", swap)
	}
	if _, err := svc.PreviewSwap(ctx, u, "team", tally.Seats(2)); err != nil {
		t.Fatal(err)
	}
	if len(m.sent("PATCH", "/subscriptions/sub_mock0001/preview")) != 1 {
		t.Fatal("preview did not use the preview endpoint")
	}
	cust := m.sent("POST", "/customers")[0]
	if cust["locale"] != "fr" || cust["custom_data"].(map[string]any)[tally.MetaBillable] != "user:1" {
		t.Fatalf("customer body %v", cust)
	}
	if got := m.sent("POST", "/prices"); len(got) != len(tallytest.ContractCatalog().Prices()) {
		t.Fatalf("created %d prices", len(got))
	}
}

func TestSubscribeRequiresAction(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	svc, u := oneUser(t, m)
	m.mu.Lock()
	m.action = 1
	m.mu.Unlock()
	sub, err := svc.Subscribe(ctx, u, "basic")
	var ar *tally.ActionRequired
	if !errors.As(err, &ar) || sub.Status != tally.StatusIncomplete || !strings.Contains(ar.URL, "_ptxn=txn_mock") {
		t.Fatalf("Subscribe = %+v, %v", sub, err)
	}
}

func TestSubscribeDeclined(t *testing.T) {
	m := newMockPaddle(t)
	p := m.provider()
	ctx := context.Background()
	cust, err := p.EnsureCustomer(ctx, tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com"}, "")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := p.SyncCatalog(ctx, tallytest.ContractCatalog(), tally.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.decline = 1
	m.mu.Unlock()
	_, err = p.CreateSubscription(ctx, tally.CreateSubscription{Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: plan.Mappings[0].ProviderPriceID, Quantity: 1}}})
	if !errors.Is(err, tally.ErrCardDeclined) {
		t.Fatalf("declined create = %v, want ErrCardDeclined", err)
	}
}

func TestPauseUnpause(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	p := m.provider()
	cust, _ := p.EnsureCustomer(ctx, tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com"}, "")
	plan, err := p.SyncCatalog(ctx, tallytest.ContractCatalog(), tally.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var pid string
	for _, mp := range plan.Mappings {
		if mp.LookupKey == "basic.monthly.v2" {
			pid = mp.ProviderPriceID
		}
	}
	s, err := p.CreateSubscription(ctx, tally.CreateSubscription{Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: pid, Quantity: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	resume := m.clock().Add(10 * 24 * time.Hour).Truncate(time.Second)
	paused, err := p.PauseSubscription(ctx, s.ProviderID, resume)
	if err != nil || paused.Status != tally.StatusPaused {
		t.Fatalf("Pause = %+v, %v", paused, err)
	}
	if body := m.sent("POST", "/subscriptions/"+s.ProviderID+"/pause")[0]; body["effective_from"] != Immediately || body["resume_at"] != resume.Format(time.RFC3339) {
		t.Fatalf("pause body %v", body)
	}
	back, err := p.UnpauseSubscription(ctx, s.ProviderID)
	if err != nil || back.Status != tally.StatusActive {
		t.Fatalf("Unpause = %+v, %v", back, err)
	}
	if _, err := p.UnpauseSubscription(ctx, "sub_missing"); !errors.Is(err, tally.ErrNotFound) {
		t.Fatalf("unpause of an unknown subscription: %v", err)
	}
	sched, err := p.c.PauseSubscription(ctx, s.ProviderID, NextBillingPeriod, time.Time{})
	if err != nil || sched.ScheduledChange == nil || sched.ScheduledChange.Action != "pause" {
		t.Fatalf("scheduled pause = %+v, %v", sched, err)
	}
	if got, err := p.UnpauseSubscription(ctx, s.ProviderID); err != nil || got.Status != tally.StatusActive {
		t.Fatalf("clearing a scheduled pause = %+v, %v", got, err)
	}
	if after, _ := p.c.GetSubscription(ctx, s.ProviderID); after.ScheduledChange != nil {
		t.Fatalf("scheduled change left: %+v", after.ScheduledChange)
	}
}

func TestUnpauseKeepsScheduledCancel(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	p := m.provider()
	cust, _ := p.EnsureCustomer(ctx, tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com"}, "")
	plan, err := p.SyncCatalog(ctx, tallytest.ContractCatalog(), tally.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var pid string
	for _, mp := range plan.Mappings {
		if mp.LookupKey == "basic.monthly.v2" {
			pid = mp.ProviderPriceID
		}
	}
	s, err := p.CreateSubscription(ctx, tally.CreateSubscription{Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: pid, Quantity: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.c.CancelSubscription(ctx, s.ProviderID, NextBillingPeriod); err != nil {
		t.Fatal(err)
	}
	got, err := p.UnpauseSubscription(ctx, s.ProviderID)
	if err != nil || got.Status != tally.StatusActive {
		t.Fatalf("Unpause = %+v, %v", got, err)
	}
	after, err := p.c.GetSubscription(ctx, s.ProviderID)
	if err != nil || after.ScheduledChange == nil || after.ScheduledChange.Action != "cancel" {
		t.Fatalf("scheduled cancel lost: %+v, %v", after, err)
	}
}

func TestRefundDiscountedPartial(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	p := m.provider()
	tx := &Transaction{ID: "txn_disc", Status: "completed", CurrencyCode: "USD", CreatedAt: m.now}
	tx.Details = TransactionDetails{LineItems: []TransactionLine{{ID: "txnitm_1", Quantity: 1,
		Totals: Totals{Subtotal: 1000, Discount: 200, Tax: 160, Total: 960, GrandTotal: 960, CurrencyCode: "USD"}}},
		Totals: Totals{Subtotal: 1000, Discount: 200, Tax: 160, Total: 960, GrandTotal: 960, CurrencyCode: "USD"}}
	m.mu.Lock()
	m.txs[tx.ID] = tx
	m.txOrder = append(m.txOrder, tx.ID)
	m.mu.Unlock()
	if _, err := p.Refund(ctx, tally.RefundRequest{Invoice: tx.ID, Amount: tally.USD(480), Reason: "half"}); err != nil {
		t.Fatalf("half refund: %v", err)
	}
	bodies := m.sent("POST", "/adjustments")
	items, _ := bodies[0]["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["amount"] != "400" {
		t.Fatalf("half refund items %v, want 400 pre-tax", bodies[0]["items"])
	}
	if _, err := p.Refund(ctx, tally.RefundRequest{Invoice: tx.ID, Amount: tally.USD(470), Reason: "rest"}); err != nil {
		t.Fatalf("near-full refund: %v", err)
	}
	bodies = m.sent("POST", "/adjustments")
	items, _ = bodies[1]["items"].([]any)
	if got := items[0].(map[string]any)["amount"]; got != "392" {
		t.Fatalf("second refund amount %v, want 392 (<= 800 pre-tax total)", got)
	}
}

func TestMerchantOfRecordTax(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	m.taxBP = 2000
	p := m.provider()
	cust, _ := p.EnsureCustomer(ctx, tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com"}, "")
	plan, _ := p.SyncCatalog(ctx, tallytest.ContractCatalog(), tally.SyncOptions{})
	var pid string
	for _, mp := range plan.Mappings {
		if mp.LookupKey == "basic.monthly.v1" {
			pid = mp.ProviderPriceID
		}
	}
	s, err := p.CreateSubscription(ctx, tally.CreateSubscription{Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: pid, Quantity: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	invs, err := p.Invoices(ctx, cust, tally.Page{Limit: 10})
	if err != nil || len(invs) != 1 {
		t.Fatalf("Invoices = %+v, %v", invs, err)
	}
	d, err := p.InvoiceDetail(ctx, invs[0].ProviderID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subtotal != tally.USD(800) || d.Tax != tally.USD(160) || d.GrandTotal != tally.USD(960) || d.Total != tally.USD(960) || d.AmountPaid != tally.USD(960) {
		t.Fatalf("totals: %+v", d)
	}
	if len(d.TaxRates) != 1 || d.TaxRates[0].Rate != "0.2" || d.TaxRates[0].Tax != tally.USD(160) {
		t.Fatalf("tax rates %+v", d.TaxRates)
	}
	if d.Status != tally.InvoicePaidStatus || d.ProviderSubscriptionID != s.ProviderID || d.Number == "" {
		t.Fatalf("invoice %+v", d.Invoice)
	}
	if d.PDFURL != "https://paddle.test/invoices/"+d.ProviderID+".pdf" || invs[0].PDFURL != d.PDFURL {
		t.Fatalf("PDF URL %q", d.PDFURL)
	}
	up, err := p.UpcomingInvoice(ctx, cust, s.ProviderID)
	if err != nil || up.Total != tally.USD(960) || up.Subtotal != tally.USD(800) || up.PeriodEnd.IsZero() {
		t.Fatalf("UpcomingInvoice = %+v, %v", up, err)
	}
	r, err := p.Refund(ctx, tally.RefundRequest{Invoice: d.ProviderID, Amount: tally.USD(480), Reason: "goodwill"})
	if err != nil || r.Amount != tally.USD(480) || r.Status != "approved" {
		t.Fatalf("Refund incl. tax = %+v, %v", r, err)
	}
	if _, err := p.Refund(ctx, tally.RefundRequest{Invoice: d.ProviderID, Amount: tally.USD(500)}); !errors.Is(err, tally.ErrRefundTooLarge) {
		t.Fatalf("refund beyond what is left: %v", err)
	}
	if _, err := p.Refund(ctx, tally.RefundRequest{Invoice: d.ProviderID, Amount: tally.EUR(100)}); !errors.Is(err, tally.ErrRefundTooLarge) {
		t.Fatalf("refund in another currency: %v", err)
	}
	if r, err = p.Refund(ctx, tally.RefundRequest{Invoice: d.ProviderID, Amount: tally.USD(480)}); err != nil || r.Amount != tally.USD(480) {
		t.Fatalf("refund of the rest = %+v, %v", r, err)
	}
}

func TestHostedPages(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	p := m.provider(WithCheckoutURL("https://app.test/pay"))
	cust, _ := p.EnsureCustomer(ctx, tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com"}, "")
	plan, _ := p.SyncCatalog(ctx, tallytest.ContractCatalog(), tally.SyncOptions{})
	r, err := p.Checkout(ctx, tally.ProviderCheckout{
		Mode: tally.CheckoutSubscription, Customer: cust, SuccessURL: "https://app.test/ok", ClientReferenceID: "ref-1",
		Items: []tally.CheckoutItem{{PriceID: plan.Mappings[0].ProviderPriceID, Quantity: 1}}, Metadata: map[string]string{"k": "v"},
	})
	if err != nil || !strings.HasPrefix(r.URL, "https://app.test/pay?_ptxn=txn_mock") {
		t.Fatalf("Checkout = %+v, %v", r, err)
	}
	res, err := p.CheckoutSession(ctx, r.ID)
	if err != nil || res.Status != "open" || res.PaymentStatus != "unpaid" || res.ClientReferenceID != "ref-1" || res.Metadata["k"] != "v" {
		t.Fatalf("open CheckoutSession = %+v, %v", res, err)
	}
	m.completeCheckout(r.ID)
	res, err = p.CheckoutSession(ctx, r.ID)
	if err != nil || res.Status != "complete" || res.PaymentStatus != "paid" || res.SubscriptionID == "" {
		t.Fatalf("complete CheckoutSession = %+v, %v", res, err)
	}
	if _, err := p.Checkout(ctx, tally.ProviderCheckout{Mode: tally.CheckoutSetup, Customer: cust}); !errors.Is(err, tally.ErrUnsupported) {
		t.Fatalf("setup checkout: %v", err)
	}
	pr, err := p.Portal(ctx, cust, "https://app.test/billing")
	if err != nil || !strings.HasPrefix(pr.URL, "https://customer-portal.paddle.test/") {
		t.Fatalf("Portal = %+v, %v", pr, err)
	}
	pu, err := p.PaymentMethodUpdate(ctx, res.SubscriptionID)
	if err != nil || !strings.Contains(pu.URL, "_ptxn=") {
		t.Fatalf("PaymentMethodUpdate = %+v, %v", pu, err)
	}
	pm, err := p.DefaultPaymentMethod(ctx, cust)
	if err != nil || pm == nil || pm.Brand != "visa" || pm.Last4 != "4242" {
		t.Fatalf("DefaultPaymentMethod = %+v, %v", pm, err)
	}
	m.mu.Lock()
	m.noPM[cust] = true
	m.mu.Unlock()
	if pm, err := p.DefaultPaymentMethod(ctx, cust); err != nil || pm != nil {
		t.Fatalf("no payment method = %+v, %v", pm, err)
	}
	m.mu.Lock()
	m.action = 1
	m.mu.Unlock()
	delete(m.noPM, cust)
	inv, err := p.CreateSubscription(ctx, tally.CreateSubscription{Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: plan.Mappings[0].ProviderPriceID, Quantity: 1}}})
	var ar *tally.ActionRequired
	if !errors.As(err, &ar) || inv.Status != tally.StatusIncomplete {
		t.Fatalf("CreateSubscription needing action = %+v, %v", inv, err)
	}
	invs, err := p.Invoices(ctx, cust, tally.Page{Limit: 1})
	if err != nil || len(invs) != 1 || invs[0].Status != tally.InvoiceOpen || invs[0].HostedURL != ar.URL || invs[0].AmountDue.Amount == 0 {
		t.Fatalf("open invoice = %+v, %v", invs, err)
	}
}

func TestAdHocCheckoutItems(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	p := m.provider()
	cust, _ := p.EnsureCustomer(ctx, tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com"}, "")
	_, err := p.Checkout(ctx, tally.ProviderCheckout{
		Mode: tally.CheckoutPayment, Customer: cust, SuccessURL: "https://app.test/ok",
		Items: []tally.CheckoutItem{{Name: "Sayso", Quantity: 1, CustomAmount: &tally.CustomAmount{Min: tally.USD(100), Max: tally.USD(10000), Suggested: tally.USD(500)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := m.sent("POST", "/transactions")[0]["items"].([]any)[0].(map[string]any)["price"].(map[string]any)
	if item["unit_price"].(map[string]any)["amount"] != "500" || item["custom_data"].(map[string]any)["tally_custom_min"] != "100" {
		t.Fatalf("ad-hoc price %v", item)
	}
	if _, err := p.Checkout(ctx, tally.ProviderCheckout{Mode: tally.CheckoutPayment, Items: []tally.CheckoutItem{{Name: "x", Quantity: 1}}}); err == nil {
		t.Fatal("an item without an amount was accepted")
	}
	if _, err := p.Checkout(ctx, tally.ProviderCheckout{Mode: tally.CheckoutPayment}); err == nil {
		t.Fatal("a checkout without items was accepted")
	}
}

func TestEnsureCustomerAdoptsConflict(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	p := m.provider()
	b := tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "a@example.com", Name: "Ada"}
	first, err := p.EnsureCustomer(ctx, b, "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := p.EnsureCustomer(ctx, b, "")
	if err != nil || again != first {
		t.Fatalf("same billable twice = %q, %v; want %q", again, err, first)
	}
	other := tallytest.Billable{Ref: tally.Ref("user", "2"), Email: "a@example.com", Name: "Bob"}
	if _, err := p.EnsureCustomer(ctx, other, ""); err == nil {
		t.Fatal("a customer of another billable was adopted")
	}
	if _, err := p.EnsureCustomer(ctx, b, "ctm_missing"); !errors.Is(err, tally.ErrNotFound) {
		t.Fatalf("unknown existing customer: %v", err)
	}
}

type mirror struct {
	Subs     map[string]tally.Subscription
	Invoices map[string]tally.Invoice
}

func mirrorOf(t *testing.T, st tally.Store) mirror {
	t.Helper()
	ctx := context.Background()
	out := mirror{map[string]tally.Subscription{}, map[string]tally.Invoice{}}
	subs, _, err := st.ListSubscriptions(ctx, tally.SubscriptionQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		s.ID, s.UpdatedAt = "", time.Time{}
		for i := range s.Items {
			s.Items[i].ID = ""
		}
		out.Subs[s.ProviderID] = s
	}
	invs, _, err := st.ListInvoices(ctx, tally.InvoiceQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range invs {
		in.ID, in.SubscriptionID = "", ""
		out.Invoices[in.ProviderID] = in
	}
	return out
}

// TestWebhookShuffleReplay runs a Paddle history through the mock, then
// delivers every event three times in random order to a fresh mirror. The
// result must equal both the mirror that saw each event once in order and
// Paddle's own final state.
func TestWebhookShuffleReplay(t *testing.T) {
	ctx := context.Background()
	m := newMockPaddle(t)
	m.taxBP = 1000
	people := &tallytest.Billables{}
	a, b, c := tally.Ref("user", "a"), tally.Ref("user", "b"), tally.Ref("user", "c")
	people.Add(tallytest.Billable{Ref: a, Email: "a@x.test", Name: "A"}, tallytest.Billable{Ref: b, Email: "b@x.test", Name: "B"},
		tallytest.Billable{Ref: c, Email: "c@x.test", Name: "C"})
	inOrder := tallytest.NewMemoryStore()
	svc := syncedService(t, m, inOrder, people)
	delivered := 0
	deliver := func(svc *tally.Service, events [][]byte) {
		t.Helper()
		h := svc.WebhookHandler()
		for _, ev := range events {
			r := httptest.NewRequest(http.MethodPost, "/paddle/webhook", strings.NewReader(string(ev)))
			r.Header.Set("Paddle-Signature", SignPayload(ev, mockSecret, m.clock()))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("delivery: %d %s", w.Code, w.Body)
			}
		}
	}
	catchUp := func() {
		evs := m.allEvents()
		deliver(svc, evs[delivered:])
		delivered = len(evs)
	}

	r, err := svc.Checkout(ctx, a, tally.CheckoutRequest{Plan: "basic", SuccessURL: "https://x.test/ok", SkipTrial: false})
	if err != nil {
		t.Fatal(err)
	}
	m.completeCheckout(r.ID)
	catchUp()
	if _, err := svc.Subscribe(ctx, b, "team", tally.Seats(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Subscribe(ctx, c, "api"); err != nil {
		t.Fatal(err)
	}
	catchUp()
	if _, err := svc.UpdateQuantity(ctx, b, 4, tally.ProrateNow()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Swap(ctx, c, "basic"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Cancel(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Resume(ctx, c); err != nil {
		t.Fatal(err)
	}
	catchUp()
	invs, _, _ := svc.Invoices(ctx, b, 10, 0)
	if _, err := svc.Refund(ctx, invs[len(invs)-1].ID, tally.USD(200), "requested_by_customer", "ops"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.decline = 1
	m.mu.Unlock()
	m.advance(35 * 24 * time.Hour)
	catchUp()
	if s, _ := svc.Current(ctx, a, ""); s.Status != tally.StatusPastDue {
		t.Fatalf("a is %s after a declined renewal, want past_due", s.Status)
	}
	m.payOpen(m.subOrder[0])
	if _, err := svc.CancelNow(ctx, b); err != nil {
		t.Fatal(err)
	}
	catchUp()

	want := mirrorOf(t, inOrder)
	events := m.allEvents()
	fresh := tallytest.NewMemoryStore()
	customers, _, _ := inOrder.ListCustomers(ctx, tally.CustomerQuery{Limit: 100})
	for _, cu := range customers {
		if err := fresh.SaveCustomer(ctx, &cu); err != nil {
			t.Fatal(err)
		}
	}
	replay := tally.New(m.provider(), fresh, tally.WithCatalog(tallytest.ContractCatalog()), tally.WithClock(m.clock),
		tally.WithKinds(tally.Kind("user", people.Resolve)))
	var deliveries [][]byte
	for range 3 {
		deliveries = append(deliveries, events...)
	}
	rand.New(rand.NewPCG(7, 11)).Shuffle(len(deliveries), func(i, j int) { deliveries[i], deliveries[j] = deliveries[j], deliveries[i] })
	deliver(replay, deliveries)

	got := mirrorOf(t, fresh)
	// The Service that issued the refund recorded it; a transaction does not
	// carry it, so a fresh mirror cannot see it.
	for k, inv := range want.Invoices {
		inv.AmountRefunded = tally.USD(0)
		want.Invoices[k] = inv
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("shuffled replay diverged\n got %+v\nwant %+v", got, want)
	}
	for id, s := range got.Subs {
		remote, err := m.client().GetSubscription(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if string(s.Status) != remote.Status || s.CancelAtPeriodEnd != (remote.ScheduledChange != nil && remote.ScheduledChange.Action == "cancel") {
			t.Fatalf("mirror of %s is %s/%v, Paddle has %s/%v", id, s.Status, s.CancelAtPeriodEnd, remote.Status, remote.ScheduledChange)
		}
	}
	taxed := false
	for _, in := range got.Invoices {
		taxed = taxed || in.Total.Amount > 0
	}
	if !taxed {
		t.Fatal("no invoice carried a total")
	}
	if _, total, _ := fresh.ListWebhookEvents(ctx, tally.WebhookEventQuery{Unprocessed: true}); total != 0 {
		t.Fatalf("%d events left unprocessed", total)
	}
	if _, total, _ := fresh.ListWebhookEvents(ctx, tally.WebhookEventQuery{}); total != len(events) {
		t.Fatalf("logged %d events, want %d", total, len(events))
	}
}

func TestPaddleObjectsDecode(t *testing.T) {
	const sub = `{"id":"sub_01","status":"active","customer_id":"ctm_01","currency_code":"USD","created_at":"2027-01-01T00:00:00.123Z",
	 "scheduled_change":{"action":"cancel","effective_at":"2027-02-01T00:00:00Z","resume_at":null},
	 "current_billing_period":{"starts_at":"2027-01-01T00:00:00Z","ends_at":"2027-02-01T00:00:00Z"},
	 "custom_data":{"tally_billable":"user:1","seats":3,"flag":true,"nested":{"a":1}},
	 "items":[
	  {"status":"active","quantity":3,"recurring":true,"price":{"id":"pri_1","unit_price":{"amount":"1200","currency_code":"USD"},
	    "billing_cycle":{"interval":"month","frequency":1},"custom_data":{"tally_lookup_key":"team.monthly.v1"}}},
	  {"status":"inactive","quantity":1,"price":{"id":"pri_old","unit_price":{"amount":"1","currency_code":"USD"}}},
	  {"status":"active","quantity":1,"price":{"id":"pri_2","unit_price":{"amount":"1","currency_code":"USD"},
	    "billing_cycle":{"interval":"year","frequency":1},"custom_data":{"tally_lookup_key":"api.api_calls.v1","tally_metered":"true"}}}]}`
	var s Subscription
	if err := json.Unmarshal([]byte(sub), &s); err != nil {
		t.Fatal(err)
	}
	got := ToTally(&s)
	if got.Quantity != 3 || got.Status != tally.StatusActive || !got.CancelAtPeriodEnd || got.EndsAt.Unix() != 1801440000 ||
		got.CurrentPeriodEnd.Unix() != 1801440000 || got.Metadata["tally_billable"] != "user:1" || got.Metadata["seats"] != "3" || got.Metadata["flag"] != "true" ||
		len(got.Items) != 2 || got.Items[0].UnitAmount != tally.USD(1200) || got.Items[0].PriceLookupKey != "team.monthly.v1" ||
		!got.Items[1].Metered || got.Items[1].Quantity != 0 || got.Items[1].Interval != tally.IntervalYear {
		t.Fatalf("ToTally = %+v", got)
	}
	const txn = `{"id":"txn_01","status":"completed","customer_id":"ctm_01","subscription_id":"sub_01","invoice_number":"1001-1",
	 "currency_code":"EUR","billed_at":"2027-01-01T00:00:05Z","created_at":"2027-01-01T00:00:00Z",
	 "checkout":{"url":null},"billing_period":{"starts_at":"2027-01-01T00:00:00Z","ends_at":"2027-02-01T00:00:00Z"},
	 "details":{"totals":{"subtotal":"1000","tax":"190","total":"1190","grand_total":"1190","currency_code":"EUR"},
	  "tax_rates_used":[{"tax_rate":"0.19","totals":{"subtotal":"1000","tax":"190","total":"1190"}}]}}`
	var tx Transaction
	if err := json.Unmarshal([]byte(txn), &tx); err != nil {
		t.Fatal(err)
	}
	in := InvoiceToTally(&tx, "https://pdf")
	if in.Total != tally.EUR(1190) || in.AmountPaid != tally.EUR(1190) || in.Status != tally.InvoicePaidStatus || in.PDFURL != "https://pdf" ||
		in.ProviderSubscriptionID != "sub_01" || in.PaidAt.Unix() != 1798761605 || in.HostedURL != "" {
		t.Fatalf("InvoiceToTally = %+v", in)
	}
	d := detailOf(&tx, in)
	if d.Tax != tally.EUR(190) || d.Subtotal != tally.EUR(1000) || d.TaxRates[0].Rate != "0.19" {
		t.Fatalf("detail %+v", d)
	}
	for status, want := range map[string]tally.InvoiceStatus{"draft": tally.InvoiceDraft, "ready": tally.InvoiceOpen, "billed": tally.InvoiceOpen,
		"past_due": tally.InvoiceOpen, "paid": tally.InvoicePaidStatus, "canceled": tally.InvoiceVoid} {
		if got := invoiceStatus(status); got != want {
			t.Errorf("invoiceStatus(%s) = %s, want %s", status, got, want)
		}
	}
}

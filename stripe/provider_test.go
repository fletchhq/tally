package stripe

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

const mockSecret = "whsec_mock"

func (m *mockStripe) provider() *Provider {
	return NewProvider(m.client(), mockSecret, WithVerifyOptions(VerifyOptions{Now: m.clock}))
}

func stripeEventBody(id, eventType string, ot tally.ObjectType, objectID string) []byte {
	obj := map[tally.ObjectType]string{tally.ObjectCheckoutSession: "checkout.session", tally.ObjectOther: "charge"}[ot]
	if obj == "" {
		obj = string(ot)
	}
	b, _ := json.Marshal(map[string]any{"id": id, "object": "event", "type": eventType, "created": 1,
		"data": map[string]any{"object": map[string]any{"id": objectID, "object": obj}}})
	return b
}

func TestProviderContract(t *testing.T) {
	tallytest.RunProviderContract(t, func(t *testing.T) tallytest.ProviderHarness {
		t.Helper()
		m := newMockStripe(t)
		return tallytest.ProviderHarness{
			Provider: m.provider(),
			Now:      m.clock,
			Sign: func(body []byte, at time.Time) http.Header {
				return http.Header{"Stripe-Signature": {SignPayload(body, mockSecret, at)}}
			},
			EventBody: stripeEventBody,
		}
	})
}

func syncedService(t *testing.T, m *mockStripe, st tally.Store, people *tallytest.Billables) *tally.Service {
	t.Helper()
	svc := tally.New(m.provider(), st, tally.WithCatalog(tallytest.ContractCatalog()), tally.WithClock(m.clock),
		tally.WithKinds(tally.Kind("user", people.Resolve)))
	if _, err := svc.SyncCatalog(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestFlexibleBillingRequests(t *testing.T) {
	ctx := context.Background()
	m := newMockStripe(t)
	people := &tallytest.Billables{}
	u := tally.Ref("user", "1")
	people.Add(tallytest.Billable{Ref: u, Email: "a@example.com", Name: "Ada", Locale: "fr"})
	svc := syncedService(t, m, tallytest.NewMemoryStore(), people)

	if _, err := svc.Subscribe(ctx, u, "api"); err != nil {
		t.Fatal(err)
	}
	create := m.sent("POST", "/v1/subscriptions")[0]
	if create.Get("billing_mode[type]") != "flexible" || create.Get("payment_behavior") != "allow_incomplete" || create.Has("items[0][quantity]") {
		t.Fatalf("create form %v", create)
	}
	if _, err := svc.Swap(ctx, u, "basic"); err != nil {
		t.Fatal(err)
	}
	updates := m.sent("POST", "/v1/subscriptions/sub_mock0001")
	swap := updates[len(updates)-1]
	if swap.Get("items[0][price]") == "" || swap.Get("items[1][deleted]") != "true" || swap.Get("items[1][id]") == "" {
		t.Fatalf("metered swap must add the new item and delete the old one: %v", swap)
	}
	for k := range swap {
		if strings.Contains(k, "clear_usage") {
			t.Fatalf("swap sent %s", k)
		}
	}
	if _, err := svc.PreviewSwap(ctx, u, "team", tally.Seats(2)); err != nil {
		t.Fatal(err)
	}
	if len(m.sent("POST", "/v1/invoices/create_preview")) != 1 {
		t.Fatal("preview did not use /v1/invoices/create_preview")
	}
	cust := m.sent("POST", "/v1/customers")[0]
	if cust.Get("metadata[tally_billable]") != "user:1" || cust.Get("preferred_locales[0]") != "fr" {
		t.Fatalf("customer form %v", cust)
	}
	meters := m.sent("POST", "/v1/billing/meters")
	if len(meters) != 1 || meters[0].Get("event_name") != "api_calls" || meters[0].Get("default_aggregation[formula]") != "sum" {
		t.Fatalf("meters created %v", meters)
	}
}

func TestSubscribeRequiresAction(t *testing.T) {
	ctx := context.Background()
	m := newMockStripe(t)
	people := &tallytest.Billables{}
	u := tally.Ref("user", "1")
	people.Add(tallytest.Billable{Ref: u, Email: "a@example.com", Name: "Ada"})
	svc := syncedService(t, m, tallytest.NewMemoryStore(), people)
	m.mu.Lock()
	m.action = 1
	m.mu.Unlock()
	sub, err := svc.Subscribe(ctx, u, "basic")
	var ar *tally.ActionRequired
	if !errors.As(err, &ar) || sub.Status != tally.StatusIncomplete || !strings.HasPrefix(ar.URL, "https://invoice.stripe.test/") ||
		!strings.Contains(ar.ClientSecret, "_secret_") || ar.SubscriptionID != sub.ProviderID {
		t.Fatalf("Subscribe = %+v, %v", sub, err)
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

// TestWebhookShuffleReplay runs a Stripe history through the mock, then
// delivers every event three times in random order to a fresh mirror. The
// result must equal both the mirror that saw each event once in order and
// Stripe's own final state.
func TestWebhookShuffleReplay(t *testing.T) {
	ctx := context.Background()
	m := newMockStripe(t)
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
			r := httptest.NewRequest(http.MethodPost, "/stripe/webhook", strings.NewReader(string(ev)))
			r.Header.Set("Stripe-Signature", SignPayload(ev, mockSecret, m.clock()))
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
	// The refund is recorded by the Service that issued it; Stripe
	// invoices do not carry it, so a fresh mirror cannot see it.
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
		if string(s.Status) != remote.Status || s.CancelAtPeriodEnd != remote.CancelAtPeriodEnd {
			t.Fatalf("mirror of %s is %s/%v, Stripe has %s/%v", id, s.Status, s.CancelAtPeriodEnd, remote.Status, remote.CancelAtPeriodEnd)
		}
	}
	if _, total, _ := fresh.ListWebhookEvents(ctx, tally.WebhookEventQuery{Unprocessed: true}); total != 0 {
		t.Fatalf("%d events left unprocessed", total)
	}
	if _, total, _ := fresh.ListWebhookEvents(ctx, tally.WebhookEventQuery{}); total != len(events) {
		t.Fatalf("logged %d events, want %d", total, len(events))
	}
}

func TestCloverObjectsDecode(t *testing.T) {
	const sub = `{"id":"sub_1","object":"subscription","customer":"cus_1","status":"active","cancel_at_period_end":true,
	 "cancel_at":1800000000,"canceled_at":1790000000,"ended_at":null,"trial_start":null,"trial_end":null,"created":1780000000,
	 "billing_mode":{"type":"flexible","updated_at":1780000000},"latest_invoice":"in_1","metadata":{"tally_billable":"user:1"},
	 "items":{"object":"list","has_more":false,"data":[
	  {"id":"si_1","quantity":3,"current_period_start":1790000000,"current_period_end":1792592000,
	   "price":{"id":"price_1","lookup_key":"team.monthly.v1","currency":"usd","unit_amount":1200,"recurring":{"interval":"month","usage_type":"licensed"}}},
	  {"id":"si_2","current_period_start":1790000000,"current_period_end":1792592000,
	   "price":{"id":"price_2","lookup_key":"api.api_calls.v1","currency":"usd","unit_amount":1,"recurring":{"interval":"month","usage_type":"metered","meter":"mtr_1"}}}]}}`
	var s Subscription
	if err := json.Unmarshal([]byte(sub), &s); err != nil {
		t.Fatal(err)
	}
	got := ToTally(&s)
	if got.Quantity != 3 || got.Status != tally.StatusActive || !got.CancelAtPeriodEnd || got.BillingMode != "flexible" ||
		got.CurrentPeriodEnd.Unix() != 1792592000 || got.EndsAt.Unix() != 1792592000 || got.Metadata["tally_billable"] != "user:1" ||
		len(got.Items) != 2 || got.Items[0].UnitAmount != tally.USD(1200) || !got.Items[1].Metered || got.Items[1].Quantity != 0 ||
		s.LatestInvoice.ID != "in_1" {
		t.Fatalf("ToTally = %+v", got)
	}
	const inv = `{"id":"in_1","object":"invoice","customer":"cus_1","status":"paid","number":"A-1","currency":"usd",
	 "total":3600,"amount_paid":3600,"amount_due":0,"hosted_invoice_url":"https://h","invoice_pdf":"https://p",
	 "period_start":1790000000,"period_end":1792592000,"created":1790000001,"status_transitions":{"paid_at":1790000002},
	 "parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_1"}},
	 "lines":{"data":[{"id":"il_1","amount":3600,"currency":"usd","quantity":3,"pricing":{"price_details":{"price":"price_1","product":"prod_1"}},
	   "parent":{"type":"subscription_item_details","subscription_item_details":{"proration":false,"subscription_item":"si_1"}}}]},
	 "payments":{"data":[{"id":"inpay_1","status":"paid","amount_paid":3600,"payment":{"type":"payment_intent","payment_intent":"pi_1"}}]}}`
	var in Invoice
	if err := json.Unmarshal([]byte(inv), &in); err != nil {
		t.Fatal(err)
	}
	ti := InvoiceToTally(&in)
	if ti.ProviderSubscriptionID != "sub_1" || ti.AmountPaid != tally.USD(3600) || ti.PaidAt.Unix() != 1790000002 ||
		ti.Status != tally.InvoicePaidStatus || in.Payments.Data[0].Payment.PaymentIntent != "pi_1" {
		t.Fatalf("InvoiceToTally = %+v", ti)
	}
}

func TestCheckoutAdditions(t *testing.T) {
	f := newFake(t)
	f.reply = `{"id":"cs_1","url":"https://checkout.stripe.com/c/pay/cs_1"}`
	_, err := f.client().CreateCheckoutSession(context.Background(), CheckoutParams{
		Mode: "subscription", SuccessURL: "https://app/ok", Customer: "cus_1",
		LineItems:       []LineItem{{Price: "price_1", Quantity: 1}, {Price: "price_m", Metered: true}},
		TaxIDCollection: true, PaymentMethodCollection: "if_required", Locale: "fr",
		Discounts: []Discount{{Coupon: "LAUNCH"}}, TrialEnd: 1800000000,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"tax_id_collection[enabled]": "true", "customer_update[name]": "auto", "payment_method_collection": "if_required",
		"locale": "fr", "discounts[0][coupon]": "LAUNCH", "subscription_data[trial_end]": "1800000000",
		"line_items[1][price]": "price_m", "line_items[1][quantity]": "",
	}
	for k, v := range want {
		if f.form.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, f.form.Get(k), v)
		}
	}
	_, err = f.client().CreateCheckoutSession(context.Background(), CheckoutParams{
		Mode: "payment", SuccessURL: "https://app/ok", AllowPromotionCodes: true,
		LineItems: []LineItem{{Price: "price_1", Quantity: 1}}, Discounts: []Discount{{PromotionCode: "promo_1"}},
	})
	if err == nil {
		t.Fatal("Discounts with AllowPromotionCodes accepted")
	}
}

func TestCustomAmountCreatesPriceFirst(t *testing.T) {
	f := newFake(t)
	var paths []string
	var forms []string
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		inner.ServeHTTP(w, r)
		forms = append(forms, f.form.Encode())
	})
	f.reply = `{"id":"price_pwyw","url":"https://checkout.stripe.com/c/pay/cs_1"}`
	_, err := f.client().CreateCheckoutSession(context.Background(), CheckoutParams{
		Mode: "payment", SuccessURL: "https://app/ok",
		LineItems: []LineItem{{Name: "Sayso", Currency: "USD", Quantity: 1, CustomAmount: &CustomUnitAmount{Minimum: 100, Preset: 500}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(paths, " ") != "/v1/prices /v1/checkout/sessions" {
		t.Fatalf("requests %v", paths)
	}
	if !strings.Contains(forms[0], "custom_unit_amount%5Benabled%5D=true") || strings.Contains(forms[0], "unit_amount=") ||
		f.form.Get("line_items[0][price]") != "price_pwyw" {
		t.Fatalf("price form %s; session form %v", forms[0], f.form)
	}
}

func TestSubscriptionItemEndpoints(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.reply = `{"id":"si_1"}`
	if _, err := f.client().CreateSubscriptionItem(ctx, SubscriptionItemCreateParams{Subscription: "sub_1", Price: "price_m", ProrationBehavior: "none"}); err != nil {
		t.Fatal(err)
	}
	if f.last.URL.Path != "/v1/subscription_items" || f.form.Get("subscription") != "sub_1" || f.form.Has("quantity") {
		t.Fatalf("create item %s %v", f.last.URL.Path, f.form)
	}
	if _, err := f.client().UpdateSubscriptionItem(ctx, "si_1", 4, ""); err != nil || f.form.Get("quantity") != "4" {
		t.Fatalf("update item: %v %v", err, f.form)
	}
	if err := f.client().DeleteSubscriptionItem(ctx, "si_1", "none"); err != nil {
		t.Fatal(err)
	}
	if f.last.Method != http.MethodDelete || f.last.URL.RawQuery != "proration_behavior=none" || strings.Contains(f.last.URL.RawQuery, "clear_usage") {
		t.Fatalf("delete item %s %s", f.last.Method, f.last.URL)
	}
	if _, err := f.client().GetSubscription(ctx, "../v1/customers"); err == nil {
		t.Fatal("path traversal in an ID was accepted")
	}
}

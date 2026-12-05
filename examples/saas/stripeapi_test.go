package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/stripe"
)

const stripeWebhookSecret = "whsec_saas_swap"

// stripeAPI is a stand-in for the slice of the Stripe API the app's flow
// touches: catalog sync, customers, Checkout, and subscription reads. The
// adapter's full behavior is proven against its own mock in tally/stripe.
type stripeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	seq       int
	products  map[string]stripe.Product
	prices    map[string]*stripe.Price
	meters    []stripe.Meter
	customers map[string]*stripe.Customer
	sessions  map[string]*stripe.CheckoutSession
	forms     map[string]url.Values
	subs      map[string]*stripe.Subscription
	order     []string
}

func newStripeAPI(t *testing.T) billingAPI {
	t.Helper()
	s := &stripeAPI{t: t, products: map[string]stripe.Product{}, prices: map[string]*stripe.Price{},
		customers: map[string]*stripe.Customer{}, sessions: map[string]*stripe.CheckoutSession{},
		forms: map[string]url.Values{}, subs: map[string]*stripe.Subscription{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stripeAPI) name() tally.ProviderName { return tally.ProviderStripe }

func (s *stripeAPI) configure(cfg *Config) {
	cfg.Provider, cfg.StripeKey, cfg.StripeWebhookSecret, cfg.StripeAPIBase = "stripe", "sk_test_saas", stripeWebhookSecret, s.srv.URL
}

func (s *stripeAPI) id(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s_swap%04d", prefix, s.seq)
}

func (s *stripeAPI) lookupKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, p := range s.prices {
		out = append(out, p.LookupKey)
	}
	return out
}

func (s *stripeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.t.Errorf("stripe fake: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := r.Form
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	missing := func() {
		w.WriteHeader(http.StatusNotFound)
		reply(map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "resource_missing", "message": "No such object"}})
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/v1/prices":
		var out []stripe.Price
		for _, p := range s.prices {
			if p.Active && slices.Contains(f["lookup_keys[]"], p.LookupKey) {
				out = append(out, *p)
			}
		}
		reply(stripe.List[stripe.Price]{Data: out})
	case r.Method == http.MethodGet && path == "/v1/billing/meters":
		reply(stripe.List[stripe.Meter]{Data: s.meters})
	case r.Method == http.MethodPost && path == "/v1/billing/meters":
		m := stripe.Meter{ID: s.id("mtr"), DisplayName: f.Get("display_name"), EventName: f.Get("event_name"), Status: "active"}
		s.meters = append(s.meters, m)
		reply(m)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/products/"):
		p, ok := s.products[strings.TrimPrefix(path, "/v1/products/")]
		if !ok {
			missing()
			return
		}
		reply(p)
	case r.Method == http.MethodPost && path == "/v1/products":
		p := stripe.Product{ID: f.Get("id"), Name: f.Get("name"), Active: true}
		s.products[p.ID] = p
		reply(p)
	case r.Method == http.MethodPost && path == "/v1/prices":
		amount, _ := strconv.ParseInt(f.Get("unit_amount"), 10, 64)
		p := &stripe.Price{ID: s.id("price"), Active: true, Currency: f.Get("currency"), UnitAmount: amount,
			LookupKey: f.Get("lookup_key"), Product: f.Get("product"), Type: "one_time"}
		if iv := f.Get("recurring[interval]"); iv != "" {
			p.Type = "recurring"
			p.Recurring = &stripe.Recurring{Interval: iv, UsageType: f.Get("recurring[usage_type]"), Meter: f.Get("recurring[meter]")}
		}
		s.prices[p.ID] = p
		reply(p)
	case r.Method == http.MethodPost && path == "/v1/customers":
		c := &stripe.Customer{ID: s.id("cus"), Email: f.Get("email"), Name: f.Get("name"), Metadata: bracketed(f, "metadata")}
		s.customers[c.ID] = c
		reply(c)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/customers/"):
		c, ok := s.customers[strings.TrimPrefix(path, "/v1/customers/")]
		if !ok {
			missing()
			return
		}
		reply(c)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/v1/customers/"):
		c, ok := s.customers[strings.TrimPrefix(path, "/v1/customers/")]
		if !ok {
			missing()
			return
		}
		c.Email, c.Name = f.Get("email"), f.Get("name")
		reply(c)
	case r.Method == http.MethodPost && path == "/v1/checkout/sessions":
		cs := &stripe.CheckoutSession{ID: s.id("cs"), Status: "open", PaymentStatus: "unpaid", Mode: f.Get("mode"),
			Customer: f.Get("customer"), ClientReferenceID: f.Get("client_reference_id"), Metadata: bracketed(f, "metadata")}
		cs.URL = "https://checkout.stripe.test/c/pay/" + cs.ID
		s.sessions[cs.ID], s.forms[cs.ID] = cs, f
		s.order = append(s.order, cs.ID)
		reply(cs)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/checkout/sessions/"):
		cs, ok := s.sessions[strings.TrimPrefix(path, "/v1/checkout/sessions/")]
		if !ok {
			missing()
			return
		}
		reply(cs)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/subscriptions/"):
		sub, ok := s.subs[strings.TrimPrefix(path, "/v1/subscriptions/")]
		if !ok {
			missing()
			return
		}
		reply(sub)
	default:
		s.t.Errorf("stripe fake: unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// bracketed collects prefix[key]=value form fields.
func bracketed(f url.Values, prefix string) map[string]string {
	out := map[string]string{}
	for k, v := range f {
		if key, ok := strings.CutPrefix(k, prefix+"["); ok && strings.Count(key, "]") == 1 && strings.HasSuffix(key, "]") {
			out[strings.TrimSuffix(key, "]")] = v[0]
		}
	}
	return out
}

// pay completes the newest open session as Stripe Checkout does, and
// returns the webhook deliveries that follow.
func (s *stripeAPI) pay(t *testing.T) []delivery {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) == 0 {
		t.Fatal("stripe fake: no checkout to pay")
	}
	cs := s.sessions[s.order[len(s.order)-1]]
	f := s.forms[cs.ID]
	cs.Status, cs.PaymentStatus = "complete", "paid"
	if cs.Mode != "subscription" {
		return nil
	}
	now := time.Now()
	sub := &stripe.Subscription{ID: s.id("sub"), Customer: cs.Customer, Status: "active", Created: now.Unix(),
		StartDate: now.Unix(), Metadata: bracketed(f, "subscription_data[metadata]")}
	if te, _ := strconv.ParseInt(f.Get("subscription_data[trial_end]"), 10, 64); te > now.Unix() {
		sub.Status, sub.TrialStart, sub.TrialEnd = "trialing", now.Unix(), te
	}
	for i := 0; f.Has(fmt.Sprintf("line_items[%d][price]", i)); i++ {
		p := s.prices[f.Get(fmt.Sprintf("line_items[%d][price]", i))]
		if p == nil {
			t.Fatalf("stripe fake: checkout line %d has an unknown price", i)
		}
		q, _ := strconv.ParseInt(f.Get(fmt.Sprintf("line_items[%d][quantity]", i)), 10, 64)
		sub.Items.Data = append(sub.Items.Data, stripe.SubscriptionItem{ID: s.id("si"), Price: *p, Quantity: q,
			CurrentPeriodStart: now.Unix(), CurrentPeriodEnd: now.AddDate(0, 1, 0).Unix()})
	}
	s.subs[sub.ID], cs.Subscription = sub, sub.ID
	body, err := json.Marshal(map[string]any{
		"id": s.id("evt"), "object": "event", "type": "customer.subscription.created", "created": now.Unix(),
		"data": map[string]any{"object": map[string]string{"id": sub.ID, "object": "subscription"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return []delivery{{body: body, header: http.Header{"Stripe-Signature": {stripe.SignPayload(body, stripeWebhookSecret, now)}}}}
}

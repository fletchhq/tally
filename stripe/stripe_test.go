package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type fakeStripe struct {
	srv    *httptest.Server
	last   *http.Request
	form   url.Values
	status int
	reply  string
}

func newFake(t *testing.T) *fakeStripe {
	t.Helper()

	f := &fakeStripe{status: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.last = r
		f.form, _ = url.ParseQuery(string(b))
		w.Header().Set("Request-Id", "req_123")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.reply)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeStripe) client() *Client {
	return New("sk_test_secret", BaseURL(f.srv.URL), HTTPClient(f.srv.Client()))
}

func TestCheckoutSessionRequestAndResponse(t *testing.T) {
	f := newFake(t)
	f.reply = `{"id":"cs_1","url":"https://checkout.stripe.com/c/pay/cs_1","status":"open","payment_status":"unpaid","mode":"subscription","customer":"cus_1","metadata":{"order":"7"}}`
	s, err := f.client().CreateCheckoutSession(context.Background(), CheckoutParams{
		Mode: "subscription", SuccessURL: "https://app/ok?sid={CHECKOUT_SESSION_ID}", CancelURL: "https://app/no",
		LineItems: []LineItem{{Price: "price_1", Quantity: 2}, {Name: "Setup fee", Currency: "USD", UnitAmount: 5000, Quantity: 1}, {Name: "Plan", Currency: "usd", UnitAmount: 900, Quantity: 1, Recurring: "month"}},
		Customer:  "cus_1", CustomerEmail: "ignored@example.com", ClientReferenceID: "ord_7",
		Metadata: map[string]string{"order": "7"}, SubscriptionMetadata: map[string]string{"tenant": "t1"},
		TrialPeriodDays: 14, AllowPromotionCodes: true, AutomaticTax: true,
	}, WithIdempotencyKey("idem-1"))
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "cs_1" || s.URL == "" || s.Metadata["order"] != "7" || s.Subscription != "" {
		t.Fatalf("%+v", s)
	}
	r := f.last
	if r.Method != "POST" || r.URL.Path != "/v1/checkout/sessions" || r.Header.Get("Authorization") != "Bearer sk_test_secret" ||
		r.Header.Get("Idempotency-Key") != "idem-1" || r.Header.Get("Stripe-Version") != DefaultAPIVersion || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatalf("%v", r.Header)
	}
	want := map[string]string{
		"mode": "subscription", "success_url": "https://app/ok?sid={CHECKOUT_SESSION_ID}", "cancel_url": "https://app/no",
		"line_items[0][price]": "price_1", "line_items[0][quantity]": "2",
		"line_items[1][price_data][currency]": "usd", "line_items[1][price_data][unit_amount]": "5000", "line_items[1][price_data][product_data][name]": "Setup fee",
		"line_items[2][price_data][recurring][interval]": "month", "customer": "cus_1", "client_reference_id": "ord_7",
		"metadata[order]": "7", "subscription_data[metadata][tenant]": "t1", "subscription_data[trial_period_days]": "14",
		"allow_promotion_codes": "true", "automatic_tax[enabled]": "true",
	}
	for k, v := range want {
		if f.form.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, f.form.Get(k), v)
		}
	}
	if f.form.Get("customer_email") != "" {
		t.Error("customer_email must not be sent with customer")
	}
}

func TestCheckoutValidation(t *testing.T) {
	f := newFake(t)
	c := f.client()
	ok := CheckoutParams{Mode: "payment", SuccessURL: "https://a", LineItems: []LineItem{{Price: "p", Quantity: 1}}}
	cases := map[string]func(*CheckoutParams){
		"bad mode":        func(p *CheckoutParams) { p.Mode = "weird" },
		"no success url":  func(p *CheckoutParams) { p.SuccessURL = "" },
		"no items":        func(p *CheckoutParams) { p.LineItems = nil },
		"zero quantity":   func(p *CheckoutParams) { p.LineItems = []LineItem{{Price: "p"}} },
		"incomplete item": func(p *CheckoutParams) { p.LineItems = []LineItem{{Name: "x", Quantity: 1}} },
	}
	for name, mut := range cases {
		p := ok
		mut(&p)
		if _, err := c.CreateCheckoutSession(context.Background(), p); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if f.last != nil {
		t.Fatal("an invalid request reached Stripe")
	}
	f.reply = `{"id":"cs_setup"}`
	if _, err := c.CreateCheckoutSession(context.Background(), CheckoutParams{Mode: "setup", SuccessURL: "https://a", Customer: "cus_1"}); err != nil {
		t.Fatalf("setup mode needs no line items: %v", err)
	}
}

func TestPortalSession(t *testing.T) {
	f := newFake(t)
	f.reply = `{"id":"bps_1","url":"https://billing.stripe.com/p/session/x","customer":"cus_1","return_url":"https://app/account"}`
	s, err := f.client().CreatePortalSession(context.Background(), PortalParams{Customer: "cus_1", ReturnURL: "https://app/account", Configuration: "bpc_1", Locale: "en"})
	if err != nil || s.URL == "" || s.ID != "bps_1" {
		t.Fatalf("%+v %v", s, err)
	}
	if f.last.URL.Path != "/v1/billing_portal/sessions" || f.form.Get("customer") != "cus_1" || f.form.Get("return_url") != "https://app/account" || f.form.Get("configuration") != "bpc_1" || f.form.Get("locale") != "en" {
		t.Fatalf("%s %v", f.last.URL.Path, f.form)
	}
	if _, err := f.client().CreatePortalSession(context.Background(), PortalParams{}); err == nil {
		t.Fatal("empty customer accepted")
	}
}

func TestAPIErrors(t *testing.T) {
	f := newFake(t)
	f.status = 402
	f.reply = `{"error":{"type":"card_error","code":"card_declined","message":"Your card was declined.","param":"x"}}`
	_, err := f.client().CreatePortalSession(context.Background(), PortalParams{Customer: "cus_1"})
	var se *Error
	if !errors.As(err, &se) || se.StatusCode != 402 || se.Code != "card_declined" || se.RequestID != "req_123" || se.Retryable() {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "sk_test_secret") {
		t.Fatal("key leaked into the error")
	}
	f.status, f.reply = 503, `not json`
	_, err = f.client().CreatePortalSession(context.Background(), PortalParams{Customer: "cus_1"})
	if !errors.As(err, &se) || !se.Retryable() || se.StatusCode != 503 {
		t.Fatalf("%v", err)
	}
	if _, err := New("").CreatePortalSession(context.Background(), PortalParams{Customer: "c"}); err == nil {
		t.Fatal("empty key accepted")
	}
	if strings.Contains(fmt.Sprint(f.client()), "sk_test") || strings.Contains(fmt.Sprintf("%+v", f.client()), "sk_test") {
		t.Fatal("client prints its key")
	}
}

func TestRedirectIsRefused(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer target.Close()
	redir := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer redir.Close()
	err := New("sk_test_secret", BaseURL(redir.URL)).Do(context.Background(), "POST", "/v1/x", NewForm().Set("a", "b"), nil)
	if err == nil || hits != 0 || strings.Contains(err.Error(), "sk_test_secret") {
		t.Fatalf("err=%v hits=%d", err, hits)
	}
}

func TestIdempotencyKeys(t *testing.T) {
	a, b := NewIdempotencyKey(), NewIdempotencyKey()
	if a == b || len(a) != 36 || a[14] != '4' {
		t.Fatalf("%s %s", a, b)
	}
	first, again := IdempotencyKeyFor("order", "7"), IdempotencyKeyFor("order", "7")
	if first != again || IdempotencyKeyFor("ab", "c") == IdempotencyKeyFor("a", "bc") || IdempotencyKeyFor("x") == IdempotencyKeyFor("y") {
		t.Fatal("deterministic key properties")
	}
	if k := IdempotencyKeyFor("order", "7"); !strings.HasPrefix(k, "fl_") || len(k) != 43 {
		t.Fatal(k)
	}
}

func TestFormEncoding(t *testing.T) {
	f := NewForm().Set("a", "1").Set("flag", true).Set("n", 3).Set("big", int64(1<<40)).Set("l", []string{"x", "y"}).Set("m", map[string]string{"k": "v"}).Set("skip", nil).Set("m2", map[string]string(nil))
	got, _ := url.ParseQuery(f.Encode())
	for k, v := range map[string]string{"a": "1", "flag": "true", "n": "3", "big": "1099511627776", "l[0]": "x", "l[1]": "y", "m[k]": "v"} {
		if got.Get(k) != v {
			t.Errorf("%s = %q", k, got.Get(k))
		}
	}
	if len(got) != 7 {
		t.Fatalf("%v", got)
	}
}

const whsec = "whsec_test_secret"

var now0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func TestVerifySignature(t *testing.T) {
	payload := []byte(`{"id":"evt_1","type":"invoice.paid","data":{"object":{"id":"in_1"}}}`)
	opts := VerifyOptions{Now: func() time.Time { return now0 }}
	good := SignPayload(payload, whsec, now0)
	if err := VerifySignature(payload, good, whsec, opts); err != nil {
		t.Fatal(err)
	}
	if err := VerifySignature(payload, good, whsec, VerifyOptions{Now: func() time.Time { return now0.Add(4 * time.Minute) }}); err != nil {
		t.Fatalf("inside tolerance: %v", err)
	}
	cases := []struct {
		name    string
		payload []byte
		header  string
		secret  string
		now     time.Time
		want    error
	}{
		{"tampered", append([]byte(" "), payload...), good, whsec, now0, ErrBadSignature},
		{"wrong secret", payload, good, "whsec_other", now0, ErrBadSignature},
		{"stale", payload, good, whsec, now0.Add(6 * time.Minute), ErrStale},
		{"future", payload, good, whsec, now0.Add(-6 * time.Minute), ErrStale},
		{"empty header", payload, "", whsec, now0, ErrNoSignature},
		{"no v1", payload, "t=" + fmt.Sprint(now0.Unix()), whsec, now0, ErrNoSignature},
		{"no t", payload, "v1=abcd", whsec, now0, ErrNoSignature},
		{"bad t", payload, "t=soon,v1=abcd", whsec, now0, ErrNoSignature},
		{"non-hex v1", payload, "t=" + fmt.Sprint(now0.Unix()) + ",v1=zz", whsec, now0, ErrBadSignature},
		{"empty secret", payload, good, "", now0, ErrNoSignature},
	}
	for _, tc := range cases {
		err := VerifySignature(tc.payload, tc.header, tc.secret, VerifyOptions{Now: func() time.Time { return tc.now }})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// A new timestamp on an old signature does not verify.
	other := SignPayload(payload, whsec, now0.Add(time.Minute))
	_, sig, _ := strings.Cut(good, ",")
	forged := strings.SplitN(other, ",", 2)[0] + "," + sig
	if err := VerifySignature(payload, forged, whsec, VerifyOptions{Now: func() time.Time { return now0.Add(time.Minute) }}); !errors.Is(err, ErrBadSignature) {
		t.Errorf("timestamp swap: %v", err)
	}
	// Key rotation: any v1 may match.
	multi := "t=" + fmt.Sprint(now0.Unix()) + ",v1=deadbeef," + strings.SplitN(good, ",", 2)[1]
	if err := VerifySignature(payload, multi, whsec, opts); err != nil {
		t.Errorf("rotation: %v", err)
	}
	// Disabled tolerance for fixtures.
	if err := VerifySignature(payload, good, whsec, VerifyOptions{Tolerance: -1, Now: func() time.Time { return now0.Add(240 * time.Hour) }}); err != nil {
		t.Errorf("tolerance off: %v", err)
	}
}

func TestConstructEvent(t *testing.T) {
	payload := []byte(`{"id":"evt_1","type":"checkout.session.completed","created":1,"livemode":false,"data":{"object":{"id":"cs_1"}}}`)
	opts := VerifyOptions{Now: func() time.Time { return now0 }}
	e, err := ConstructEvent(payload, SignPayload(payload, whsec, now0), whsec, opts)
	if err != nil || e.ID != "evt_1" || e.Type != "checkout.session.completed" {
		t.Fatalf("%+v %v", e, err)
	}
	var obj struct{ ID string }
	if err := json.Unmarshal(e.Data.Object, &obj); err != nil || obj.ID != "cs_1" {
		t.Fatalf("%v %+v", err, obj)
	}
	bad := []byte(`{"data":{}}`)
	if _, err := ConstructEvent(bad, SignPayload(bad, whsec, now0), whsec, opts); err == nil {
		t.Fatal("event without id accepted")
	}
	notJSON := []byte(`nope`)
	if _, err := ConstructEvent(notJSON, SignPayload(notJSON, whsec, now0), whsec, opts); err == nil {
		t.Fatal("non-JSON accepted")
	}
}

func TestWebhookHandler(t *testing.T) {
	var got []Event
	failNext := false
	opts := VerifyOptions{Now: func() time.Time { return now0 }}
	h := Webhook(whsec, func(ctx context.Context, e Event) error {
		if failNext {
			return errors.New("db down")
		}
		got = append(got, e)
		return nil
	}, opts)
	send := func(method string, body []byte, sig string) int {
		req := httptest.NewRequest(method, "/stripe", strings.NewReader(string(body)))
		if sig != "" {
			req.Header.Set("Stripe-Signature", sig)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	payload := []byte(`{"id":"evt_9","type":"customer.subscription.deleted","data":{"object":{}}}`)
	if c := send("POST", payload, SignPayload(payload, whsec, now0)); c != 200 || len(got) != 1 || got[0].ID != "evt_9" {
		t.Fatalf("%d %v", c, got)
	}
	if c := send("POST", payload, SignPayload(payload, "whsec_wrong", now0)); c != 400 || len(got) != 1 {
		t.Fatalf("%d", c)
	}
	if c := send("POST", payload, ""); c != 400 {
		t.Fatalf("%d", c)
	}
	if c := send("GET", nil, ""); c != 405 {
		t.Fatalf("%d", c)
	}
	big := []byte(`{"id":"e","type":"t","pad":"` + strings.Repeat("a", MaxWebhookBody) + `"}`)
	if c := send("POST", big, SignPayload(big, whsec, now0)); c != 413 {
		t.Fatalf("oversized: %d", c)
	}
	failNext = true
	if c := send("POST", payload, SignPayload(payload, whsec, now0)); c != 500 {
		t.Fatalf("handler failure must be retryable: %d", c)
	}
}

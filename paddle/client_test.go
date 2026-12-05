package paddle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakePaddle struct {
	srv    *httptest.Server
	last   *http.Request
	body   map[string]any
	status int
	reply  string
}

func newFake(t *testing.T) *fakePaddle {
	t.Helper()
	f := &fakePaddle{status: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.last, f.body = r, nil
		_ = json.Unmarshal(b, &f.body)
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.reply)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePaddle) client() *Client {
	return New("pdl_secret_key", BaseURL(f.srv.URL), HTTPClient(f.srv.Client()))
}

func TestClientRedactsKey(t *testing.T) {
	c := New("pdl_live_supersecret")
	for _, s := range []string{c.String(), fmt.Sprint(c), fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c)} {
		if strings.Contains(s, "supersecret") {
			t.Fatalf("key leaked in %q", s)
		}
	}
}

func TestBaseURLs(t *testing.T) {
	if New("k").baseURL != DefaultBaseURL || New("k", Sandbox()).baseURL != SandboxBaseURL || New("k", BaseURL("http://x/")).baseURL != "http://x" {
		t.Fatal("base URL options")
	}
}

func TestRequestShape(t *testing.T) {
	f := newFake(t)
	f.reply = `{"data":{"id":"ctm_1","email":"a@x.test","custom_data":{"k":"v"}},"meta":{"request_id":"r1"}}`
	c, err := f.client().CreateCustomer(context.Background(), CustomerParams{Email: "a@x.test", Name: "Ada", CustomData: CustomData{"k": "v"}})
	if err != nil || c.ID != "ctm_1" || c.CustomData["k"] != "v" {
		t.Fatalf("%+v %v", c, err)
	}
	r := f.last
	if r.Method != "POST" || r.URL.Path != "/customers" || r.Header.Get("Authorization") != "Bearer pdl_secret_key" ||
		r.Header.Get("Content-Type") != "application/json" || f.body["email"] != "a@x.test" {
		t.Fatalf("%s %s %v %v", r.Method, r.URL.Path, r.Header, f.body)
	}
	if _, ok := f.body["locale"]; ok {
		t.Fatal("an empty field was sent")
	}
}

func TestAPIErrors(t *testing.T) {
	f := newFake(t)
	f.status = 429
	f.reply = `{"error":{"type":"request_error","code":"too_many_requests","detail":"slow down"},"meta":{"request_id":"req_9"}}`
	_, err := f.client().GetCustomer(context.Background(), "ctm_1")
	var pe *Error
	if !errors.As(err, &pe) || pe.StatusCode != 429 || pe.Code != "too_many_requests" || pe.RequestID != "req_9" || !pe.Retryable() {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "slow down") || strings.Contains(err.Error(), "pdl_secret_key") {
		t.Fatalf("error text %q", err)
	}
	f.status, f.reply = 404, `{"error":{"type":"request_error","code":"not_found","detail":"gone"}}`
	_, err = f.client().GetCustomer(context.Background(), "ctm_1")
	if !errors.As(err, &pe) || pe.Retryable() {
		t.Fatalf("404 must not be retryable: %v", err)
	}
	f.status, f.reply = 503, `oops`
	if _, err = f.client().GetCustomer(context.Background(), "ctm_1"); !errors.As(err, &pe) || !pe.Retryable() {
		t.Fatalf("503 with a non-JSON body: %v", err)
	}
}

func TestRedirectsRefused(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the redirect target was contacted")
	}))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	c := New("pdl_secret_key", BaseURL(src.URL))
	if _, err := c.GetCustomer(context.Background(), "ctm_1"); err == nil || strings.Contains(err.Error(), "pdl_secret_key") {
		t.Fatalf("redirect: %v", err)
	}
}

func TestIDsAreEscaped(t *testing.T) {
	f := newFake(t)
	c := f.client()
	ctx := context.Background()
	for _, id := range []string{"", "..", "../customers", "a/b", "a?b", "a#b", "a%2fb"} {
		if _, err := c.GetSubscription(ctx, id); err == nil {
			t.Errorf("ID %q accepted", id)
		}
		if _, err := c.GetTransaction(ctx, id); err == nil {
			t.Errorf("ID %q accepted for a transaction", id)
		}
	}
	if f.last != nil {
		t.Fatal("an invalid ID reached Paddle")
	}
}

func TestNoKey(t *testing.T) {
	if _, err := New("").GetCustomer(context.Background(), "ctm_1"); err == nil {
		t.Fatal("a client without a key sent a request")
	}
}

func TestTransactionNeedsItems(t *testing.T) {
	f := newFake(t)
	if _, err := f.client().CreateTransaction(context.Background(), TransactionParams{}); err == nil || f.last != nil {
		t.Fatalf("empty transaction: %v", err)
	}
}

func TestMinorAndCustomData(t *testing.T) {
	var v struct {
		A, B, C Minor
		D       CustomData
	}
	if err := json.Unmarshal([]byte(`{"A":"1500","B":250,"C":null,"D":[1]}`), &v); err != nil || v.A != 1500 || v.B != 250 || v.C != 0 || v.D != nil {
		t.Fatalf("%+v %v", v, err)
	}
	if err := json.Unmarshal([]byte(`{"A":"12.5"}`), &v); err == nil {
		t.Fatal("a fractional amount was accepted")
	}
	b, _ := json.Marshal(Minor(42))
	if string(b) != `"42"` {
		t.Fatalf("Minor marshals as %s", b)
	}
}

func TestSubscriptionUpdateBody(t *testing.T) {
	f := newFake(t)
	f.reply = `{"data":{"id":"sub_1"}}`
	if _, err := f.client().UpdateSubscription(context.Background(), "sub_1", SubscriptionUpdate{ClearScheduledChange: true}); err != nil {
		t.Fatal(err)
	}
	if v, ok := f.body["scheduled_change"]; !ok || v != nil || len(f.body) != 1 || f.last.Method != "PATCH" {
		t.Fatalf("%s %v", f.last.Method, f.body)
	}
	if _, err := f.client().UpdateSubscription(context.Background(), "sub_1", SubscriptionUpdate{
		Items: []SubscriptionItemParams{{PriceID: "pri_1", Quantity: 2}}, ProrationBillingMode: FullImmediately,
	}); err != nil {
		t.Fatal(err)
	}
	if f.body["proration_billing_mode"] != "full_immediately" || f.body["items"].([]any)[0].(map[string]any)["price_id"] != "pri_1" {
		t.Fatalf("%v", f.body)
	}
	if _, ok := f.body["scheduled_change"]; ok {
		t.Fatal("scheduled_change sent without being asked")
	}
}

func TestListSubscriptionsAsksForEveryStatus(t *testing.T) {
	f := newFake(t)
	f.reply = `{"data":[],"meta":{"pagination":{"has_more":false}}}`
	if _, _, err := f.client().ListSubscriptions(context.Background(), ListSubscriptionsParams{}); err != nil {
		t.Fatal(err)
	}
	if got := f.last.URL.Query().Get("status"); !strings.Contains(got, "canceled") || !strings.Contains(got, "trialing") {
		t.Fatalf("status = %q", got)
	}
}

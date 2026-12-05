package paddle

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"
)

var t0 = time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC)

func nowAt(t time.Time) VerifyOptions { return VerifyOptions{Now: func() time.Time { return t }} }

const sampleEvent = `{"event_id":"evt_01","event_type":"subscription.updated","occurred_at":"2027-01-05T16:00:00Z","notification_id":"ntf_01","data":{"id":"sub_01"}}`

func TestVerifySignature(t *testing.T) {
	body := []byte(sampleEvent)
	good := SignPayload(body, "secret", t0)
	if good != tallytest.PaddleSignature(body, "secret", t0) {
		t.Fatalf("SignPayload differs from the tallytest signer: %s", good)
	}
	other := SignPayload(body, "other", t0)
	h1 := func(h string) string { return h[strings.Index(h, "h1="):] }
	cases := []struct {
		name    string
		payload []byte
		header  string
		secret  string
		opts    VerifyOptions
		want    error
	}{
		{"valid", body, good, "secret", nowAt(t0), nil},
		{"valid inside the window", body, good, "secret", nowAt(t0.Add(4 * time.Minute)), nil},
		{"valid ahead of the clock", body, good, "secret", nowAt(t0.Add(-4 * time.Minute)), nil},
		{"expired", body, good, "secret", nowAt(t0.Add(6 * time.Minute)), ErrStale},
		{"from the future", body, good, "secret", nowAt(t0.Add(-6 * time.Minute)), ErrStale},
		{"custom tolerance", body, good, "secret", VerifyOptions{Tolerance: time.Hour, Now: func() time.Time { return t0.Add(30 * time.Minute) }}, nil},
		{"tolerance disabled", body, good, "secret", VerifyOptions{Tolerance: -1, Now: func() time.Time { return t0.Add(48 * time.Hour) }}, nil},
		{"tampered body", append([]byte(sampleEvent), ' '), good, "secret", nowAt(t0), ErrBadSignature},
		{"wrong secret", body, other, "secret", nowAt(t0), ErrBadSignature},
		{"missing header", body, "", "secret", nowAt(t0), ErrNoSignature},
		{"no h1", body, "ts=1", "secret", nowAt(t0), ErrNoSignature},
		{"no ts", body, h1(good), "secret", nowAt(t0), ErrNoSignature},
		{"bad ts", body, "ts=abc;" + h1(good), "secret", nowAt(t0), ErrNoSignature},
		{"stripe style header", body, "t=1,v1=ab", "secret", nowAt(t0), ErrNoSignature},
		{"empty secret", body, good, "", nowAt(t0), ErrNoSignature},
		{"non-hex h1", body, "ts=" + good[3:13] + ";h1=zz", "secret", nowAt(t0), ErrBadSignature},
		{"rotation: second h1 matches", body, other + ";" + h1(good), "secret", nowAt(t0), nil},
		{"rotation: none match", body, other + ";h1=00", "secret", nowAt(t0), ErrBadSignature},
		{"timestamp swapped", body, "ts=" + "1798819200" + ";" + h1(good), "secret", VerifyOptions{Tolerance: -1}, ErrBadSignature},
	}
	for _, c := range cases {
		if got := VerifySignature(c.payload, c.header, c.secret, c.opts); !errors.Is(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if err := VerifySignature(body, good, "secret"); !errors.Is(err, ErrStale) {
		t.Errorf("real clock on a 2027 signature: %v", err)
	}
}

func TestConstructEvent(t *testing.T) {
	body := []byte(sampleEvent)
	e, err := ConstructEvent(body, SignPayload(body, "s", t0), "s", nowAt(t0))
	if err != nil || e.EventID != "evt_01" || e.EventType != "subscription.updated" || e.NotificationID != "ntf_01" || !e.OccurredAt.Equal(t0) || !strings.Contains(string(e.Data), "sub_01") {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := ConstructEvent(body, SignPayload(body, "x", t0), "s", nowAt(t0)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("wrong secret: %v", err)
	}
	empty := []byte(`{"data":{}}`)
	if _, err := ConstructEvent(empty, SignPayload(empty, "s", t0), "s", nowAt(t0)); err == nil {
		t.Fatal("an event without an ID or a type was accepted")
	}
	junk := []byte(`not json`)
	if _, err := ConstructEvent(junk, SignPayload(junk, "s", t0), "s", nowAt(t0)); err == nil {
		t.Fatal("junk was accepted")
	}
}

func serve(h http.Handler, method string, body string, header string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/hooks/paddle", strings.NewReader(body))
	if header != "" {
		r.Header.Set("Paddle-Signature", header)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWebhookHandler(t *testing.T) {
	var got []Event
	failing := false
	h := Webhook("s", func(_ context.Context, e Event) error {
		got = append(got, e)
		if failing {
			return errors.New("boom")
		}
		return nil
	}, nowAt(t0))
	sig := SignPayload([]byte(sampleEvent), "s", t0)

	if w := serve(h, "POST", sampleEvent, sig); w.Code != 200 || len(got) != 1 || got[0].EventID != "evt_01" {
		t.Fatalf("valid: %d %v", w.Code, got)
	}
	if w := serve(h, "POST", sampleEvent, ""); w.Code != 400 {
		t.Fatalf("missing signature: %d", w.Code)
	}
	if w := serve(h, "POST", sampleEvent+" ", sig); w.Code != 400 {
		t.Fatalf("tampered: %d", w.Code)
	}
	if w := serve(h, "POST", sampleEvent, SignPayload([]byte(sampleEvent), "s", t0.Add(-time.Hour))); w.Code != 400 {
		t.Fatalf("expired: %d", w.Code)
	}
	if w := serve(h, "GET", "", ""); w.Code != 405 || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET: %d", w.Code)
	}
	if len(got) != 1 {
		t.Fatalf("handler ran for a rejected request: %d calls", len(got))
	}
	failing = true
	if w := serve(h, "POST", sampleEvent, sig); w.Code != 500 {
		t.Fatalf("handler error: %d", w.Code)
	}
	huge := strings.Repeat("x", MaxWebhookBody+1)
	if w := serve(h, "POST", huge, SignPayload([]byte(huge), "s", t0)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", w.Code)
	}
}

func TestDecode(t *testing.T) {
	p := NewProvider(New("k"), "s", WithVerifyOptions(nowAt(t0)))
	cases := []struct {
		typ  string
		want tally.ObjectType
		as   string
	}{
		{"subscription.created", tally.ObjectSubscription, "subscription.created"},
		{"subscription.past_due", tally.ObjectSubscription, "subscription.past_due"},
		{"transaction.completed", tally.ObjectInvoice, "transaction.completed"},
		{"transaction.payment_failed", tally.ObjectInvoice, tally.EventInvoicePaymentFailed},
		{"customer.updated", tally.ObjectCustomer, "customer.updated"},
		{"adjustment.created", tally.ObjectOther, "adjustment.created"},
		{"payout.created", tally.ObjectOther, "payout.created"},
	}
	for _, c := range cases {
		body := paddleEventBody("evt_1", c.typ, c.want, "obj_1")
		e, err := p.Webhook().Decode(http.Header{"Paddle-Signature": {SignPayload(body, "s", t0)}}, body)
		if err != nil || e.ObjectType != c.want || e.Type != c.as || e.ID != "evt_1" || e.ObjectID != "obj_1" || !e.Created.Equal(t0) {
			t.Errorf("%s: %+v, %v", c.typ, e, err)
		}
	}
	for name, h := range map[string]http.Header{"none": {}, "stripe header": {"Stripe-Signature": {"t=1,v1=00"}}} {
		if _, err := p.Webhook().Decode(h, []byte(sampleEvent)); !errors.Is(err, tally.ErrBadSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
	body := []byte(`{"event_id":"e","event_type":"subscription.updated","data":"oops"}`)
	if _, err := p.Webhook().Decode(http.Header{"Paddle-Signature": {SignPayload(body, "s", t0)}}, body); err == nil || errors.Is(err, tally.ErrBadSignature) {
		t.Errorf("a signed event with bad data: %v", err)
	}
}

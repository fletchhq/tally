// Package tallytest is tally's test kit: a settable clock, an in-memory
// Store, a FakeProvider that implements every capability, signed webhook
// requests, and the contract suites every provider and store runs. It uses
// only the standard library.
package tallytest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/tally"
)

// Clock is a settable clock. Pass Clock.Now to tally.WithClock.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a clock set to t.
func NewClock(t time.Time) *Clock { return &Clock{now: t.UTC()} }

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set moves the clock to t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Billable is a plain tally.Billable and tally.BillingLocaler for tests.
type Billable struct {
	Ref      tally.BillableRef
	Email    string
	Name     string
	Locale   string
	TimeZone *time.Location
}

// BillableRef implements tally.Billable.
func (b Billable) BillableRef() tally.BillableRef { return b.Ref }

// BillingEmail implements tally.Billable.
func (b Billable) BillingEmail() string { return b.Email }

// BillingName implements tally.Billable.
func (b Billable) BillingName() string { return b.Name }

// BillingLocale implements tally.BillingLocaler.
func (b Billable) BillingLocale() string { return b.Locale }

// BillingTimeZone implements tally.BillingLocaler.
func (b Billable) BillingTimeZone() *time.Location { return b.TimeZone }

// Billables is a tally.Resolver over a fixed set, for tally.Kind.
type Billables struct {
	mu sync.Mutex
	m  map[tally.BillableRef]Billable
}

// Add registers billables.
func (bs *Billables) Add(b ...Billable) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if bs.m == nil {
		bs.m = map[tally.BillableRef]Billable{}
	}
	for _, x := range b {
		bs.m[x.Ref] = x
	}
}

// Resolve implements tally.Resolver.
func (bs *Billables) Resolve(_ context.Context, ref tally.BillableRef) (tally.Billable, error) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b, ok := bs.m[ref]
	if !ok {
		return nil, tally.ErrNotFound
	}
	return b, nil
}

// StripeSignature returns a Stripe-Signature header value for payload: the
// "t=<unix>,v1=<hex HMAC-SHA256 of t.payload>" scheme.
func StripeSignature(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(payload)
	return "t=" + ts + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

// PaddleSignature returns a Paddle-Signature header value for payload: the
// "ts=<unix>;h1=<hex HMAC-SHA256 of ts:payload>" scheme.
func PaddleSignature(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + ":"))
	m.Write(payload)
	return "ts=" + ts + ";h1=" + hex.EncodeToString(m.Sum(nil))
}

// SignedRequest builds a POST /webhook request carrying payload, signed the
// way provider signs deliveries at time at: Stripe-Signature for Stripe and
// the fake provider, Paddle-Signature for Paddle.
func SignedRequest(provider tally.ProviderName, secret string, payload []byte, at time.Time) *http.Request {
	r, _ := http.NewRequest(http.MethodPost, "/webhook", strings.NewReader(string(payload)))
	r.Header.Set("Content-Type", "application/json")
	switch provider {
	case tally.ProviderPaddle:
		r.Header.Set("Paddle-Signature", PaddleSignature(payload, secret, at))
	default:
		r.Header.Set("Stripe-Signature", StripeSignature(payload, secret, at))
	}
	return r
}

// verifyStripeSignature checks a Stripe-Signature header within tolerance.
func verifyStripeSignature(payload []byte, header, secret string, now time.Time, tolerance time.Duration) bool {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 || secret == "" {
		return false
	}
	if d := now.Sub(time.Unix(sec, 0)); d > tolerance || d < -tolerance {
		return false
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(payload)
	want := m.Sum(nil)
	for _, s := range sigs {
		if got, err := hex.DecodeString(s); err == nil && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}

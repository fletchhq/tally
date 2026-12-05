package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultTolerance is how far a webhook's timestamp may be from now.
const DefaultTolerance = 5 * time.Minute

var (
	// ErrNoSignature means the Stripe-Signature header is missing or malformed.
	ErrNoSignature = errors.New("stripe: missing or malformed Stripe-Signature")
	// ErrBadSignature means no signature matched the payload.
	ErrBadSignature = errors.New("stripe: signature mismatch")
	// ErrStale means the timestamp is outside the tolerance window.
	ErrStale = errors.New("stripe: timestamp outside tolerance")
)

// VerifyOptions tune VerifySignature.
type VerifyOptions struct {
	// Tolerance defaults to DefaultTolerance. A negative value disables the
	// check; do that only in tests.
	Tolerance time.Duration
	// Now overrides the clock for tests.
	Now func() time.Time
}

// VerifySignature checks a Stripe-Signature header against the raw request
// body with the endpoint's signing secret ("whsec_..."): the timestamp must
// be within the tolerance, and at least one v1 signature must equal the
// HMAC-SHA256 of "<timestamp>.<payload>". Comparison is constant time. Pass
// the exact bytes received, not re-encoded JSON.
func VerifySignature(payload []byte, header, secret string, opts ...VerifyOptions) error {
	var o VerifyOptions
	if len(opts) > 0 {
		o = opts[0]
	}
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
		return ErrNoSignature
	}
	tol := o.Tolerance
	if tol == 0 {
		tol = DefaultTolerance
	}
	if tol > 0 {
		now := time.Now
		if o.Now != nil {
			now = o.Now
		}
		if d := now().Sub(time.Unix(sec, 0)); d > tol || d < -tol {
			return ErrStale
		}
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(payload)
	want := m.Sum(nil)
	ok := false
	for _, s := range sigs {
		if got, err := hex.DecodeString(s); err == nil && hmac.Equal(got, want) {
			ok = true
		}
	}
	if !ok {
		return ErrBadSignature
	}
	return nil
}

// SignPayload returns a Stripe-Signature header value for payload, for tests
// and local tooling.
func SignPayload(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(payload)
	return "t=" + ts + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

// Event is a Stripe webhook event. Data.Object is the raw object; decode it
// into the type for Event.Type.
type Event struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	APIVersion string    `json:"api_version"`
	Created    int64     `json:"created"`
	Livemode   bool      `json:"livemode"`
	Data       EventData `json:"data"`
}

// EventData holds the event's object.
type EventData struct {
	Object json.RawMessage `json:"object"`
}

// ConstructEvent verifies the signature and decodes the event.
func ConstructEvent(payload []byte, header, secret string, opts ...VerifyOptions) (Event, error) {
	if err := VerifySignature(payload, header, secret, opts...); err != nil {
		return Event{}, err
	}
	var e Event
	if err := json.Unmarshal(payload, &e); err != nil {
		return Event{}, err
	}
	if e.ID == "" || e.Type == "" {
		return Event{}, errors.New("stripe: event has no id or type")
	}
	return e, nil
}

// MaxWebhookBody caps the body Webhook reads.
const MaxWebhookBody = 1 << 20

// Webhook returns a handler for a Stripe webhook endpoint. It reads the raw
// body (413 over MaxWebhookBody), verifies the signature (400 on failure),
// and calls fn. fn's error becomes a 500 so Stripe retries; Stripe may send
// an event more than once, so fn must be idempotent on Event.ID.
func Webhook(secret string, fn func(ctx context.Context, e Event) error, opts ...VerifyOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWebhookBody))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		e, err := ConstructEvent(body, r.Header.Get("Stripe-Signature"), secret, opts...)
		if err != nil {
			http.Error(w, "invalid signature", http.StatusBadRequest)
			return
		}
		if err := fn(r.Context(), e); err != nil {
			http.Error(w, "handler failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

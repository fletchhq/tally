package paddle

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
	// ErrNoSignature means the Paddle-Signature header is missing or malformed.
	ErrNoSignature = errors.New("paddle: missing or malformed Paddle-Signature")
	// ErrBadSignature means no signature matched the payload.
	ErrBadSignature = errors.New("paddle: signature mismatch")
	// ErrStale means the timestamp is outside the tolerance window.
	ErrStale = errors.New("paddle: timestamp outside tolerance")
)

// VerifyOptions tune VerifySignature.
type VerifyOptions struct {
	// Tolerance defaults to DefaultTolerance. A negative value disables the
	// check; do that only in tests.
	Tolerance time.Duration
	// Now overrides the clock for tests.
	Now func() time.Time
}

// VerifySignature checks a Paddle-Signature header ("ts=<unix>;h1=<hex>")
// against the raw request body with the notification destination's secret
// key: the timestamp must be within the tolerance, and at least one h1 must
// equal the HMAC-SHA256 of "<ts>:<payload>". Paddle sends several h1 values
// while a secret rotates. Comparison is constant time. Pass the exact bytes
// received, not re-encoded JSON.
func VerifySignature(payload []byte, header, secret string, opts ...VerifyOptions) error {
	var o VerifyOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "ts":
			ts = v
		case "h1":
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
	m.Write([]byte(ts + ":"))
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

// SignPayload returns a Paddle-Signature header value for payload, for tests
// and local tooling.
func SignPayload(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + ":"))
	m.Write(payload)
	return "ts=" + ts + ";h1=" + hex.EncodeToString(m.Sum(nil))
}

// Event is a Paddle Billing notification. Data is the raw entity; decode it
// into the type for Event.EventType.
type Event struct {
	EventID        string          `json:"event_id"`
	EventType      string          `json:"event_type"`
	OccurredAt     time.Time       `json:"occurred_at"`
	NotificationID string          `json:"notification_id"`
	Data           json.RawMessage `json:"data"`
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
	if e.EventID == "" || e.EventType == "" {
		return Event{}, errors.New("paddle: event has no event_id or event_type")
	}
	return e, nil
}

// MaxWebhookBody caps the body Webhook reads.
const MaxWebhookBody = 1 << 20

// Webhook returns a handler for a Paddle notification endpoint. It reads the
// raw body (413 over MaxWebhookBody), verifies the signature (400 on
// failure), and calls fn. fn's error becomes a 500 so Paddle retries; Paddle
// may send an event more than once, so fn must be idempotent on
// Event.EventID.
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
		e, err := ConstructEvent(body, r.Header.Get("Paddle-Signature"), secret, opts...)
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

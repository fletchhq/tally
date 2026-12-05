// Package stripe is a small pure-Go Stripe helper: Checkout and Billing
// Portal sessions, webhook signature verification with a replay window, and
// idempotency keys. It talks to the REST API over net/http and depends only
// on the standard library. It is not a full SDK; for other endpoints use
// Client.Do.
package stripe

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the Stripe API root.
const DefaultBaseURL = "https://api.stripe.com"

// DefaultAPIVersion is the Stripe-Version header sent unless overridden.
const DefaultAPIVersion = "2025-11-17.clover"

// Client calls the Stripe API with one secret key.
type Client struct {
	key     string
	baseURL string
	version string
	http    *http.Client
}

// Option configures a Client.
type Option func(*Client)

// BaseURL overrides the API root, for tests.
func BaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

// APIVersion pins the Stripe-Version header.
func APIVersion(v string) Option { return func(c *Client) { c.version = v } }

// HTTPClient sets the client used for requests. The Client uses a copy that
// refuses redirects, so the secret key is never replayed to another host.
func HTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a Client for a secret or restricted key. It does no I/O.
func New(secretKey string, opts ...Option) *Client {
	c := &Client{key: secretKey, baseURL: DefaultBaseURL, version: DefaultAPIVersion}
	for _, o := range opts {
		o(c)
	}
	hc := c.http
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	cp := *hc
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("stripe: redirect refused") }
	c.http = &cp
	return c
}

// String hides the key, so a Client logged by mistake leaks nothing.
func (c *Client) String() string { return "stripe.Client{key: [redacted]}" }

// Error is an error response from Stripe.
type Error struct {
	StatusCode int    `json:"-"`
	RequestID  string `json:"-"`
	Type       string `json:"type"`
	Code       string `json:"code"`
	Param      string `json:"param"`
	Message    string `json:"message"`
}

func (e *Error) Error() string {
	s := fmt.Sprintf("stripe: %d %s", e.StatusCode, e.Type)
	if e.Code != "" {
		s += " (" + e.Code + ")"
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Retryable reports whether the same request, with the same idempotency key,
// may be tried again: rate limits and server errors.
func (e *Error) Retryable() bool { return e.StatusCode == 429 || e.StatusCode >= 500 }

// RequestOption adjusts one request.
type RequestOption func(*http.Request)

// WithIdempotencyKey sets the Idempotency-Key header. Stripe returns the
// first result for a repeated key, so a retried request cannot double-charge.
func WithIdempotencyKey(key string) RequestOption {
	return func(r *http.Request) { r.Header.Set("Idempotency-Key", key) }
}

// WithStripeAccount makes the request on a connected account.
func WithStripeAccount(id string) RequestOption {
	return func(r *http.Request) { r.Header.Set("Stripe-Account", id) }
}

// NewIdempotencyKey returns a random key.
func NewIdempotencyKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("stripe: no randomness: " + err.Error())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// IdempotencyKeyFor returns a deterministic key from parts, such as an order
// ID and an action. The same parts always give the same key, so a request
// retried after a crash reuses it. Parts are length-prefixed, so ("ab","c")
// and ("a","bc") differ.
func IdempotencyKeyFor(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return "fl_" + hex.EncodeToString(h.Sum(nil))[:40]
}

// Form is a Stripe request body built from nested values. Keys are written as
// a[b][0][c]=v.
type Form struct{ v url.Values }

// NewForm returns an empty Form.
func NewForm() *Form { return &Form{v: url.Values{}} }

// Set adds a value at the key path.
func (f *Form) Set(key string, value any) *Form {
	switch x := value.(type) {
	case nil:
	case string:
		f.v.Set(key, x)
	case bool:
		f.v.Set(key, strconv.FormatBool(x))
	case int:
		f.v.Set(key, strconv.Itoa(x))
	case int64:
		f.v.Set(key, strconv.FormatInt(x, 10))
	case []string:
		for i, s := range x {
			f.v.Set(key+"["+strconv.Itoa(i)+"]", s)
		}
	case map[string]string:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			f.v.Set(key+"["+k+"]", x[k])
		}
	default:
		f.v.Set(key, fmt.Sprint(x))
	}
	return f
}

// Encode returns the form body.
func (f *Form) Encode() string { return f.v.Encode() }

// Do sends a request and decodes a 2xx JSON answer into out (which may be
// nil). A non-2xx answer is returned as *Error. body may be nil for GET.
func (c *Client) Do(ctx context.Context, method, path string, body *Form, out any, opts ...RequestOption) error {
	if c.key == "" {
		return errors.New("stripe: secret key is not configured")
	}
	var rd io.Reader
	if body != nil {
		rd = strings.NewReader(body.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Stripe-Version", c.version)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "fletch-billing-stripe")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, o := range opts {
		o(req)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("stripe: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var env struct {
			Error Error `json:"error"`
		}
		_ = json.Unmarshal(b, &env)
		e := env.Error
		e.StatusCode, e.RequestID = resp.StatusCode, resp.Header.Get("Request-Id")
		return &e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("stripe: decode %s: %w", path, err)
	}
	return nil
}

// LineItem is one Checkout line: either an existing Price, or ad-hoc price
// data.
type LineItem struct {
	// Price is a Stripe price ID ("price_..."). When set, the rest is ignored.
	Price    string
	Quantity int64
	// Name, Currency and UnitAmount (in the currency's smallest unit) describe
	// an ad-hoc one-time price.
	Name       string
	Currency   string
	UnitAmount int64
	// Recurring interval ("month", "year", ...) makes the ad-hoc price recurring.
	Recurring string
	// Metered marks a Price that bills usage: Stripe takes no quantity for
	// it, so Quantity is not sent.
	Metered bool
	// CustomAmount, with Name and Currency, lets the customer choose the
	// amount (pay what you want). CreateCheckoutSession creates the price
	// first, since Checkout's ad-hoc prices cannot take a custom amount.
	CustomAmount *CustomUnitAmount
}

// CheckoutParams creates a Checkout Session.
type CheckoutParams struct {
	// Mode is "payment", "subscription" or "setup". Required.
	Mode       string
	SuccessURL string
	CancelURL  string
	LineItems  []LineItem
	// Customer is an existing customer ID; otherwise CustomerEmail may
	// prefill the email.
	Customer          string
	CustomerEmail     string
	ClientReferenceID string
	Metadata          map[string]string
	// SubscriptionMetadata is copied onto the created subscription.
	SubscriptionMetadata map[string]string
	TrialPeriodDays      int
	AllowPromotionCodes  bool
	AutomaticTax         bool
	// TaxIDCollection lets the customer enter a tax ID.
	TaxIDCollection bool
	// PaymentMethodCollection is "always" or "if_required".
	PaymentMethodCollection string
	// Locale is the Checkout page's language, such as "auto" or "fr".
	Locale string
	// Discounts apply coupons or promotion codes; Stripe refuses them
	// together with AllowPromotionCodes.
	Discounts []Discount
	// TrialEnd ends the subscription's trial at this Unix time, in place of
	// TrialPeriodDays.
	TrialEnd int64
}

// CheckoutSession is the part of a Checkout Session apps need.
type CheckoutSession struct {
	ID                string            `json:"id"`
	URL               string            `json:"url"`
	Status            string            `json:"status"`
	PaymentStatus     string            `json:"payment_status"`
	Mode              string            `json:"mode"`
	Customer          string            `json:"customer"`
	Subscription      string            `json:"subscription"`
	ClientReferenceID string            `json:"client_reference_id"`
	Metadata          map[string]string `json:"metadata"`
}

func (p CheckoutParams) form() (*Form, error) {
	switch p.Mode {
	case "payment", "subscription", "setup":
	default:
		return nil, fmt.Errorf("stripe: checkout mode %q must be payment, subscription or setup", p.Mode)
	}
	if p.SuccessURL == "" {
		return nil, errors.New("stripe: checkout needs a success URL")
	}
	if p.Mode != "setup" && len(p.LineItems) == 0 {
		return nil, errors.New("stripe: checkout needs at least one line item")
	}
	f := NewForm().Set("mode", p.Mode).Set("success_url", p.SuccessURL)
	if p.CancelURL != "" {
		f.Set("cancel_url", p.CancelURL)
	}
	for i, li := range p.LineItems {
		k := "line_items[" + strconv.Itoa(i) + "]"
		if li.Metered {
			if li.Price == "" {
				return nil, fmt.Errorf("stripe: metered line item %d needs a Price", i)
			}
			f.Set(k+"[price]", li.Price)
			continue
		}
		if li.Quantity <= 0 {
			return nil, fmt.Errorf("stripe: line item %d needs a positive quantity", i)
		}
		f.Set(k+"[quantity]", li.Quantity)
		if li.Price != "" {
			f.Set(k+"[price]", li.Price)
			continue
		}
		if li.Name == "" || li.Currency == "" || li.UnitAmount <= 0 {
			return nil, fmt.Errorf("stripe: line item %d needs a Price or a Name, Currency and UnitAmount", i)
		}
		f.Set(k+"[price_data][currency]", strings.ToLower(li.Currency)).
			Set(k+"[price_data][unit_amount]", li.UnitAmount).
			Set(k+"[price_data][product_data][name]", li.Name)
		if li.Recurring != "" {
			f.Set(k+"[price_data][recurring][interval]", li.Recurring)
		}
	}
	if p.Customer != "" {
		f.Set("customer", p.Customer)
	} else if p.CustomerEmail != "" {
		f.Set("customer_email", p.CustomerEmail)
	}
	if p.ClientReferenceID != "" {
		f.Set("client_reference_id", p.ClientReferenceID)
	}
	f.Set("metadata", p.Metadata).Set("subscription_data[metadata]", p.SubscriptionMetadata)
	if p.TrialPeriodDays > 0 {
		f.Set("subscription_data[trial_period_days]", p.TrialPeriodDays)
	}
	if p.AllowPromotionCodes {
		f.Set("allow_promotion_codes", true)
	}
	if p.AutomaticTax {
		f.Set("automatic_tax[enabled]", true)
	}
	if p.TaxIDCollection {
		f.Set("tax_id_collection[enabled]", true)
		if p.Customer != "" {
			f.Set("customer_update[name]", "auto")
		}
	}
	if p.PaymentMethodCollection != "" {
		f.Set("payment_method_collection", p.PaymentMethodCollection)
	}
	if p.Locale != "" {
		f.Set("locale", p.Locale)
	}
	if len(p.Discounts) > 0 && p.AllowPromotionCodes {
		return nil, errors.New("stripe: checkout takes Discounts or AllowPromotionCodes, not both")
	}
	discountsForm(f, p.Discounts)
	if p.TrialEnd > 0 {
		f.Set("subscription_data[trial_end]", p.TrialEnd)
	}
	return f, nil
}

// CreateCheckoutSession creates a Checkout Session. Pass WithIdempotencyKey
// so a retry cannot create a second session.
func (c *Client) CreateCheckoutSession(ctx context.Context, p CheckoutParams, opts ...RequestOption) (*CheckoutSession, error) {
	check := p
	check.LineItems = append([]LineItem(nil), p.LineItems...)
	var custom []int
	for i, li := range check.LineItems {
		if li.CustomAmount != nil && li.Price == "" {
			if li.Name == "" || li.Currency == "" {
				return nil, fmt.Errorf("stripe: custom-amount line item %d needs a Name and a Currency", i)
			}
			check.LineItems[i].Price = "price_pending"
			custom = append(custom, i)
		}
	}
	if _, err := check.form(); err != nil {
		return nil, err
	}
	for _, i := range custom {
		li := check.LineItems[i]
		pr, err := c.CreatePrice(ctx, PriceParams{ProductName: li.Name, Currency: li.Currency, CustomUnitAmount: li.CustomAmount})
		if err != nil {
			return nil, err
		}
		check.LineItems[i].Price = pr.ID
	}
	f, err := check.form()
	if err != nil {
		return nil, err
	}
	var out CheckoutSession
	if err := c.Do(ctx, http.MethodPost, "/v1/checkout/sessions", f, &out, opts...); err != nil {
		return nil, err
	}
	return &out, nil
}

// PortalParams creates a Billing Portal session.
type PortalParams struct {
	// Customer is the Stripe customer ID. Required.
	Customer  string
	ReturnURL string
	// Configuration is a portal configuration ID; empty uses the default.
	Configuration string
	Locale        string
}

// PortalSession is a Billing Portal session.
type PortalSession struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Customer  string `json:"customer"`
	ReturnURL string `json:"return_url"`
}

// CreatePortalSession creates a Billing Portal session where a customer
// manages their subscription and payment methods.
func (c *Client) CreatePortalSession(ctx context.Context, p PortalParams, opts ...RequestOption) (*PortalSession, error) {
	if p.Customer == "" {
		return nil, errors.New("stripe: portal needs a customer ID")
	}
	f := NewForm().Set("customer", p.Customer)
	if p.ReturnURL != "" {
		f.Set("return_url", p.ReturnURL)
	}
	if p.Configuration != "" {
		f.Set("configuration", p.Configuration)
	}
	if p.Locale != "" {
		f.Set("locale", p.Locale)
	}
	var out PortalSession
	if err := c.Do(ctx, http.MethodPost, "/v1/billing_portal/sessions", f, &out, opts...); err != nil {
		return nil, err
	}
	return &out, nil
}

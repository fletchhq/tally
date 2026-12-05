// Package paddle is a pure-Go Paddle Billing (v2) driver for tally. Paddle
// is the merchant of record: it collects and remits sales tax and VAT, so
// invoices carry tax totals and hosted PDFs. The package talks JSON over
// net/http and depends only on the standard library and tally.
package paddle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The Paddle API roots.
const (
	DefaultBaseURL = "https://api.paddle.com"
	SandboxBaseURL = "https://sandbox-api.paddle.com"
)

// Client calls the Paddle Billing API with one API key.
type Client struct {
	key     string
	baseURL string
	http    *http.Client
}

// Option configures a Client.
type Option func(*Client)

// BaseURL overrides the API root, for tests.
func BaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

// Sandbox points the Client at Paddle's sandbox.
func Sandbox() Option { return func(c *Client) { c.baseURL = SandboxBaseURL } }

// HTTPClient sets the client used for requests. The Client uses a copy that
// refuses redirects, so the API key is never replayed to another host.
func HTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a Client for an API key. It does no I/O.
func New(apiKey string, opts ...Option) *Client {
	c := &Client{key: apiKey, baseURL: DefaultBaseURL}
	for _, o := range opts {
		o(c)
	}
	hc := c.http
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	cp := *hc
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("paddle: redirect refused") }
	c.http = &cp
	return c
}

// String hides the key, so a Client logged by mistake leaks nothing.
func (c *Client) String() string { return "paddle.Client{key: [redacted]}" }

// Error is an error response from Paddle.
type Error struct {
	StatusCode int    `json:"-"`
	RequestID  string `json:"-"`
	Type       string `json:"type"`
	Code       string `json:"code"`
	Detail     string `json:"detail"`
}

func (e *Error) Error() string {
	s := fmt.Sprintf("paddle: %d %s", e.StatusCode, e.Type)
	if e.Code != "" {
		s += " (" + e.Code + ")"
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

// Retryable reports whether the same request may be tried again: rate limits
// and server errors.
func (e *Error) Retryable() bool { return e.StatusCode == 429 || e.StatusCode >= 500 }

// Pagination is the cursor state of a list response.
type Pagination struct {
	PerPage int  `json:"per_page"`
	HasMore bool `json:"has_more"`
}

type envelope struct {
	Data json.RawMessage `json:"data"`
	Meta struct {
		RequestID  string     `json:"request_id"`
		Pagination Pagination `json:"pagination"`
	} `json:"meta"`
	Error *Error `json:"error"`
}

func (c *Client) send(ctx context.Context, method, path string, query url.Values, body any) (*envelope, error) {
	if c.key == "" {
		return nil, errors.New("paddle: API key is not configured")
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	full := c.baseURL + path
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "fletch-billing-paddle")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("paddle: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var env envelope
	if resp.StatusCode/100 != 2 {
		_ = json.Unmarshal(b, &env)
		e := env.Error
		if e == nil {
			e = &Error{}
		}
		e.StatusCode, e.RequestID = resp.StatusCode, env.Meta.RequestID
		return nil, e
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("paddle: decode %s: %w", path, err)
	}
	return &env, nil
}

// Do sends a JSON request and decodes the "data" of a 2xx answer into out
// (which may be nil). A non-2xx answer is returned as *Error.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	env, err := c.send(ctx, method, path, query, body)
	if err != nil || out == nil {
		return err
	}
	if len(env.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("paddle: decode %s: %w", path, err)
	}
	return nil
}

// page decodes one page of a list into out and reports whether more follow.
func (c *Client) page(ctx context.Context, path string, query url.Values, out any) (bool, error) {
	env, err := c.send(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return false, fmt.Errorf("paddle: decode %s: %w", path, err)
	}
	return env.Meta.Pagination.HasMore, nil
}

// escape makes an ID safe as one path segment.
func escape(id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\?#%") {
		return "", fmt.Errorf("paddle: invalid ID %q", id)
	}
	return url.PathEscape(id), nil
}

func idPath(prefix, id string, suffix ...string) (string, error) {
	e, err := escape(id)
	if err != nil {
		return "", err
	}
	return prefix + "/" + e + strings.Join(append([]string{""}, suffix...), "/"), nil
}

// Minor is an amount in a currency's smallest unit. Paddle sends it as a
// string.
type Minor int64

// UnmarshalJSON reads a numeric string or a number.
func (m *Minor) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*m = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("paddle: amount %q: %w", s, err)
	}
	*m = Minor(n)
	return nil
}

// MarshalJSON writes the string form Paddle expects.
func (m Minor) MarshalJSON() ([]byte, error) { return json.Marshal(strconv.FormatInt(int64(m), 10)) }

// CustomData is Paddle's free-form custom_data, kept as strings.
type CustomData map[string]string

// UnmarshalJSON accepts any JSON scalar as a value and skips nested ones.
func (d *CustomData) UnmarshalJSON(b []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		*d = nil
		return nil
	}
	out := make(CustomData, len(raw))
	for k, v := range raw {
		switch x := v.(type) {
		case string:
			out[k] = x
		case float64:
			out[k] = strconv.FormatFloat(x, 'f', -1, 64)
		case bool:
			out[k] = strconv.FormatBool(x)
		}
	}
	*d = out
	return nil
}

// Period is a start and an end.
type Period struct {
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
}

// Cycle is a billing cycle or a trial length.
type Cycle struct {
	Interval  string `json:"interval"`
	Frequency int    `json:"frequency"`
}

// UnitPrice is an amount with its currency.
type UnitPrice struct {
	Amount       Minor  `json:"amount"`
	CurrencyCode string `json:"currency_code"`
}

// Customer is a Paddle customer.
type Customer struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Email      string     `json:"email"`
	Locale     string     `json:"locale"`
	Status     string     `json:"status"`
	CustomData CustomData `json:"custom_data"`
	CreatedAt  time.Time  `json:"created_at"`
}

// CustomerParams creates or updates a customer.
type CustomerParams struct {
	Name       string     `json:"name,omitempty"`
	Email      string     `json:"email,omitempty"`
	Locale     string     `json:"locale,omitempty"`
	CustomData CustomData `json:"custom_data,omitempty"`
}

// CreateCustomer creates a customer. Paddle answers 409 when the email is
// taken; see ConflictingCustomer.
func (c *Client) CreateCustomer(ctx context.Context, p CustomerParams) (*Customer, error) {
	var out Customer
	if err := c.Do(ctx, http.MethodPost, "/customers", nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetCustomer fetches a customer.
func (c *Client) GetCustomer(ctx context.Context, id string) (*Customer, error) {
	path, err := idPath("/customers", id)
	if err != nil {
		return nil, err
	}
	var out Customer
	if err := c.Do(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateCustomer changes a customer's name, email, locale or custom data.
func (c *Client) UpdateCustomer(ctx context.Context, id string, p CustomerParams) (*Customer, error) {
	path, err := idPath("/customers", id)
	if err != nil {
		return nil, err
	}
	var out Customer
	if err := c.Do(ctx, http.MethodPatch, path, nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListCustomers finds customers by email (all when email is empty).
func (c *Client) ListCustomers(ctx context.Context, email string) ([]Customer, error) {
	var out []Customer
	after := ""
	for {
		q := url.Values{"per_page": {"200"}}
		if email != "" {
			q.Set("email", email)
		}
		if after != "" {
			q.Set("after", after)
		}
		var pg []Customer
		more, err := c.page(ctx, "/customers", q, &pg)
		if err != nil {
			return nil, err
		}
		out = append(out, pg...)
		if !more || len(pg) == 0 {
			return out, nil
		}
		after = pg[len(pg)-1].ID
	}
}

// PaymentMethod is a customer's saved payment method.
type PaymentMethod struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Card *struct {
		Type        string `json:"type"`
		Last4       string `json:"last4"`
		ExpiryMonth int    `json:"expiry_month"`
		ExpiryYear  int    `json:"expiry_year"`
	} `json:"card"`
	SavedAt time.Time `json:"saved_at"`
}

// ListPaymentMethods lists a customer's saved payment methods, newest
// first.
func (c *Client) ListPaymentMethods(ctx context.Context, customer string) ([]PaymentMethod, error) {
	path, err := idPath("/customers", customer, "payment-methods")
	if err != nil {
		return nil, err
	}
	var out []PaymentMethod
	if _, err := c.page(ctx, path, url.Values{"per_page": {"50"}, "order_by": {"saved_at[DESC]"}}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// PortalSession is a customer portal session: hosted payment method and
// subscription management.
type PortalSession struct {
	ID   string `json:"id"`
	URLs struct {
		General struct {
			Overview string `json:"overview"`
		} `json:"general"`
		Subscriptions []struct {
			ID                        string `json:"id"`
			CancelSubscription        string `json:"cancel_subscription"`
			UpdateSubscriptionPayment string `json:"update_subscription_payment_method"`
		} `json:"subscriptions"`
	} `json:"urls"`
}

// CreatePortalSession creates a customer portal session. subscriptionIDs
// adds deep links for those subscriptions.
func (c *Client) CreatePortalSession(ctx context.Context, customer string, subscriptionIDs ...string) (*PortalSession, error) {
	path, err := idPath("/customers", customer, "portal-sessions")
	if err != nil {
		return nil, err
	}
	var body any
	if len(subscriptionIDs) > 0 {
		body = map[string]any{"subscription_ids": subscriptionIDs}
	} else {
		body = map[string]any{}
	}
	var out PortalSession
	if err := c.Do(ctx, http.MethodPost, path, nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Totals are the money totals of a transaction, a line, or a preview. Paddle
// is the merchant of record: Tax is collected and remitted by Paddle, and
// GrandTotal is what the customer pays.
type Totals struct {
	Subtotal     Minor  `json:"subtotal"`
	Discount     Minor  `json:"discount"`
	Tax          Minor  `json:"tax"`
	Total        Minor  `json:"total"`
	Credit       Minor  `json:"credit"`
	Balance      Minor  `json:"balance"`
	GrandTotal   Minor  `json:"grand_total"`
	Fee          Minor  `json:"fee"`
	Earnings     Minor  `json:"earnings"`
	CurrencyCode string `json:"currency_code"`
}

// TaxRateUsed is one tax rate applied to a transaction.
type TaxRateUsed struct {
	TaxRate string `json:"tax_rate"`
	Totals  Totals `json:"totals"`
}

// TransactionLine is one line of a transaction.
type TransactionLine struct {
	ID        string `json:"id"`
	PriceID   string `json:"price_id"`
	Quantity  int64  `json:"quantity"`
	TaxRate   string `json:"tax_rate"`
	Totals    Totals `json:"totals"`
	Proration *struct {
		Rate          string `json:"rate"`
		BillingPeriod Period `json:"billing_period"`
	} `json:"proration"`
	Product struct {
		Name string `json:"name"`
	} `json:"product"`
}

// TransactionDetails is the priced breakdown of a transaction.
type TransactionDetails struct {
	Totals       Totals            `json:"totals"`
	TaxRatesUsed []TaxRateUsed     `json:"tax_rates_used"`
	LineItems    []TransactionLine `json:"line_items"`
}

// Payment is one payment attempt on a transaction.
type Payment struct {
	ID     string `json:"payment_attempt_id"`
	Status string `json:"status"`
	Amount Minor  `json:"amount"`
}

// Transaction is a Paddle transaction: a checkout, a one-off charge, or a
// subscription invoice.
type Transaction struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	CustomerID     string `json:"customer_id"`
	SubscriptionID string `json:"subscription_id"`
	InvoiceID      string `json:"invoice_id"`
	InvoiceNumber  string `json:"invoice_number"`
	CurrencyCode   string `json:"currency_code"`
	CollectionMode string `json:"collection_mode"`
	Origin         string `json:"origin"`
	Checkout       *struct {
		URL string `json:"url"`
	} `json:"checkout"`
	Details       TransactionDetails `json:"details"`
	Payments      []Payment          `json:"payments"`
	BillingPeriod *Period            `json:"billing_period"`
	Items         []struct {
		PriceID  string `json:"price_id"`
		Quantity int64  `json:"quantity"`
	} `json:"items"`
	CustomData CustomData `json:"custom_data"`
	CreatedAt  time.Time  `json:"created_at"`
	BilledAt   time.Time  `json:"billed_at"`
}

// CheckoutURL returns the hosted checkout URL, or "".
func (t *Transaction) CheckoutURL() string {
	if t.Checkout == nil {
		return ""
	}
	return t.Checkout.URL
}

// NonCatalogPrice is an ad-hoc price in a transaction item.
type NonCatalogPrice struct {
	Description  string    `json:"description"`
	Name         string    `json:"name,omitempty"`
	UnitPrice    UnitPrice `json:"unit_price"`
	BillingCycle *Cycle    `json:"billing_cycle,omitempty"`
	Product      struct {
		Name        string `json:"name"`
		TaxCategory string `json:"tax_category"`
	} `json:"product"`
	CustomData CustomData `json:"custom_data,omitempty"`
}

// TransactionItem is one item of a transaction: a catalog price ID or an
// ad-hoc price.
type TransactionItem struct {
	PriceID  string           `json:"price_id,omitempty"`
	Price    *NonCatalogPrice `json:"price,omitempty"`
	Quantity int64            `json:"quantity"`
}

// TransactionParams creates a transaction.
type TransactionParams struct {
	Items          []TransactionItem `json:"items"`
	CustomerID     string            `json:"customer_id,omitempty"`
	CurrencyCode   string            `json:"currency_code,omitempty"`
	CollectionMode string            `json:"collection_mode,omitempty"`
	DiscountID     string            `json:"discount_id,omitempty"`
	CustomData     CustomData        `json:"custom_data,omitempty"`
	// Checkout makes the transaction a hosted checkout: Paddle does not
	// charge a saved payment method, the customer pays on the page at URL.
	Checkout *CheckoutSettings `json:"checkout,omitempty"`
}

// CheckoutSettings configures a transaction's hosted checkout.
type CheckoutSettings struct {
	// URL is the page on an approved domain that hosts Paddle.js.
	URL string `json:"url,omitempty"`
}

// CreateTransaction creates a transaction. With automatic collection and a
// customer who has a saved payment method Paddle charges it; otherwise the
// transaction carries a hosted checkout URL.
func (c *Client) CreateTransaction(ctx context.Context, p TransactionParams) (*Transaction, error) {
	if len(p.Items) == 0 {
		return nil, errors.New("paddle: a transaction needs at least one item")
	}
	var out Transaction
	if err := c.Do(ctx, http.MethodPost, "/transactions", nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTransaction fetches a transaction.
func (c *Client) GetTransaction(ctx context.Context, id string) (*Transaction, error) {
	path, err := idPath("/transactions", id)
	if err != nil {
		return nil, err
	}
	var out Transaction
	if err := c.Do(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTransactionsParams filters ListTransactions.
type ListTransactionsParams struct {
	CustomerID     string
	SubscriptionID string
	Limit          int
	After          string
}

// ListTransactions lists transactions, newest first, one page.
func (c *Client) ListTransactions(ctx context.Context, p ListTransactionsParams) ([]Transaction, error) {
	q := url.Values{"order_by": {"id[DESC]"}}
	if p.CustomerID != "" {
		q.Set("customer_id", p.CustomerID)
	}
	if p.SubscriptionID != "" {
		q.Set("subscription_id", p.SubscriptionID)
	}
	if p.Limit > 0 {
		q.Set("per_page", strconv.Itoa(min(p.Limit, 200)))
	}
	if p.After != "" {
		q.Set("after", p.After)
	}
	var out []Transaction
	if _, err := c.page(ctx, "/transactions", q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetTransactionInvoice returns the temporary URL of a transaction's
// invoice PDF.
func (c *Client) GetTransactionInvoice(ctx context.Context, id string) (string, error) {
	path, err := idPath("/transactions", id, "invoice")
	if err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := c.Do(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// ScheduledChange is a change Paddle will make to a subscription.
type ScheduledChange struct {
	Action      string    `json:"action"`
	EffectiveAt time.Time `json:"effective_at"`
	ResumeAt    time.Time `json:"resume_at"`
}

// Price is a Paddle price.
type Price struct {
	ID           string     `json:"id"`
	ProductID    string     `json:"product_id"`
	Description  string     `json:"description"`
	Status       string     `json:"status"`
	UnitPrice    UnitPrice  `json:"unit_price"`
	BillingCycle *Cycle     `json:"billing_cycle"`
	TrialPeriod  *Cycle     `json:"trial_period"`
	TaxMode      string     `json:"tax_mode"`
	CustomData   CustomData `json:"custom_data"`
}

// SubscriptionItem is one price on a subscription.
type SubscriptionItem struct {
	Status       string    `json:"status"`
	Quantity     int64     `json:"quantity"`
	Recurring    bool      `json:"recurring"`
	TrialDates   *Period   `json:"trial_dates"`
	Price        Price     `json:"price"`
	NextBilledAt time.Time `json:"next_billed_at"`
}

// Subscription is a Paddle subscription.
type Subscription struct {
	ID                   string             `json:"id"`
	Status               string             `json:"status"`
	CustomerID           string             `json:"customer_id"`
	CurrencyCode         string             `json:"currency_code"`
	CollectionMode       string             `json:"collection_mode"`
	CreatedAt            time.Time          `json:"created_at"`
	StartedAt            time.Time          `json:"started_at"`
	NextBilledAt         time.Time          `json:"next_billed_at"`
	PausedAt             time.Time          `json:"paused_at"`
	CanceledAt           time.Time          `json:"canceled_at"`
	CurrentBillingPeriod *Period            `json:"current_billing_period"`
	BillingCycle         *Cycle             `json:"billing_cycle"`
	ScheduledChange      *ScheduledChange   `json:"scheduled_change"`
	Items                []SubscriptionItem `json:"items"`
	CustomData           CustomData         `json:"custom_data"`
	ManagementURLs       struct {
		UpdatePaymentMethod string `json:"update_payment_method"`
		Cancel              string `json:"cancel"`
	} `json:"management_urls"`
	NextTransaction *TransactionPreview `json:"next_transaction"`
}

// GetSubscription fetches a subscription. include may name "next_transaction"
// and "recurring_transaction_details".
func (c *Client) GetSubscription(ctx context.Context, id string, include ...string) (*Subscription, error) {
	path, err := idPath("/subscriptions", id)
	if err != nil {
		return nil, err
	}
	var q url.Values
	if len(include) > 0 {
		q = url.Values{"include": {strings.Join(include, ",")}}
	}
	var out Subscription
	if err := c.Do(ctx, http.MethodGet, path, q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSubscriptionsParams filters ListSubscriptions.
type ListSubscriptionsParams struct {
	CustomerID string
	Statuses   []string
	Limit      int
	After      string
}

// ListSubscriptions lists one page of subscriptions. With no Statuses it
// asks for every status, canceled included.
func (c *Client) ListSubscriptions(ctx context.Context, p ListSubscriptionsParams) ([]Subscription, bool, error) {
	q := url.Values{}
	st := p.Statuses
	if len(st) == 0 {
		st = []string{"active", "trialing", "past_due", "paused", "canceled"}
	}
	q.Set("status", strings.Join(st, ","))
	if p.CustomerID != "" {
		q.Set("customer_id", p.CustomerID)
	}
	if p.Limit > 0 {
		q.Set("per_page", strconv.Itoa(min(p.Limit, 200)))
	}
	if p.After != "" {
		q.Set("after", p.After)
	}
	var out []Subscription
	more, err := c.page(ctx, "/subscriptions", q, &out)
	return out, more, err
}

// Proration modes for SubscriptionUpdate.ProrationBillingMode.
const (
	ProratedImmediately       = "prorated_immediately"
	ProratedNextBillingPeriod = "prorated_next_billing_period"
	FullImmediately           = "full_immediately"
	FullNextBillingPeriod     = "full_next_billing_period"
	DoNotBill                 = "do_not_bill"
)

// SubscriptionItemParams is one item of a subscription update. Paddle
// replaces the whole item list, so send every item to keep.
type SubscriptionItemParams struct {
	PriceID  string `json:"price_id"`
	Quantity int64  `json:"quantity"`
}

// SubscriptionUpdate changes a subscription.
type SubscriptionUpdate struct {
	Items                []SubscriptionItemParams
	ProrationBillingMode string
	CustomData           CustomData
	// NextBilledAt moves the next billing date; on a trialing subscription
	// it moves the end of the trial.
	NextBilledAt time.Time
	// ClearScheduledChange removes a scheduled cancel or pause.
	ClearScheduledChange bool
}

// MarshalJSON sends only what is set.
func (u SubscriptionUpdate) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	if u.Items != nil {
		m["items"] = u.Items
	}
	if u.ProrationBillingMode != "" {
		m["proration_billing_mode"] = u.ProrationBillingMode
	}
	if len(u.CustomData) > 0 {
		m["custom_data"] = u.CustomData
	}
	if !u.NextBilledAt.IsZero() {
		m["next_billed_at"] = u.NextBilledAt.UTC().Format(time.RFC3339)
	}
	if u.ClearScheduledChange {
		m["scheduled_change"] = nil
	}
	return json.Marshal(m)
}

// UpdateSubscription changes a subscription's items, quantity, proration
// mode, custom data, next billing date or scheduled change.
func (c *Client) UpdateSubscription(ctx context.Context, id string, u SubscriptionUpdate) (*Subscription, error) {
	path, err := idPath("/subscriptions", id)
	if err != nil {
		return nil, err
	}
	var out Subscription
	if err := c.Do(ctx, http.MethodPatch, path, nil, u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TransactionPreview is a computed transaction that Paddle has not created.
type TransactionPreview struct {
	CurrencyCode  string             `json:"currency_code"`
	BillingPeriod *Period            `json:"billing_period"`
	Details       TransactionDetails `json:"details"`
}

// UpdateSummary says what an update credits and charges.
type UpdateSummary struct {
	Credit UpdateAmount `json:"credit"`
	Charge UpdateAmount `json:"charge"`
	Result struct {
		Action       string `json:"action"`
		Amount       Minor  `json:"amount"`
		CurrencyCode string `json:"currency_code"`
	} `json:"result"`
}

// UpdateAmount is an amount in a currency.
type UpdateAmount struct {
	Amount       Minor  `json:"amount"`
	CurrencyCode string `json:"currency_code"`
}

// SubscriptionPreview is the outcome of a subscription update, computed.
type SubscriptionPreview struct {
	ImmediateTransaction *TransactionPreview `json:"immediate_transaction"`
	NextTransaction      *TransactionPreview `json:"next_transaction"`
	UpdateSummary        *UpdateSummary      `json:"update_summary"`
	CurrencyCode         string              `json:"currency_code"`
}

// PreviewUpdateSubscription computes an update without applying it.
func (c *Client) PreviewUpdateSubscription(ctx context.Context, id string, u SubscriptionUpdate) (*SubscriptionPreview, error) {
	path, err := idPath("/subscriptions", id, "preview")
	if err != nil {
		return nil, err
	}
	var out SubscriptionPreview
	if err := c.Do(ctx, http.MethodPatch, path, nil, u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// When a cancel, pause or resume takes effect.
const (
	Immediately       = "immediately"
	NextBillingPeriod = "next_billing_period"
)

// CancelSubscription cancels a subscription, immediately or at the end of
// the billing period.
func (c *Client) CancelSubscription(ctx context.Context, id, effectiveFrom string) (*Subscription, error) {
	return c.act(ctx, id, "cancel", map[string]any{"effective_from": effectiveFrom})
}

// PauseSubscription pauses a subscription, optionally until resumeAt.
func (c *Client) PauseSubscription(ctx context.Context, id, effectiveFrom string, resumeAt time.Time) (*Subscription, error) {
	body := map[string]any{"effective_from": effectiveFrom}
	if !resumeAt.IsZero() {
		body["resume_at"] = resumeAt.UTC().Format(time.RFC3339)
	}
	return c.act(ctx, id, "pause", body)
}

// ResumeSubscription resumes a paused subscription now.
func (c *Client) ResumeSubscription(ctx context.Context, id string) (*Subscription, error) {
	return c.act(ctx, id, "resume", map[string]any{"effective_from": Immediately})
}

func (c *Client) act(ctx context.Context, id, action string, body any) (*Subscription, error) {
	path, err := idPath("/subscriptions", id, action)
	if err != nil {
		return nil, err
	}
	var out Subscription
	if err := c.Do(ctx, http.MethodPost, path, nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPaymentMethodUpdateTransaction returns the transaction whose checkout
// URL lets the customer replace the payment method of a subscription, on
// Paddle's hosted page.
func (c *Client) GetPaymentMethodUpdateTransaction(ctx context.Context, id string) (*Transaction, error) {
	path, err := idPath("/subscriptions", id, "update-payment-method-transaction")
	if err != nil {
		return nil, err
	}
	var out Transaction
	if err := c.Do(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AdjustmentItem is one adjusted transaction line.
type AdjustmentItem struct {
	ItemID string `json:"item_id"`
	Type   string `json:"type"`
	Amount Minor  `json:"amount"`
	Totals Totals `json:"totals"`
}

// Adjustment is a refund or credit against a transaction.
type Adjustment struct {
	ID             string           `json:"id"`
	Action         string           `json:"action"`
	Type           string           `json:"type"`
	TransactionID  string           `json:"transaction_id"`
	SubscriptionID string           `json:"subscription_id"`
	CustomerID     string           `json:"customer_id"`
	Reason         string           `json:"reason"`
	Status         string           `json:"status"`
	CurrencyCode   string           `json:"currency_code"`
	Items          []AdjustmentItem `json:"items"`
	Totals         Totals           `json:"totals"`
	CreatedAt      time.Time        `json:"created_at"`
}

// AdjustmentItemParams adjusts one transaction line. Amount is the pre-tax
// amount of a partial adjustment.
type AdjustmentItemParams struct {
	ItemID string `json:"item_id"`
	Type   string `json:"type"`
	Amount Minor  `json:"amount,omitempty"`
}

// AdjustmentParams creates an adjustment.
type AdjustmentParams struct {
	Action        string                 `json:"action"`
	TransactionID string                 `json:"transaction_id"`
	Reason        string                 `json:"reason"`
	Type          string                 `json:"type"`
	Items         []AdjustmentItemParams `json:"items,omitempty"`
}

// CreateAdjustment creates an adjustment; Action "refund" refunds.
func (c *Client) CreateAdjustment(ctx context.Context, p AdjustmentParams) (*Adjustment, error) {
	var out Adjustment
	if err := c.Do(ctx, http.MethodPost, "/adjustments", nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAdjustments lists a transaction's adjustments.
func (c *Client) ListAdjustments(ctx context.Context, transactionID string) ([]Adjustment, error) {
	if _, err := escape(transactionID); err != nil {
		return nil, err
	}
	var out []Adjustment
	if _, err := c.page(ctx, "/adjustments", url.Values{"transaction_id": {transactionID}, "per_page": {"200"}}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Product is a Paddle product.
type Product struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	TaxCategory string     `json:"tax_category"`
	Status      string     `json:"status"`
	CustomData  CustomData `json:"custom_data"`
}

// ProductParams creates a product.
type ProductParams struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	TaxCategory string     `json:"tax_category"`
	CustomData  CustomData `json:"custom_data,omitempty"`
}

// CreateProduct creates a product. TaxCategory defaults to "standard".
func (c *Client) CreateProduct(ctx context.Context, p ProductParams) (*Product, error) {
	if p.TaxCategory == "" {
		p.TaxCategory = "standard"
	}
	var out Product
	if err := c.Do(ctx, http.MethodPost, "/products", nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListProducts lists active products.
func (c *Client) ListProducts(ctx context.Context) ([]Product, error) {
	var out []Product
	after := ""
	for {
		q := url.Values{"per_page": {"200"}, "status": {"active"}}
		if after != "" {
			q.Set("after", after)
		}
		var pg []Product
		more, err := c.page(ctx, "/products", q, &pg)
		if err != nil {
			return nil, err
		}
		out = append(out, pg...)
		if !more || len(pg) == 0 {
			return out, nil
		}
		after = pg[len(pg)-1].ID
	}
}

// PriceParams creates a price.
type PriceParams struct {
	ProductID    string     `json:"product_id"`
	Description  string     `json:"description"`
	UnitPrice    UnitPrice  `json:"unit_price"`
	BillingCycle *Cycle     `json:"billing_cycle,omitempty"`
	TrialPeriod  *Cycle     `json:"trial_period,omitempty"`
	TaxMode      string     `json:"tax_mode,omitempty"`
	CustomData   CustomData `json:"custom_data,omitempty"`
}

// CreatePrice creates a price.
func (c *Client) CreatePrice(ctx context.Context, p PriceParams) (*Price, error) {
	var out Price
	if err := c.Do(ctx, http.MethodPost, "/prices", nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListPrices lists active prices.
func (c *Client) ListPrices(ctx context.Context) ([]Price, error) {
	var out []Price
	after := ""
	for {
		q := url.Values{"per_page": {"200"}, "status": {"active"}}
		if after != "" {
			q.Set("after", after)
		}
		var pg []Price
		more, err := c.page(ctx, "/prices", q, &pg)
		if err != nil {
			return nil, err
		}
		out = append(out, pg...)
		if !more || len(pg) == 0 {
			return out, nil
		}
		after = pg[len(pg)-1].ID
	}
}

// PriceUpdate changes a price. Paddle prices are immutable apart from
// these fields.
type PriceUpdate struct {
	Description string     `json:"description,omitempty"`
	Status      string     `json:"status,omitempty"`
	CustomData  CustomData `json:"custom_data,omitempty"`
}

// UpdatePrice updates a price, such as archiving it with Status "archived".
func (c *Client) UpdatePrice(ctx context.Context, id string, u PriceUpdate) (*Price, error) {
	path, err := idPath("/prices", id)
	if err != nil {
		return nil, err
	}
	var out Price
	if err := c.Do(ctx, http.MethodPatch, path, nil, u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

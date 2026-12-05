package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Expandable is a field Stripe returns as an ID, or as the object when the
// request expands it.
type Expandable[T any] struct {
	ID     string
	Object *T
}

// UnmarshalJSON reads an ID string or an object with an "id".
func (e *Expandable[T]) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) == 0 || string(b) == "null":
		*e = Expandable[T]{}
		return nil
	case b[0] == '"':
		e.Object = nil
		return json.Unmarshal(b, &e.ID)
	}
	var id struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &id); err != nil {
		return err
	}
	e.ID, e.Object = id.ID, new(T)
	return json.Unmarshal(b, e.Object)
}

// MarshalJSON writes the object when present, otherwise the ID or null.
func (e Expandable[T]) MarshalJSON() ([]byte, error) {
	switch {
	case e.Object != nil:
		return json.Marshal(e.Object)
	case e.ID == "":
		return []byte("null"), nil
	}
	return json.Marshal(e.ID)
}

// List is a page of a Stripe list.
type List[T any] struct {
	Data    []T    `json:"data"`
	HasMore bool   `json:"has_more"`
	URL     string `json:"url,omitempty"`
}

// Address is a postal address.
type Address struct {
	Line1      string `json:"line1,omitempty"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city,omitempty"`
	State      string `json:"state,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Country    string `json:"country,omitempty"`
}

// Card is a card payment method's details.
type Card struct {
	Brand    string `json:"brand"`
	Last4    string `json:"last4"`
	ExpMonth int    `json:"exp_month"`
	ExpYear  int    `json:"exp_year"`
}

// PaymentMethod is a stored payment method.
type PaymentMethod struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Card *Card  `json:"card,omitempty"`
}

// InvoiceSettings are a customer's invoice defaults.
type InvoiceSettings struct {
	DefaultPaymentMethod Expandable[PaymentMethod] `json:"default_payment_method"`
}

// Customer is a Stripe customer.
type Customer struct {
	ID              string            `json:"id"`
	Email           string            `json:"email"`
	Name            string            `json:"name"`
	Address         *Address          `json:"address,omitempty"`
	Metadata        map[string]string `json:"metadata"`
	InvoiceSettings InvoiceSettings   `json:"invoice_settings"`
	Created         int64             `json:"created"`
}

// CustomerParams creates or updates a customer. Empty fields are not sent.
type CustomerParams struct {
	Email            string
	Name             string
	Address          *Address
	PreferredLocales []string
	Metadata         map[string]string
}

func (p CustomerParams) form() *Form {
	f := NewForm()
	if p.Email != "" {
		f.Set("email", p.Email)
	}
	if p.Name != "" {
		f.Set("name", p.Name)
	}
	if a := p.Address; a != nil {
		f.Set("address[line1]", a.Line1).Set("address[city]", a.City).Set("address[country]", a.Country)
		if a.Line2 != "" {
			f.Set("address[line2]", a.Line2)
		}
		if a.State != "" {
			f.Set("address[state]", a.State)
		}
		if a.PostalCode != "" {
			f.Set("address[postal_code]", a.PostalCode)
		}
	}
	f.Set("preferred_locales", p.PreferredLocales).Set("metadata", p.Metadata)
	return f
}

func expandQuery(expand []string) string {
	if len(expand) == 0 {
		return ""
	}
	v := url.Values{}
	for _, e := range expand {
		v.Add("expand[]", e)
	}
	return "?" + v.Encode()
}

func addExpand(f *Form, expand []string) {
	for i, e := range expand {
		f.Set("expand["+strconv.Itoa(i)+"]", e)
	}
}

func get[T any](ctx context.Context, c *Client, path string, opts ...RequestOption) (*T, error) {
	var out T
	if err := c.Do(ctx, http.MethodGet, path, nil, &out, opts...); err != nil {
		return nil, err
	}
	return &out, nil
}

func post[T any](ctx context.Context, c *Client, path string, f *Form, opts ...RequestOption) (*T, error) {
	var out T
	if err := c.Do(ctx, http.MethodPost, path, f, &out, opts...); err != nil {
		return nil, err
	}
	return &out, nil
}

func needID(kind, id string) error {
	if id == "" || strings.ContainsAny(id, "/?#") {
		return errors.New("stripe: invalid " + kind + " ID " + strconv.Quote(id))
	}
	return nil
}

// CreateCustomer creates a customer.
func (c *Client) CreateCustomer(ctx context.Context, p CustomerParams, opts ...RequestOption) (*Customer, error) {
	return post[Customer](ctx, c, "/v1/customers", p.form(), opts...)
}

// GetCustomer fetches a customer; expand names fields to expand, such as
// "invoice_settings.default_payment_method".
func (c *Client) GetCustomer(ctx context.Context, id string, expand ...string) (*Customer, error) {
	if err := needID("customer", id); err != nil {
		return nil, err
	}
	return get[Customer](ctx, c, "/v1/customers/"+id+expandQuery(expand))
}

// UpdateCustomer updates a customer.
func (c *Client) UpdateCustomer(ctx context.Context, id string, p CustomerParams, opts ...RequestOption) (*Customer, error) {
	if err := needID("customer", id); err != nil {
		return nil, err
	}
	return post[Customer](ctx, c, "/v1/customers/"+id, p.form(), opts...)
}

// TaxID is a customer tax ID.
type TaxID struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Value    string `json:"value"`
	Country  string `json:"country"`
	Customer string `json:"customer"`
}

// CreateTaxID adds a tax ID, such as type "eu_vat", to a customer.
func (c *Client) CreateTaxID(ctx context.Context, customer, typ, value string, opts ...RequestOption) (*TaxID, error) {
	if err := needID("customer", customer); err != nil {
		return nil, err
	}
	return post[TaxID](ctx, c, "/v1/customers/"+customer+"/tax_ids", NewForm().Set("type", typ).Set("value", value), opts...)
}

// ListTaxIDs lists a customer's tax IDs.
func (c *Client) ListTaxIDs(ctx context.Context, customer string) (*List[TaxID], error) {
	if err := needID("customer", customer); err != nil {
		return nil, err
	}
	return get[List[TaxID]](ctx, c, "/v1/customers/"+customer+"/tax_ids")
}

// Product is a Stripe product.
type Product struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Active   bool              `json:"active"`
	Metadata map[string]string `json:"metadata"`
}

// ProductParams creates a product. ID is optional; Stripe accepts your own.
type ProductParams struct {
	ID          string
	Name        string
	Description string
	Metadata    map[string]string
}

// CreateProduct creates a product.
func (c *Client) CreateProduct(ctx context.Context, p ProductParams, opts ...RequestOption) (*Product, error) {
	f := NewForm().Set("name", p.Name).Set("metadata", p.Metadata)
	if p.ID != "" {
		f.Set("id", p.ID)
	}
	if p.Description != "" {
		f.Set("description", p.Description)
	}
	return post[Product](ctx, c, "/v1/products", f, opts...)
}

// GetProduct fetches a product.
func (c *Client) GetProduct(ctx context.Context, id string) (*Product, error) {
	if err := needID("product", id); err != nil {
		return nil, err
	}
	return get[Product](ctx, c, "/v1/products/"+id)
}

// Recurring is a recurring price's schedule. A metered price has UsageType
// "metered" and the ID of its billing meter.
type Recurring struct {
	Interval      string `json:"interval"`
	IntervalCount int    `json:"interval_count,omitempty"`
	UsageType     string `json:"usage_type,omitempty"`
	Meter         string `json:"meter,omitempty"`
}

// CustomUnitAmount lets the customer choose the price (pay what you want),
// in the currency's minor unit.
type CustomUnitAmount struct {
	Minimum int64 `json:"minimum,omitempty"`
	Maximum int64 `json:"maximum,omitempty"`
	Preset  int64 `json:"preset,omitempty"`
}

// Price is a Stripe price.
type Price struct {
	ID               string            `json:"id"`
	Active           bool              `json:"active"`
	Currency         string            `json:"currency"`
	UnitAmount       int64             `json:"unit_amount"`
	LookupKey        string            `json:"lookup_key"`
	Product          string            `json:"product"`
	Type             string            `json:"type"`
	Recurring        *Recurring        `json:"recurring"`
	CustomUnitAmount *CustomUnitAmount `json:"custom_unit_amount"`
	Metadata         map[string]string `json:"metadata"`
}

// Metered reports whether the price bills usage.
func (p *Price) Metered() bool { return p.Recurring != nil && p.Recurring.UsageType == "metered" }

// PriceParams creates a price. Set Product, or ProductName for a new one.
// UnitAmount is sent unless CustomUnitAmount is set.
type PriceParams struct {
	Product          string
	ProductName      string
	Currency         string
	UnitAmount       int64
	LookupKey        string
	Recurring        *Recurring
	CustomUnitAmount *CustomUnitAmount
	Metadata         map[string]string
}

// CreatePrice creates a price.
func (c *Client) CreatePrice(ctx context.Context, p PriceParams, opts ...RequestOption) (*Price, error) {
	f := NewForm().Set("currency", strings.ToLower(p.Currency)).Set("metadata", p.Metadata)
	if p.Product != "" {
		f.Set("product", p.Product)
	} else {
		f.Set("product_data[name]", p.ProductName)
	}
	if cu := p.CustomUnitAmount; cu != nil {
		f.Set("custom_unit_amount[enabled]", true)
		if cu.Minimum > 0 {
			f.Set("custom_unit_amount[minimum]", cu.Minimum)
		}
		if cu.Maximum > 0 {
			f.Set("custom_unit_amount[maximum]", cu.Maximum)
		}
		if cu.Preset > 0 {
			f.Set("custom_unit_amount[preset]", cu.Preset)
		}
	} else {
		f.Set("unit_amount", p.UnitAmount)
	}
	if p.LookupKey != "" {
		f.Set("lookup_key", p.LookupKey)
	}
	if r := p.Recurring; r != nil {
		f.Set("recurring[interval]", r.Interval)
		if r.IntervalCount > 0 {
			f.Set("recurring[interval_count]", r.IntervalCount)
		}
		if r.UsageType != "" {
			f.Set("recurring[usage_type]", r.UsageType)
		}
		if r.Meter != "" {
			f.Set("recurring[meter]", r.Meter)
		}
	}
	return post[Price](ctx, c, "/v1/prices", f, opts...)
}

// ListPricesParams filters ListPrices. Stripe takes at most 10 lookup keys.
type ListPricesParams struct {
	LookupKeys    []string
	Product       string
	Active        *bool
	Limit         int
	StartingAfter string
}

// ListPrices lists prices.
func (c *Client) ListPrices(ctx context.Context, p ListPricesParams) (*List[Price], error) {
	v := url.Values{}
	for _, k := range p.LookupKeys {
		v.Add("lookup_keys[]", k)
	}
	if p.Product != "" {
		v.Set("product", p.Product)
	}
	if p.Active != nil {
		v.Set("active", strconv.FormatBool(*p.Active))
	}
	listParams(v, p.Limit, p.StartingAfter)
	return get[List[Price]](ctx, c, "/v1/prices?"+v.Encode())
}

// ArchivePrice deactivates a price. Prices cannot be deleted; an archived
// price keeps billing existing subscriptions.
func (c *Client) ArchivePrice(ctx context.Context, id string, opts ...RequestOption) (*Price, error) {
	if err := needID("price", id); err != nil {
		return nil, err
	}
	return post[Price](ctx, c, "/v1/prices/"+id, NewForm().Set("active", false), opts...)
}

func listParams(v url.Values, limit int, after string) {
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	if after != "" {
		v.Set("starting_after", after)
	}
}

// SubscriptionItem is one price on a subscription. Since API version
// 2025-03-31.basil the billing period lives on the item.
type SubscriptionItem struct {
	ID                 string            `json:"id"`
	Price              Price             `json:"price"`
	Quantity           int64             `json:"quantity"`
	CurrentPeriodStart int64             `json:"current_period_start"`
	CurrentPeriodEnd   int64             `json:"current_period_end"`
	Metadata           map[string]string `json:"metadata"`
}

// BillingMode is a subscription's billing mode.
type BillingMode struct {
	Type string `json:"type"`
}

// ConfirmationSecret is the client secret that confirms an invoice's
// payment.
type ConfirmationSecret struct {
	ClientSecret string `json:"client_secret"`
	Type         string `json:"type"`
}

// Subscription is a Stripe subscription.
type Subscription struct {
	ID                string                 `json:"id"`
	Customer          string                 `json:"customer"`
	Status            string                 `json:"status"`
	Items             List[SubscriptionItem] `json:"items"`
	CancelAtPeriodEnd bool                   `json:"cancel_at_period_end"`
	CancelAt          int64                  `json:"cancel_at"`
	CanceledAt        int64                  `json:"canceled_at"`
	EndedAt           int64                  `json:"ended_at"`
	TrialStart        int64                  `json:"trial_start"`
	TrialEnd          int64                  `json:"trial_end"`
	StartDate         int64                  `json:"start_date"`
	Created           int64                  `json:"created"`
	BillingMode       *BillingMode           `json:"billing_mode,omitempty"`
	LatestInvoice     Expandable[Invoice]    `json:"latest_invoice"`
	Metadata          map[string]string      `json:"metadata"`
}

// SubscriptionItemParams is one item in a subscription create or update.
// Quantity 0 is not sent (metered items take none). Deleted removes the
// item ID.
type SubscriptionItemParams struct {
	ID       string
	Price    string
	Quantity int64
	Deleted  bool
}

// Discount applies a coupon or a promotion code.
type Discount struct {
	Coupon        string
	PromotionCode string
}

// SubscriptionParams creates or updates a subscription. Zero fields are not
// sent.
type SubscriptionParams struct {
	Customer             string
	Items                []SubscriptionItemParams
	TrialEnd             int64
	DefaultPaymentMethod string
	// PaymentBehavior is "allow_incomplete", "default_incomplete",
	// "error_if_incomplete", or "pending_if_incomplete".
	PaymentBehavior string
	// ProrationBehavior is "create_prorations", "none", or
	// "always_invoice".
	ProrationBehavior     string
	CancelAtPeriodEnd     *bool
	BillingCycleAnchorNow bool
	// BillingMode is "flexible" or "classic"; create only.
	BillingMode  string
	Discounts    []Discount
	AutomaticTax bool
	Metadata     map[string]string
	Expand       []string
}

func itemsForm(f *Form, prefix string, items []SubscriptionItemParams) {
	for i, it := range items {
		k := prefix + "[" + strconv.Itoa(i) + "]"
		if it.ID != "" {
			f.Set(k+"[id]", it.ID)
		}
		if it.Deleted {
			f.Set(k+"[deleted]", true)
			continue
		}
		if it.Price != "" {
			f.Set(k+"[price]", it.Price)
		}
		if it.Quantity > 0 {
			f.Set(k+"[quantity]", it.Quantity)
		}
	}
}

func discountsForm(f *Form, ds []Discount) {
	for i, d := range ds {
		k := "discounts[" + strconv.Itoa(i) + "]"
		if d.Coupon != "" {
			f.Set(k+"[coupon]", d.Coupon)
		}
		if d.PromotionCode != "" {
			f.Set(k+"[promotion_code]", d.PromotionCode)
		}
	}
}

func (p SubscriptionParams) form() *Form {
	f := NewForm()
	if p.Customer != "" {
		f.Set("customer", p.Customer)
	}
	itemsForm(f, "items", p.Items)
	if p.TrialEnd > 0 {
		f.Set("trial_end", p.TrialEnd)
	}
	if p.DefaultPaymentMethod != "" {
		f.Set("default_payment_method", p.DefaultPaymentMethod)
	}
	if p.PaymentBehavior != "" {
		f.Set("payment_behavior", p.PaymentBehavior)
	}
	if p.ProrationBehavior != "" {
		f.Set("proration_behavior", p.ProrationBehavior)
	}
	if p.CancelAtPeriodEnd != nil {
		f.Set("cancel_at_period_end", *p.CancelAtPeriodEnd)
	}
	if p.BillingCycleAnchorNow {
		f.Set("billing_cycle_anchor", "now")
	}
	if p.BillingMode != "" {
		f.Set("billing_mode[type]", p.BillingMode)
	}
	discountsForm(f, p.Discounts)
	if p.AutomaticTax {
		f.Set("automatic_tax[enabled]", true)
	}
	f.Set("metadata", p.Metadata)
	addExpand(f, p.Expand)
	return f
}

// CreateSubscription creates a subscription.
func (c *Client) CreateSubscription(ctx context.Context, p SubscriptionParams, opts ...RequestOption) (*Subscription, error) {
	if p.Customer == "" || len(p.Items) == 0 {
		return nil, errors.New("stripe: subscription needs a customer and an item")
	}
	return post[Subscription](ctx, c, "/v1/subscriptions", p.form(), opts...)
}

// GetSubscription fetches a subscription.
func (c *Client) GetSubscription(ctx context.Context, id string, expand ...string) (*Subscription, error) {
	if err := needID("subscription", id); err != nil {
		return nil, err
	}
	return get[Subscription](ctx, c, "/v1/subscriptions/"+id+expandQuery(expand))
}

// UpdateSubscription updates a subscription. Items it names by ID are
// changed or deleted; items without an ID are added. It never sends
// clear_usage, which flexible billing mode rejects: swap a metered price by
// adding the new item and deleting the old one.
func (c *Client) UpdateSubscription(ctx context.Context, id string, p SubscriptionParams, opts ...RequestOption) (*Subscription, error) {
	if err := needID("subscription", id); err != nil {
		return nil, err
	}
	return post[Subscription](ctx, c, "/v1/subscriptions/"+id, p.form(), opts...)
}

// CancelSubscription cancels a subscription at once. To cancel at period
// end, update CancelAtPeriodEnd instead.
func (c *Client) CancelSubscription(ctx context.Context, id string, opts ...RequestOption) (*Subscription, error) {
	if err := needID("subscription", id); err != nil {
		return nil, err
	}
	var out Subscription
	if err := c.Do(ctx, http.MethodDelete, "/v1/subscriptions/"+id, nil, &out, opts...); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSubscriptionsParams filters ListSubscriptions. Status "all" includes
// canceled subscriptions.
type ListSubscriptionsParams struct {
	Customer      string
	Status        string
	CreatedGTE    int64
	Limit         int
	StartingAfter string
}

// ListSubscriptions lists subscriptions.
func (c *Client) ListSubscriptions(ctx context.Context, p ListSubscriptionsParams) (*List[Subscription], error) {
	v := url.Values{}
	if p.Customer != "" {
		v.Set("customer", p.Customer)
	}
	if p.Status != "" {
		v.Set("status", p.Status)
	}
	if p.CreatedGTE > 0 {
		v.Set("created[gte]", strconv.FormatInt(p.CreatedGTE, 10))
	}
	listParams(v, p.Limit, p.StartingAfter)
	return get[List[Subscription]](ctx, c, "/v1/subscriptions?"+v.Encode())
}

// SubscriptionItemCreateParams adds an item to a subscription.
type SubscriptionItemCreateParams struct {
	Subscription      string
	Price             string
	Quantity          int64
	ProrationBehavior string
}

// CreateSubscriptionItem adds an item to a subscription.
func (c *Client) CreateSubscriptionItem(ctx context.Context, p SubscriptionItemCreateParams, opts ...RequestOption) (*SubscriptionItem, error) {
	f := NewForm().Set("subscription", p.Subscription).Set("price", p.Price)
	if p.Quantity > 0 {
		f.Set("quantity", p.Quantity)
	}
	if p.ProrationBehavior != "" {
		f.Set("proration_behavior", p.ProrationBehavior)
	}
	return post[SubscriptionItem](ctx, c, "/v1/subscription_items", f, opts...)
}

// UpdateSubscriptionItem sets an item's quantity.
func (c *Client) UpdateSubscriptionItem(ctx context.Context, id string, quantity int64, prorationBehavior string, opts ...RequestOption) (*SubscriptionItem, error) {
	if err := needID("subscription item", id); err != nil {
		return nil, err
	}
	f := NewForm().Set("quantity", quantity)
	if prorationBehavior != "" {
		f.Set("proration_behavior", prorationBehavior)
	}
	return post[SubscriptionItem](ctx, c, "/v1/subscription_items/"+id, f, opts...)
}

// DeleteSubscriptionItem removes an item. It never sends clear_usage.
func (c *Client) DeleteSubscriptionItem(ctx context.Context, id, prorationBehavior string, opts ...RequestOption) error {
	if err := needID("subscription item", id); err != nil {
		return err
	}
	path := "/v1/subscription_items/" + id
	if prorationBehavior != "" {
		path += "?proration_behavior=" + url.QueryEscape(prorationBehavior)
	}
	return c.Do(ctx, http.MethodDelete, path, nil, nil, opts...)
}

// InvoiceParent says what created an invoice.
type InvoiceParent struct {
	Type                string                      `json:"type"`
	SubscriptionDetails *InvoiceSubscriptionDetails `json:"subscription_details,omitempty"`
}

// InvoiceSubscriptionDetails names an invoice's subscription.
type InvoiceSubscriptionDetails struct {
	Subscription string            `json:"subscription"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// InvoiceLinePricing is the price behind an invoice line.
type InvoiceLinePricing struct {
	PriceDetails *struct {
		Price   string `json:"price"`
		Product string `json:"product"`
	} `json:"price_details,omitempty"`
}

// InvoiceLineParent says where an invoice line came from.
type InvoiceLineParent struct {
	Type                    string `json:"type"`
	SubscriptionItemDetails *struct {
		Proration        bool   `json:"proration"`
		SubscriptionItem string `json:"subscription_item"`
	} `json:"subscription_item_details,omitempty"`
}

// InvoiceLine is one line of an invoice.
type InvoiceLine struct {
	ID          string              `json:"id"`
	Description string              `json:"description"`
	Amount      int64               `json:"amount"`
	Currency    string              `json:"currency"`
	Quantity    int64               `json:"quantity"`
	Pricing     *InvoiceLinePricing `json:"pricing,omitempty"`
	Parent      *InvoiceLineParent  `json:"parent,omitempty"`
}

// InvoicePaymentDetails is the payment behind an invoice payment.
type InvoicePaymentDetails struct {
	Type          string `json:"type"`
	PaymentIntent string `json:"payment_intent,omitempty"`
	Charge        string `json:"charge,omitempty"`
}

// InvoicePayment is one payment of an invoice.
type InvoicePayment struct {
	ID         string                `json:"id"`
	Status     string                `json:"status"`
	AmountPaid int64                 `json:"amount_paid"`
	Payment    InvoicePaymentDetails `json:"payment"`
}

// StatusTransitions are when an invoice changed status.
type StatusTransitions struct {
	PaidAt int64 `json:"paid_at"`
}

// Invoice is a Stripe invoice.
type Invoice struct {
	ID                 string                `json:"id"`
	Customer           string                `json:"customer"`
	Status             string                `json:"status"`
	Number             string                `json:"number"`
	Currency           string                `json:"currency"`
	Subtotal           int64                 `json:"subtotal"`
	Total              int64                 `json:"total"`
	AmountDue          int64                 `json:"amount_due"`
	AmountPaid         int64                 `json:"amount_paid"`
	AmountRemaining    int64                 `json:"amount_remaining"`
	HostedInvoiceURL   string                `json:"hosted_invoice_url"`
	InvoicePDF         string                `json:"invoice_pdf"`
	PeriodStart        int64                 `json:"period_start"`
	PeriodEnd          int64                 `json:"period_end"`
	Created            int64                 `json:"created"`
	StatusTransitions  StatusTransitions     `json:"status_transitions"`
	Parent             *InvoiceParent        `json:"parent,omitempty"`
	Lines              List[InvoiceLine]     `json:"lines"`
	ConfirmationSecret *ConfirmationSecret   `json:"confirmation_secret,omitempty"`
	Payments           *List[InvoicePayment] `json:"payments,omitempty"`
}

// SubscriptionID returns the invoice's subscription, from its parent.
func (in *Invoice) SubscriptionID() string {
	if in.Parent != nil && in.Parent.SubscriptionDetails != nil {
		return in.Parent.SubscriptionDetails.Subscription
	}
	return ""
}

// ListInvoicesParams filters ListInvoices.
type ListInvoicesParams struct {
	Customer      string
	Subscription  string
	Status        string
	Limit         int
	StartingAfter string
}

// ListInvoices lists invoices, newest first.
func (c *Client) ListInvoices(ctx context.Context, p ListInvoicesParams) (*List[Invoice], error) {
	v := url.Values{}
	if p.Customer != "" {
		v.Set("customer", p.Customer)
	}
	if p.Subscription != "" {
		v.Set("subscription", p.Subscription)
	}
	if p.Status != "" {
		v.Set("status", p.Status)
	}
	listParams(v, p.Limit, p.StartingAfter)
	return get[List[Invoice]](ctx, c, "/v1/invoices?"+v.Encode())
}

// GetInvoice fetches an invoice; expand "payments" for its payment intents.
func (c *Client) GetInvoice(ctx context.Context, id string, expand ...string) (*Invoice, error) {
	if err := needID("invoice", id); err != nil {
		return nil, err
	}
	return get[Invoice](ctx, c, "/v1/invoices/"+id+expandQuery(expand))
}

// InvoicePreviewParams previews the next invoice of a customer or a
// subscription, optionally with changed items, through
// /v1/invoices/create_preview.
type InvoicePreviewParams struct {
	Customer              string
	Subscription          string
	Items                 []SubscriptionItemParams
	ProrationBehavior     string
	ProrationDate         int64
	BillingCycleAnchorNow bool
}

// CreateInvoicePreview previews an invoice, such as the proration of a
// subscription change.
func (c *Client) CreateInvoicePreview(ctx context.Context, p InvoicePreviewParams, opts ...RequestOption) (*Invoice, error) {
	f := NewForm()
	if p.Customer != "" {
		f.Set("customer", p.Customer)
	}
	if p.Subscription != "" {
		f.Set("subscription", p.Subscription)
	}
	itemsForm(f, "subscription_details[items]", p.Items)
	if p.ProrationBehavior != "" {
		f.Set("subscription_details[proration_behavior]", p.ProrationBehavior)
	}
	if p.ProrationDate > 0 {
		f.Set("subscription_details[proration_date]", p.ProrationDate)
	}
	if p.BillingCycleAnchorNow {
		f.Set("subscription_details[billing_cycle_anchor]", "now")
	}
	return post[Invoice](ctx, c, "/v1/invoices/create_preview", f, opts...)
}

// Meter is a billing meter.
type Meter struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	EventName   string `json:"event_name"`
	Status      string `json:"status"`
}

// CreateMeter creates a meter that sums the "value" of events named
// eventName per customer.
func (c *Client) CreateMeter(ctx context.Context, displayName, eventName string, opts ...RequestOption) (*Meter, error) {
	f := NewForm().Set("display_name", displayName).Set("event_name", eventName).
		Set("default_aggregation[formula]", "sum").
		Set("customer_mapping[type]", "by_id").Set("customer_mapping[event_payload_key]", "stripe_customer_id").
		Set("value_settings[event_payload_key]", "value")
	return post[Meter](ctx, c, "/v1/billing/meters", f, opts...)
}

// ListMeters lists meters.
func (c *Client) ListMeters(ctx context.Context, limit int, startingAfter string) (*List[Meter], error) {
	v := url.Values{}
	listParams(v, limit, startingAfter)
	return get[List[Meter]](ctx, c, "/v1/billing/meters?"+v.Encode())
}

// MeterEventParams reports usage. Identifier deduplicates it.
type MeterEventParams struct {
	EventName  string
	Customer   string
	Value      int64
	Identifier string
	Timestamp  int64
}

// MeterEvent is a recorded meter event.
type MeterEvent struct {
	EventName  string            `json:"event_name"`
	Identifier string            `json:"identifier"`
	Timestamp  int64             `json:"timestamp"`
	Payload    map[string]string `json:"payload"`
}

// CreateMeterEvent reports usage to a meter.
func (c *Client) CreateMeterEvent(ctx context.Context, p MeterEventParams, opts ...RequestOption) (*MeterEvent, error) {
	f := NewForm().Set("event_name", p.EventName).
		Set("payload[stripe_customer_id]", p.Customer).Set("payload[value]", p.Value)
	if p.Identifier != "" {
		f.Set("identifier", p.Identifier)
	}
	if p.Timestamp > 0 {
		f.Set("timestamp", p.Timestamp)
	}
	return post[MeterEvent](ctx, c, "/v1/billing/meter_events", f, opts...)
}

// MeterEventSummary is aggregated usage over a window.
type MeterEventSummary struct {
	ID              string  `json:"id"`
	AggregatedValue float64 `json:"aggregated_value"`
	StartTime       int64   `json:"start_time"`
	EndTime         int64   `json:"end_time"`
}

// MeterEventSummaries returns a customer's aggregated usage of a meter in
// [start, end).
func (c *Client) MeterEventSummaries(ctx context.Context, meterID, customer string, start, end int64) (*List[MeterEventSummary], error) {
	if err := needID("meter", meterID); err != nil {
		return nil, err
	}
	v := url.Values{}
	v.Set("customer", customer)
	v.Set("start_time", strconv.FormatInt(start, 10))
	v.Set("end_time", strconv.FormatInt(end, 10))
	return get[List[MeterEventSummary]](ctx, c, "/v1/billing/meters/"+meterID+"/event_summaries?"+v.Encode())
}

// RefundParams refunds a payment intent or a charge.
type RefundParams struct {
	PaymentIntent string
	Charge        string
	Amount        int64
	// Reason is "duplicate", "fraudulent", or "requested_by_customer".
	Reason   string
	Metadata map[string]string
}

// Refund is a Stripe refund.
type Refund struct {
	ID            string `json:"id"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Status        string `json:"status"`
	PaymentIntent string `json:"payment_intent"`
	Charge        string `json:"charge"`
}

// CreateRefund issues a refund.
func (c *Client) CreateRefund(ctx context.Context, p RefundParams, opts ...RequestOption) (*Refund, error) {
	f := NewForm().Set("metadata", p.Metadata)
	switch {
	case p.PaymentIntent != "":
		f.Set("payment_intent", p.PaymentIntent)
	case p.Charge != "":
		f.Set("charge", p.Charge)
	default:
		return nil, errors.New("stripe: refund needs a payment intent or a charge")
	}
	if p.Amount > 0 {
		f.Set("amount", p.Amount)
	}
	if p.Reason != "" {
		f.Set("reason", p.Reason)
	}
	return post[Refund](ctx, c, "/v1/refunds", f, opts...)
}

// GetCheckoutSession fetches a Checkout Session.
func (c *Client) GetCheckoutSession(ctx context.Context, id string) (*CheckoutSession, error) {
	if err := needID("checkout session", id); err != nil {
		return nil, err
	}
	return get[CheckoutSession](ctx, c, "/v1/checkout/sessions/"+id)
}

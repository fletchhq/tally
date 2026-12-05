package stripe

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockStripe is a stateful stand-in for the Stripe API at 2025-11-17.clover
// with flexible billing: it keeps customers, products, prices, meters,
// subscriptions, invoices, refunds, and Checkout sessions, emits events with
// object snapshots as Stripe does, and refuses what flexible billing
// refuses (clear_usage, quantities on metered items, in-place metered price
// changes).
type mockStripe struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	now         time.Time
	seq         map[string]int
	customers   map[string]*Customer
	pms         map[string]*PaymentMethod
	products    map[string]*Product
	prices      map[string]*Price
	priceOrder  []string
	meters      []*Meter
	meterEvents []mockMeterEvent
	identifiers map[string]bool
	subs        map[string]*Subscription
	subOrder    []string
	invoices    map[string]*Invoice
	invOrder    []string
	piInvoice   map[string]string
	refunded    map[string]int64
	sessions    map[string]*CheckoutSession
	sessionForm map[string]url.Values
	taxIDs      map[string][]TaxID
	idem        map[string][]byte
	events      [][]byte
	requests    []mockRequest
	decline     int
	action      int
}

type mockMeterEvent struct {
	event, customer string
	value           int64
	at              int64
}

type mockRequest struct {
	method, path string
	form         url.Values
}

func newMockStripe(t *testing.T) *mockStripe {
	t.Helper()
	m := &mockStripe{
		t: t, now: time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC), seq: map[string]int{},
		customers: map[string]*Customer{}, pms: map[string]*PaymentMethod{}, products: map[string]*Product{},
		prices: map[string]*Price{}, identifiers: map[string]bool{}, subs: map[string]*Subscription{},
		invoices: map[string]*Invoice{}, piInvoice: map[string]string{}, refunded: map[string]int64{},
		sessions: map[string]*CheckoutSession{}, sessionForm: map[string]url.Values{}, taxIDs: map[string][]TaxID{},
		idem: map[string][]byte{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockStripe) client() *Client {
	return New("sk_test_mock", BaseURL(m.srv.URL), HTTPClient(m.srv.Client()))
}

func (m *mockStripe) clock() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now
}

func (m *mockStripe) id(prefix string) string {
	m.seq[prefix]++
	return fmt.Sprintf("%s_mock%04d", prefix, m.seq[prefix])
}

type apiError struct {
	status          int
	typ, code, text string
}

func bad(code, format string, a ...any) *apiError {
	return &apiError{400, "invalid_request_error", code, fmt.Sprintf(format, a...)}
}

func missing(kind, id string) *apiError {
	return &apiError{404, "invalid_request_error", "resource_missing", "No such " + kind + ": '" + id + "'"}
}

func metadata(f url.Values, prefix string) map[string]string {
	out := map[string]string{}
	for k, v := range f {
		if strings.HasPrefix(k, prefix+"[") && strings.HasSuffix(k, "]") {
			out[k[len(prefix)+1:len(k)-1]] = v[0]
		}
	}
	return out
}

func i64(f url.Values, k string) int64 {
	n, _ := strconv.ParseInt(f.Get(k), 10, 64)
	return n
}

type itemParam struct {
	id, price string
	quantity  int64
	hasQty    bool
	deleted   bool
}

func itemParams(f url.Values, prefix string) []itemParam {
	var out []itemParam
	for i := 0; ; i++ {
		k := prefix + "[" + strconv.Itoa(i) + "]"
		if f.Get(k+"[id]") == "" && f.Get(k+"[price]") == "" {
			return out
		}
		out = append(out, itemParam{id: f.Get(k + "[id]"), price: f.Get(k + "[price]"), quantity: i64(f, k+"[quantity]"),
			hasQty: f.Has(k + "[quantity]"), deleted: f.Get(k+"[deleted]") == "true"})
	}
}

func (m *mockStripe) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	for k, v := range r.URL.Query() {
		form[k] = v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, mockRequest{r.Method, r.URL.Path, form})
	reply := func(status int, v any) {
		b, _ := json.Marshal(v)
		if e, ok := v.(*apiError); ok {
			b, _ = json.Marshal(map[string]any{"error": map[string]string{"type": e.typ, "code": e.code, "message": e.text}})
		}
		if key := r.Header.Get("Idempotency-Key"); key != "" && status == 200 {
			m.idem[r.URL.Path+"|"+key] = b
		}
		w.Header().Set("Request-Id", "req_mock")
		w.WriteHeader(status)
		_, _ = w.Write(b)
	}
	if r.Header.Get("Authorization") != "Bearer sk_test_mock" || r.Header.Get("Stripe-Version") != DefaultAPIVersion {
		reply(401, &apiError{401, "invalid_request_error", "auth", "bad key or version"})
		return
	}
	for k := range form {
		if strings.Contains(k, "clear_usage") {
			reply(400, bad("parameter_unknown", "clear_usage is not supported in flexible billing mode"))
			return
		}
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if b, ok := m.idem[r.URL.Path+"|"+key]; ok {
			w.WriteHeader(200)
			_, _ = w.Write(b)
			return
		}
	}
	v, err := m.route(r.Method, r.URL.Path, form)
	if err != nil {
		reply(err.status, err)
		return
	}
	reply(200, v)
}

var segment = regexp.MustCompile(`[^/]+`)

func (m *mockStripe) route(method, path string, f url.Values) (any, *apiError) {
	p := segment.FindAllString(path, -1)
	n := len(p)
	switch {
	case method == "POST" && path == "/v1/customers":
		return m.createCustomer(f), nil
	case n == 3 && p[1] == "customers":
		c, ok := m.customers[p[2]]
		if !ok {
			return nil, missing("customer", p[2])
		}
		if method == "POST" {
			if e := f.Get("email"); e != "" {
				c.Email = e
			}
			if nm := f.Get("name"); nm != "" {
				c.Name = nm
			}
		}
		out := *c
		if slices.Contains(f["expand[]"], "invoice_settings.default_payment_method") {
			out.InvoiceSettings.DefaultPaymentMethod.Object = m.pms[c.InvoiceSettings.DefaultPaymentMethod.ID]
		}
		return out, nil
	case n == 4 && p[1] == "customers" && p[3] == "tax_ids":
		if method == "POST" {
			tid := TaxID{ID: m.id("txi"), Type: f.Get("type"), Value: f.Get("value"), Customer: p[2]}
			m.taxIDs[p[2]] = append(m.taxIDs[p[2]], tid)
			return tid, nil
		}
		return List[TaxID]{Data: m.taxIDs[p[2]]}, nil
	case method == "POST" && path == "/v1/products":
		id := f.Get("id")
		if id == "" {
			id = m.id("prod")
		}
		if _, dup := m.products[id]; dup {
			return nil, bad("resource_already_exists", "product %s exists", id)
		}
		m.products[id] = &Product{ID: id, Name: f.Get("name"), Active: true, Metadata: metadata(f, "metadata")}
		return m.products[id], nil
	case n == 3 && p[1] == "products":
		if pr, ok := m.products[p[2]]; ok {
			return pr, nil
		}
		return nil, missing("product", p[2])
	case method == "POST" && path == "/v1/prices":
		return m.createPrice(f)
	case method == "GET" && path == "/v1/prices":
		var out List[Price]
		for _, id := range m.priceOrder {
			pr := m.prices[id]
			if (len(f["lookup_keys[]"]) == 0 || slices.Contains(f["lookup_keys[]"], pr.LookupKey)) &&
				(f.Get("active") == "" || strconv.FormatBool(pr.Active) == f.Get("active")) {
				out.Data = append(out.Data, *pr)
			}
		}
		return out, nil
	case method == "POST" && n == 3 && p[1] == "prices":
		pr, ok := m.prices[p[2]]
		if !ok {
			return nil, missing("price", p[2])
		}
		if f.Get("active") == "false" {
			pr.Active = false
		}
		return pr, nil
	case path == "/v1/billing/meters":
		if method == "POST" {
			mt := &Meter{ID: m.id("mtr"), DisplayName: f.Get("display_name"), EventName: f.Get("event_name"), Status: "active"}
			m.meters = append(m.meters, mt)
			return mt, nil
		}
		var out List[Meter]
		for _, mt := range m.meters {
			out.Data = append(out.Data, *mt)
		}
		return out, nil
	case method == "POST" && path == "/v1/billing/meter_events":
		id := f.Get("identifier")
		if m.identifiers[id] {
			return nil, bad("resource_already_exists", "An event with identifier %s already exists", id)
		}
		m.identifiers[id] = true
		ts := i64(f, "timestamp")
		if ts == 0 {
			ts = m.now.Unix()
		}
		m.meterEvents = append(m.meterEvents, mockMeterEvent{f.Get("event_name"), f.Get("payload[stripe_customer_id]"), i64(f, "payload[value]"), ts})
		return MeterEvent{EventName: f.Get("event_name"), Identifier: id, Timestamp: ts}, nil
	case n == 5 && p[2] == "meters" && p[4] == "event_summaries":
		i := slices.IndexFunc(m.meters, func(mt *Meter) bool { return mt.ID == p[3] })
		if i < 0 {
			return nil, missing("meter", p[3])
		}
		var sum int64
		for _, e := range m.meterEvents {
			if e.event == m.meters[i].EventName && e.customer == f.Get("customer") && e.at >= i64(f, "start_time") && e.at < i64(f, "end_time") {
				sum += e.value
			}
		}
		return List[MeterEventSummary]{Data: []MeterEventSummary{{ID: "mtrsum_1", AggregatedValue: float64(sum), StartTime: i64(f, "start_time"), EndTime: i64(f, "end_time")}}}, nil
	case method == "POST" && path == "/v1/checkout/sessions":
		return m.createSession(f)
	case n == 4 && p[1] == "checkout" && p[2] == "sessions":
		if s, ok := m.sessions[p[3]]; ok {
			return s, nil
		}
		return nil, missing("checkout.session", p[3])
	case method == "POST" && path == "/v1/billing_portal/sessions":
		if _, ok := m.customers[f.Get("customer")]; !ok {
			return nil, missing("customer", f.Get("customer"))
		}
		id := m.id("bps")
		return PortalSession{ID: id, URL: "https://billing.stripe.test/p/session/" + id, Customer: f.Get("customer")}, nil
	case method == "POST" && path == "/v1/subscriptions":
		return m.createSubscription(f, f.Get("customer"), itemParams(f, "items"), i64(f, "trial_end"), metadata(f, "metadata"))
	case method == "GET" && path == "/v1/subscriptions":
		var out List[Subscription]
		for _, id := range m.subOrder {
			s := m.subs[id]
			if s.Created >= i64(f, "created[gte]") && (f.Get("customer") == "" || s.Customer == f.Get("customer")) {
				out.Data = append(out.Data, *s)
			}
		}
		return out, nil
	case n == 3 && p[1] == "subscriptions":
		s, ok := m.subs[p[2]]
		if !ok {
			return nil, missing("subscription", p[2])
		}
		switch method {
		case "POST":
			return m.updateSubscription(s, f)
		case "DELETE":
			if s.Status == "canceled" {
				return nil, bad("resource_missing", "subscription %s is canceled", s.ID)
			}
			s.Status, s.EndedAt, s.CanceledAt = "canceled", m.now.Unix(), m.now.Unix()
			m.emit("customer.subscription.deleted", s)
		}
		return s, nil
	case method == "POST" && path == "/v1/invoices/create_preview":
		return m.preview(f)
	case method == "GET" && path == "/v1/invoices":
		var out List[Invoice]
		for i := len(m.invOrder) - 1; i >= 0; i-- {
			in := m.invoices[m.invOrder[i]]
			if (f.Get("customer") == "" || in.Customer == f.Get("customer")) && (f.Get("subscription") == "" || in.SubscriptionID() == f.Get("subscription")) {
				cp := *in
				cp.Payments = nil
				out.Data = append(out.Data, cp)
			}
		}
		return out, nil
	case n == 3 && p[1] == "invoices":
		in, ok := m.invoices[p[2]]
		if !ok {
			return nil, missing("invoice", p[2])
		}
		cp := *in
		if !slices.Contains(f["expand[]"], "payments") {
			cp.Payments = nil
		}
		return cp, nil
	case method == "POST" && path == "/v1/refunds":
		inID, ok := m.piInvoice[f.Get("payment_intent")]
		if !ok {
			return nil, missing("payment_intent", f.Get("payment_intent"))
		}
		in := m.invoices[inID]
		amt := i64(f, "amount")
		if amt == 0 {
			amt = in.AmountPaid - m.refunded[inID]
		}
		if amt <= 0 || amt > in.AmountPaid-m.refunded[inID] {
			return nil, bad("charge_exceeds_refundable_amount", "Refund amount exceeds the refundable amount")
		}
		m.refunded[inID] += amt
		return Refund{ID: m.id("re"), Amount: amt, Currency: in.Currency, Status: "succeeded", PaymentIntent: f.Get("payment_intent")}, nil
	}
	return nil, &apiError{404, "invalid_request_error", "unrecognized", "Unrecognized request URL (" + method + ": " + path + ")"}
}

func (m *mockStripe) emit(typ string, obj any) {
	raw, _ := json.Marshal(obj)
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	switch obj.(type) {
	case *Subscription:
		fields["object"] = "subscription"
	case *Invoice:
		fields["object"] = "invoice"
	case *CheckoutSession:
		fields["object"] = "checkout.session"
	}
	snap, _ := json.Marshal(fields)
	ev, _ := json.Marshal(map[string]any{
		"id": m.id("evt"), "object": "event", "type": typ, "created": m.now.Unix(), "api_version": DefaultAPIVersion,
		"data": map[string]any{"object": json.RawMessage(snap)},
	})
	m.events = append(m.events, ev)
}

func (m *mockStripe) createCustomer(f url.Values) *Customer {
	pm := &PaymentMethod{ID: m.id("pm"), Type: "card", Card: &Card{Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2034}}
	m.pms[pm.ID] = pm
	c := &Customer{ID: m.id("cus"), Email: f.Get("email"), Name: f.Get("name"), Metadata: metadata(f, "metadata"), Created: m.now.Unix()}
	c.InvoiceSettings.DefaultPaymentMethod.ID = pm.ID
	m.customers[c.ID] = c
	return c
}

func (m *mockStripe) createPrice(f url.Values) (any, *apiError) {
	prod := f.Get("product")
	if prod == "" {
		prod = m.id("prod")
		m.products[prod] = &Product{ID: prod, Name: f.Get("product_data[name]"), Active: true}
	} else if _, ok := m.products[prod]; !ok {
		return nil, missing("product", prod)
	}
	pr := &Price{ID: m.id("price"), Active: true, Currency: f.Get("currency"), UnitAmount: i64(f, "unit_amount"),
		LookupKey: f.Get("lookup_key"), Product: prod, Type: "one_time", Metadata: metadata(f, "metadata")}
	if pr.LookupKey != "" {
		for _, o := range m.prices {
			if o.Active && o.LookupKey == pr.LookupKey {
				return nil, bad("lookup_key_exists", "A price with lookup key %s already exists", pr.LookupKey)
			}
		}
	}
	if f.Get("custom_unit_amount[enabled]") == "true" {
		pr.CustomUnitAmount = &CustomUnitAmount{Minimum: i64(f, "custom_unit_amount[minimum]"), Maximum: i64(f, "custom_unit_amount[maximum]"), Preset: i64(f, "custom_unit_amount[preset]")}
		pr.UnitAmount = 0
	}
	if iv := f.Get("recurring[interval]"); iv != "" {
		pr.Type = "recurring"
		pr.Recurring = &Recurring{Interval: iv, IntervalCount: 1, UsageType: "licensed"}
		if f.Get("recurring[usage_type]") == "metered" {
			mid := f.Get("recurring[meter]")
			if !slices.ContainsFunc(m.meters, func(mt *Meter) bool { return mt.ID == mid }) {
				return nil, bad("parameter_missing", "metered prices need a meter")
			}
			pr.Recurring.UsageType, pr.Recurring.Meter = "metered", mid
		}
	}
	m.prices[pr.ID] = pr
	m.priceOrder = append(m.priceOrder, pr.ID)
	return pr, nil
}

func (m *mockStripe) createSession(f url.Values) (any, *apiError) {
	if c := f.Get("customer"); c != "" && m.customers[c] == nil {
		return nil, missing("customer", c)
	}
	for i := 0; ; i++ {
		k := "line_items[" + strconv.Itoa(i) + "]"
		pid := f.Get(k + "[price]")
		if pid == "" && f.Get(k+"[price_data][currency]") == "" {
			break
		}
		if pid == "" {
			continue
		}
		pr, ok := m.prices[pid]
		if !ok {
			return nil, missing("price", pid)
		}
		if pr.Metered() && f.Has(k+"[quantity]") {
			return nil, bad("parameter_invalid", "quantity is not allowed for metered prices")
		}
	}
	id := m.id("cs")
	s := &CheckoutSession{ID: id, URL: "https://checkout.stripe.test/c/pay/" + id, Status: "open", PaymentStatus: "unpaid",
		Mode: f.Get("mode"), Customer: f.Get("customer"), ClientReferenceID: f.Get("client_reference_id"), Metadata: metadata(f, "metadata")}
	m.sessions[id] = s
	m.sessionForm[id] = f
	return s, nil
}

// completeCheckout finishes a subscription Checkout Session as Stripe does
// when the customer pays.
func (m *mockStripe) completeCheckout(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, f := m.sessions[id], m.sessionForm[id]
	var items []itemParam
	for i := 0; ; i++ {
		k := "line_items[" + strconv.Itoa(i) + "]"
		if f.Get(k+"[price]") == "" {
			break
		}
		items = append(items, itemParam{price: f.Get(k + "[price]"), quantity: i64(f, k+"[quantity]"), hasQty: f.Has(k + "[quantity]")})
	}
	sub, err := m.createSubscription(f, s.Customer, items, i64(f, "subscription_data[trial_end]"), metadata(f, "subscription_data[metadata]"))
	if err != nil {
		m.t.Fatalf("complete checkout: %s", err.text)
	}
	s.Status, s.PaymentStatus, s.Subscription = "complete", "paid", sub.(*Subscription).ID
	m.emit("checkout.session.completed", s)
}

func (m *mockStripe) newItem(ip itemParam, start, end int64) (SubscriptionItem, *apiError) {
	pr, ok := m.prices[ip.price]
	if !ok {
		return SubscriptionItem{}, missing("price", ip.price)
	}
	if pr.Metered() && ip.hasQty {
		return SubscriptionItem{}, bad("parameter_invalid", "quantity is not allowed for metered prices")
	}
	it := SubscriptionItem{ID: m.id("si"), Price: *pr, CurrentPeriodStart: start, CurrentPeriodEnd: end}
	if !pr.Metered() {
		it.Quantity = max(1, ip.quantity)
	}
	return it, nil
}

func periodEnd(start int64, items []SubscriptionItem) int64 {
	t := time.Unix(start, 0).UTC()
	for _, it := range items {
		if !it.Price.Metered() && it.Price.Recurring != nil && it.Price.Recurring.Interval == "year" {
			return t.AddDate(1, 0, 0).Unix()
		}
	}
	return t.AddDate(0, 1, 0).Unix()
}

func licensed(items []SubscriptionItem) (int64, string) {
	var sum int64
	cur := "usd"
	for _, it := range items {
		if !it.Price.Metered() {
			sum += it.Price.UnitAmount * it.Quantity
			cur = it.Price.Currency
		}
	}
	return sum, cur
}

func (m *mockStripe) createSubscription(f url.Values, customer string, items []itemParam, trialEnd int64, meta map[string]string) (any, *apiError) {
	if m.customers[customer] == nil {
		return nil, missing("customer", customer)
	}
	if f.Get("billing_mode[type]") != "" && f.Get("billing_mode[type]") != "flexible" {
		return nil, bad("parameter_invalid", "billing mode")
	}
	now := m.now.Unix()
	s := &Subscription{ID: m.id("sub"), Customer: customer, Created: now, StartDate: now, Metadata: meta,
		BillingMode: &BillingMode{Type: "flexible"}}
	end := trialEnd
	if trialEnd <= now {
		trialEnd = 0
	}
	var built []SubscriptionItem
	for _, ip := range items {
		it, err := m.newItem(ip, now, 0)
		if err != nil {
			return nil, err
		}
		built = append(built, it)
	}
	if trialEnd == 0 {
		end = periodEnd(now, built)
	}
	for i := range built {
		built[i].CurrentPeriodEnd = end
	}
	s.Items.Data = built
	m.subs[s.ID] = s
	m.subOrder = append(m.subOrder, s.ID)
	if trialEnd > 0 {
		s.Status, s.TrialStart, s.TrialEnd = "trialing", now, trialEnd
		m.emit("customer.subscription.created", s)
		return s, nil
	}
	amt, cur := licensed(built)
	in, ok := m.charge(s, amt, cur, now, end)
	s.Status = "active"
	if !ok {
		s.Status = "incomplete"
	}
	s.LatestInvoice = Expandable[Invoice]{ID: in.ID}
	m.emit("customer.subscription.created", s)
	out := *s
	for _, e := range f["expand[0]"] {
		if strings.HasPrefix(e, "latest_invoice") {
			cp := *in
			out.LatestInvoice.Object = &cp
		}
	}
	return &out, nil
}

// charge invoices amount and pays it unless a decline or an action is
// queued. It reports whether it was paid.
func (m *mockStripe) charge(s *Subscription, amount int64, cur string, start, end int64) (*Invoice, bool) {
	id := m.id("in")
	in := &Invoice{ID: id, Customer: s.Customer, Status: "open", Number: fmt.Sprintf("MOCK-%04d", m.seq["in"]),
		Currency: cur, Subtotal: amount, Total: amount, AmountDue: amount, AmountRemaining: amount,
		HostedInvoiceURL: "https://invoice.stripe.test/i/" + id, InvoicePDF: "https://pay.stripe.test/invoice/" + id + "/pdf",
		PeriodStart: start, PeriodEnd: end, Created: m.now.Unix(),
		Parent:             &InvoiceParent{Type: "subscription_details", SubscriptionDetails: &InvoiceSubscriptionDetails{Subscription: s.ID}},
		ConfirmationSecret: &ConfirmationSecret{ClientSecret: "pi_" + id + "_secret_x", Type: "payment_intent"},
		Payments:           &List[InvoicePayment]{},
	}
	m.invoices[id] = in
	m.invOrder = append(m.invOrder, id)
	paid := true
	switch {
	case amount <= 0:
	case m.decline > 0:
		m.decline--
		paid = false
		m.emit("invoice.payment_failed", in)
	case m.action > 0:
		m.action--
		paid = false
		m.emit("invoice.payment_action_required", in)
	}
	if paid {
		m.pay(in)
	}
	return in, paid
}

func (m *mockStripe) pay(in *Invoice) {
	pi := m.id("pi")
	in.Status, in.AmountPaid, in.AmountDue, in.AmountRemaining = "paid", in.Total, 0, 0
	in.StatusTransitions.PaidAt = m.now.Unix()
	in.Payments.Data = append(in.Payments.Data, InvoicePayment{ID: m.id("inpay"), Status: "paid", AmountPaid: in.Total,
		Payment: InvoicePaymentDetails{Type: "payment_intent", PaymentIntent: pi}})
	m.piInvoice[pi] = in.ID
	m.emit("invoice.paid", in)
}

func (m *mockStripe) applyItems(s *Subscription, params []itemParam) ([]SubscriptionItem, *apiError) {
	items := slices.Clone(s.Items.Data)
	start, end := s.Items.Data[0].CurrentPeriodStart, s.Items.Data[0].CurrentPeriodEnd
	for _, ip := range params {
		if ip.id == "" {
			it, err := m.newItem(ip, start, end)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
			continue
		}
		i := slices.IndexFunc(items, func(it SubscriptionItem) bool { return it.ID == ip.id })
		if i < 0 {
			return nil, missing("subscription_item", ip.id)
		}
		if ip.deleted {
			items = slices.Delete(items, i, i+1)
			continue
		}
		if ip.price != "" && ip.price != items[i].Price.ID {
			pr, ok := m.prices[ip.price]
			if !ok {
				return nil, missing("price", ip.price)
			}
			if pr.Metered() || items[i].Price.Metered() {
				return nil, bad("parameter_invalid", "flexible billing: replace metered items by adding and deleting them")
			}
			items[i].Price = *pr
		}
		if ip.hasQty {
			if items[i].Price.Metered() {
				return nil, bad("parameter_invalid", "quantity is not allowed for metered prices")
			}
			items[i].Quantity = ip.quantity
		}
	}
	return items, nil
}

func (m *mockStripe) updateSubscription(s *Subscription, f url.Values) (any, *apiError) {
	if s.Status == "canceled" {
		return nil, bad("resource_missing", "subscription %s is canceled", s.ID)
	}
	if ps := itemParams(f, "items"); len(ps) > 0 {
		items, err := m.applyItems(s, ps)
		if err != nil {
			return nil, err
		}
		old, cur := licensed(s.Items.Data)
		nw, _ := licensed(items)
		s.Items.Data = items
		now := m.now.Unix()
		if f.Get("billing_cycle_anchor") == "now" {
			end := periodEnd(now, items)
			for i := range s.Items.Data {
				s.Items.Data[i].CurrentPeriodStart, s.Items.Data[i].CurrentPeriodEnd = now, end
			}
		}
		if f.Get("proration_behavior") == "always_invoice" && s.Status != "trialing" && nw > old {
			it := s.Items.Data[0]
			net := (nw - old) * (it.CurrentPeriodEnd - now) / (it.CurrentPeriodEnd - it.CurrentPeriodStart)
			if _, ok := m.charge(s, net, cur, now, it.CurrentPeriodEnd); !ok {
				s.Status = "past_due"
			}
		}
	}
	if v := f.Get("cancel_at_period_end"); v != "" {
		s.CancelAtPeriodEnd = v == "true"
		s.CanceledAt = 0
		if s.CancelAtPeriodEnd {
			s.CanceledAt = m.now.Unix()
		}
	}
	if te := i64(f, "trial_end"); te > 0 {
		if s.Status != "trialing" {
			return nil, bad("parameter_invalid", "subscription is not trialing")
		}
		s.TrialEnd = te
		for i := range s.Items.Data {
			s.Items.Data[i].CurrentPeriodEnd = te
		}
	}
	for k, v := range metadata(f, "metadata") {
		if s.Metadata == nil {
			s.Metadata = map[string]string{}
		}
		s.Metadata[k] = v
	}
	m.emit("customer.subscription.updated", s)
	return s, nil
}

func (m *mockStripe) preview(f url.Values) (any, *apiError) {
	s, ok := m.subs[f.Get("subscription")]
	if !ok || s.Customer != f.Get("customer") {
		return nil, bad("parameter_invalid", "preview needs the subscription's customer and subscription")
	}
	in := &Invoice{Customer: s.Customer, Status: "draft", Currency: "usd", PeriodEnd: s.Items.Data[0].CurrentPeriodEnd}
	ps := itemParams(f, "subscription_details[items]")
	if len(ps) == 0 {
		amt, cur := licensed(s.Items.Data)
		in.Currency, in.Subtotal, in.Total, in.AmountDue = cur, amt, amt, amt
		in.Lines.Data = []InvoiceLine{{ID: "il_1", Description: "Next period", Amount: amt, Currency: cur, Quantity: 1}}
		return in, nil
	}
	items, err := m.applyItems(s, ps)
	if err != nil {
		return nil, err
	}
	old, cur := licensed(s.Items.Data)
	nw, _ := licensed(items)
	it := s.Items.Data[0]
	now := m.now.Unix()
	frac := func(a int64) int64 {
		return a * (it.CurrentPeriodEnd - now) / (it.CurrentPeriodEnd - it.CurrentPeriodStart)
	}
	proration := &InvoiceLineParent{Type: "subscription_item_details"}
	proration.SubscriptionItemDetails = &struct {
		Proration        bool   `json:"proration"`
		SubscriptionItem string `json:"subscription_item"`
	}{Proration: true}
	in.Lines.Data = []InvoiceLine{
		{ID: "il_1", Description: "Unused time", Amount: -frac(old), Currency: cur, Quantity: 1, Parent: proration},
		{ID: "il_2", Description: "Remaining time", Amount: frac(nw), Currency: cur, Quantity: 1, Parent: proration},
	}
	in.Currency = cur
	in.Subtotal = frac(nw) - frac(old)
	in.Total, in.AmountDue = in.Subtotal, max(0, in.Subtotal)
	return in, nil
}

// advance moves the clock, ending trials and periods on the way: a
// subscription canceled at period end ends; others renew and charge.
func (m *mockStripe) advance(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	target := m.now.Add(d).Unix()
	for {
		var next *Subscription
		for _, id := range m.subOrder {
			s := m.subs[id]
			if s.Status == "canceled" || s.Status == "incomplete" || s.Status == "incomplete_expired" {
				continue
			}
			if e := s.Items.Data[0].CurrentPeriodEnd; e <= target && (next == nil || e < next.Items.Data[0].CurrentPeriodEnd) {
				next = s
			}
		}
		if next == nil {
			break
		}
		at := next.Items.Data[0].CurrentPeriodEnd
		m.now = time.Unix(at, 0).UTC()
		if next.CancelAtPeriodEnd {
			next.Status, next.EndedAt = "canceled", at
			m.emit("customer.subscription.deleted", next)
			continue
		}
		end := periodEnd(at, next.Items.Data)
		for i := range next.Items.Data {
			next.Items.Data[i].CurrentPeriodStart, next.Items.Data[i].CurrentPeriodEnd = at, end
		}
		amt, cur := licensed(next.Items.Data)
		_, ok := m.charge(next, amt, cur, at, end)
		next.Status = "active"
		if !ok {
			next.Status = "past_due"
		}
		m.emit("customer.subscription.updated", next)
	}
	m.now = time.Unix(target, 0).UTC()
}

// payOpen pays a subscription's open invoices and reactivates it.
func (m *mockStripe) payOpen(subID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.invOrder {
		if in := m.invoices[id]; in.SubscriptionID() == subID && in.Status == "open" {
			m.pay(in)
		}
	}
	s := m.subs[subID]
	s.Status = "active"
	m.emit("customer.subscription.updated", s)
}

func (m *mockStripe) allEvents() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}

func (m *mockStripe) sent(method, path string) []url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []url.Values
	for _, r := range m.requests {
		if r.method == method && r.path == path {
			out = append(out, r.form)
		}
	}
	return out
}

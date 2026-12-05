package paddle

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const mockKey = "pdl_sdbx_apikey_mock"

// mockPaddle is a stateful stand-in for the Paddle Billing v2 API: it keeps
// customers, products, prices, transactions, subscriptions and adjustments,
// charges saved payment methods when a transaction is created with automatic
// collection, adds tax at taxBP basis points on top of prices (Paddle is the
// merchant of record), and emits notification payloads for every change.
type mockPaddle struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	now        time.Time
	seq        map[string]int
	customers  map[string]*Customer
	custOrder  []string
	noPM       map[string]bool
	products   map[string]*Product
	prodOrder  []string
	prices     map[string]*Price
	priceOrder []string
	hidden     map[string]bool
	subs       map[string]*Subscription
	subOrder   []string
	txs        map[string]*Transaction
	txOrder    []string
	adjs       []*Adjustment
	events     [][]byte
	requests   []mockRequest
	decline    int
	action     int
	taxBP      int64
	pending    map[string][]mockLine
}

type mockRequest struct {
	method, path string
	body         map[string]any
	query        url.Values
}

func newMockPaddle(t *testing.T) *mockPaddle {
	t.Helper()
	m := &mockPaddle{
		t: t, now: time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC), seq: map[string]int{},
		customers: map[string]*Customer{}, noPM: map[string]bool{}, products: map[string]*Product{},
		prices: map[string]*Price{}, hidden: map[string]bool{}, pending: map[string][]mockLine{}, subs: map[string]*Subscription{}, txs: map[string]*Transaction{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockPaddle) client() *Client {
	return New(mockKey, BaseURL(m.srv.URL), HTTPClient(m.srv.Client()))
}

func (m *mockPaddle) clock() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now
}

func (m *mockPaddle) id(prefix string) string {
	m.seq[prefix]++
	return fmt.Sprintf("%s_mock%04d", prefix, m.seq[prefix])
}

type apiError struct {
	status          int
	typ, code, text string
}

func bad(code, format string, a ...any) *apiError {
	return &apiError{400, "request_error", code, fmt.Sprintf(format, a...)}
}

func missing(kind, id string) *apiError {
	return &apiError{404, "request_error", "not_found", "Entity " + kind + " " + id + " not found"}
}

func (m *mockPaddle) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, mockRequest{r.Method, r.URL.Path, body, r.URL.Query()})
	write := func(status int, v any) {
		b, _ := json.Marshal(v)
		w.WriteHeader(status)
		_, _ = w.Write(b)
	}
	if r.Header.Get("Authorization") != "Bearer "+mockKey {
		write(401, map[string]any{"error": map[string]string{"type": "request_error", "code": "authentication_missing", "detail": "bad key"}})
		return
	}
	if len(raw) > 0 && r.Header.Get("Content-Type") != "application/json" {
		write(400, map[string]any{"error": map[string]string{"type": "request_error", "code": "invalid_field", "detail": "JSON body required"}})
		return
	}
	v, more, err := m.route(r.Method, r.URL.Path, r.URL.Query(), raw, body)
	if err != nil {
		write(err.status, map[string]any{
			"error": map[string]string{"type": err.typ, "code": err.code, "detail": err.text},
			"meta":  map[string]string{"request_id": "req_mock"},
		})
		return
	}
	write(200, map[string]any{"data": v, "meta": map[string]any{"request_id": "req_mock", "pagination": map[string]any{"per_page": 200, "has_more": more}}})
}

func page[T any](items []T, idOf func(T) string, q url.Values) ([]T, bool) {
	if after := q.Get("after"); after != "" {
		i := slices.IndexFunc(items, func(x T) bool { return idOf(x) == after })
		if i >= 0 {
			items = items[i+1:]
		}
	}
	n, _ := strconv.Atoi(q.Get("per_page"))
	if n <= 0 {
		n = 50
	}
	if len(items) > n {
		return items[:n], true
	}
	return items, false
}

func decode(raw []byte, v any) {
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, v)
	}
}

func (m *mockPaddle) route(method, path string, q url.Values, raw []byte, body map[string]any) (any, bool, *apiError) {
	p := strings.Split(strings.Trim(path, "/"), "/")
	n := len(p)
	switch {
	case method == "POST" && path == "/customers":
		var cp CustomerParams
		decode(raw, &cp)
		return m.createCustomer(cp)
	case method == "GET" && path == "/customers":
		var out []Customer
		for _, id := range m.custOrder {
			if c := m.customers[id]; q.Get("email") == "" || strings.EqualFold(c.Email, q.Get("email")) {
				out = append(out, *c)
			}
		}
		pg, more := page(out, func(c Customer) string { return c.ID }, q)
		return pg, more, nil
	case n == 2 && p[0] == "customers":
		c, ok := m.customers[p[1]]
		if !ok {
			return nil, false, missing("customer", p[1])
		}
		if method == "PATCH" {
			var cp CustomerParams
			decode(raw, &cp)
			if cp.Email != "" {
				c.Email = cp.Email
			}
			if cp.Name != "" {
				c.Name = cp.Name
			}
			if c.CustomData == nil {
				c.CustomData = CustomData{}
			}
			for k, v := range cp.CustomData {
				c.CustomData[k] = v
			}
		}
		return c, false, nil
	case n == 3 && p[0] == "customers" && p[2] == "payment-methods":
		if m.customers[p[1]] == nil {
			return nil, false, missing("customer", p[1])
		}
		out := []PaymentMethod{}
		if !m.noPM[p[1]] {
			pm := PaymentMethod{ID: "paymtd_" + p[1], Type: "card", SavedAt: m.now}
			pm.Card = &struct {
				Type        string `json:"type"`
				Last4       string `json:"last4"`
				ExpiryMonth int    `json:"expiry_month"`
				ExpiryYear  int    `json:"expiry_year"`
			}{"visa", "4242", 12, 2034}
			out = append(out, pm)
		}
		return out, false, nil
	case method == "POST" && n == 3 && p[0] == "customers" && p[2] == "portal-sessions":
		if m.customers[p[1]] == nil {
			return nil, false, missing("customer", p[1])
		}
		id := m.id("cpls")
		out := map[string]any{"id": id, "urls": map[string]any{
			"general": map[string]string{"overview": "https://customer-portal.paddle.test/cpl_" + id}, "subscriptions": []any{}}}
		return out, false, nil
	case method == "POST" && path == "/products":
		var pp ProductParams
		decode(raw, &pp)
		if pp.Name == "" || pp.TaxCategory == "" {
			return nil, false, bad("invalid_field", "name and tax_category are required")
		}
		pr := &Product{ID: m.id("pro"), Name: pp.Name, Description: pp.Description, TaxCategory: pp.TaxCategory, Status: "active", CustomData: pp.CustomData}
		m.products[pr.ID] = pr
		m.prodOrder = append(m.prodOrder, pr.ID)
		return pr, false, nil
	case method == "GET" && path == "/products":
		var out []Product
		for _, id := range m.prodOrder {
			out = append(out, *m.products[id])
		}
		pg, more := page(out, func(x Product) string { return x.ID }, q)
		return pg, more, nil
	case method == "POST" && path == "/prices":
		var pp PriceParams
		decode(raw, &pp)
		if m.products[pp.ProductID] == nil {
			return nil, false, missing("product", pp.ProductID)
		}
		if pp.Description == "" || pp.UnitPrice.CurrencyCode == "" {
			return nil, false, bad("invalid_field", "description and unit_price are required")
		}
		pp.UnitPrice.CurrencyCode = strings.ToUpper(pp.UnitPrice.CurrencyCode)
		pr := &Price{ID: m.id("pri"), ProductID: pp.ProductID, Description: pp.Description, Status: "active", UnitPrice: pp.UnitPrice,
			BillingCycle: pp.BillingCycle, TrialPeriod: pp.TrialPeriod, TaxMode: cmpOr(pp.TaxMode, "account_setting"), CustomData: pp.CustomData}
		m.prices[pr.ID] = pr
		m.priceOrder = append(m.priceOrder, pr.ID)
		return pr, false, nil
	case method == "GET" && path == "/prices":
		var out []Price
		for _, id := range m.priceOrder {
			if pr := m.prices[id]; !m.hidden[id] && (q.Get("status") == "" || q.Get("status") == pr.Status) {
				out = append(out, *pr)
			}
		}
		pg, more := page(out, func(x Price) string { return x.ID }, q)
		return pg, more, nil
	case method == "PATCH" && n == 2 && p[0] == "prices":
		pr, ok := m.prices[p[1]]
		if !ok {
			return nil, false, missing("price", p[1])
		}
		var u PriceUpdate
		decode(raw, &u)
		if u.Status != "" {
			pr.Status = u.Status
		}
		return pr, false, nil
	case method == "POST" && path == "/transactions":
		var tp TransactionParams
		decode(raw, &tp)
		return m.createTransaction(tp)
	case method == "GET" && path == "/transactions":
		var out []Transaction
		for i := len(m.txOrder) - 1; i >= 0; i-- {
			tx := m.txs[m.txOrder[i]]
			if (q.Get("customer_id") == "" || tx.CustomerID == q.Get("customer_id")) && (q.Get("subscription_id") == "" || tx.SubscriptionID == q.Get("subscription_id")) {
				out = append(out, *tx)
			}
		}
		pg, more := page(out, func(x Transaction) string { return x.ID }, q)
		return pg, more, nil
	case n == 2 && p[0] == "transactions":
		if tx, ok := m.txs[p[1]]; ok {
			return tx, false, nil
		}
		return nil, false, missing("transaction", p[1])
	case n == 3 && p[0] == "transactions" && p[2] == "invoice":
		tx, ok := m.txs[p[1]]
		if !ok {
			return nil, false, missing("transaction", p[1])
		}
		if tx.InvoiceNumber == "" {
			return nil, false, bad("transaction_invoice_not_available", "no invoice for %s", tx.ID)
		}
		return map[string]string{"url": "https://paddle.test/invoices/" + tx.ID + ".pdf"}, false, nil
	case method == "GET" && path == "/subscriptions":
		var out []Subscription
		st := strings.Split(q.Get("status"), ",")
		for _, id := range m.subOrder {
			s := m.subs[id]
			if (q.Get("status") == "" && s.Status != "canceled" || slices.Contains(st, s.Status)) && (q.Get("customer_id") == "" || s.CustomerID == q.Get("customer_id")) {
				out = append(out, *s)
			}
		}
		pg, more := page(out, func(x Subscription) string { return x.ID }, q)
		return pg, more, nil
	case n == 2 && p[0] == "subscriptions":
		s, ok := m.subs[p[1]]
		if !ok {
			return nil, false, missing("subscription", p[1])
		}
		if method == "PATCH" {
			v, err := m.updateSubscription(s, raw)
			return v, false, err
		}
		out := *s
		if strings.Contains(q.Get("include"), "next_transaction") && s.Status != "canceled" && s.Status != "paused" {
			out.NextTransaction = m.nextPreview(s, s.Items)
		}
		return &out, false, nil
	case method == "PATCH" && n == 3 && p[0] == "subscriptions" && p[2] == "preview":
		s, ok := m.subs[p[1]]
		if !ok {
			return nil, false, missing("subscription", p[1])
		}
		return m.preview(s, raw)
	case method == "POST" && n == 3 && p[0] == "subscriptions":
		s, ok := m.subs[p[1]]
		if !ok {
			return nil, false, missing("subscription", p[1])
		}
		v, err := m.doAction(s, p[2], body)
		return v, false, err
	case method == "GET" && n == 3 && p[0] == "subscriptions" && p[2] == "update-payment-method-transaction":
		s, ok := m.subs[p[1]]
		if !ok {
			return nil, false, missing("subscription", p[1])
		}
		tx := m.mkTx(s.CustomerID, s.ID, "subscription_payment_method_change", nil, nil)
		tx.Status = "ready"
		tx.Checkout = &struct {
			URL string `json:"url"`
		}{"https://pay.paddle.test/checkout?_ptxn=" + tx.ID}
		return tx, false, nil
	case method == "POST" && path == "/adjustments":
		var ap AdjustmentParams
		decode(raw, &ap)
		return m.createAdjustment(ap)
	case method == "GET" && path == "/adjustments":
		out := []Adjustment{}
		for _, a := range m.adjs {
			if a.TransactionID == q.Get("transaction_id") {
				out = append(out, *a)
			}
		}
		return out, false, nil
	}
	return nil, false, &apiError{404, "request_error", "not_found", "no route " + method + " " + path}
}

func (m *mockPaddle) emit(typ string, obj any) {
	data, _ := json.Marshal(obj)
	ev, _ := json.Marshal(map[string]any{
		"event_id": m.id("evt"), "event_type": typ, "occurred_at": m.now.Format(time.RFC3339), "notification_id": m.id("ntf"),
		"data": json.RawMessage(data),
	})
	m.events = append(m.events, ev)
}

func (m *mockPaddle) createCustomer(cp CustomerParams) (any, bool, *apiError) {
	if cp.Email == "" {
		return nil, false, bad("invalid_field", "email is required")
	}
	for _, id := range m.custOrder {
		if strings.EqualFold(m.customers[id].Email, cp.Email) {
			return nil, false, &apiError{409, "request_error", "customer_already_exists", "customer email conflicts with customer of id " + id}
		}
	}
	c := &Customer{ID: m.id("ctm"), Email: cp.Email, Name: cp.Name, Locale: cmpOr(cp.Locale, "en"), Status: "active", CustomData: cp.CustomData, CreatedAt: m.now}
	m.customers[c.ID] = c
	m.custOrder = append(m.custOrder, c.ID)
	m.emit("customer.created", c)
	return c, false, nil
}

func (m *mockPaddle) lineTotals(subtotal int64, cur string) Totals {
	tax := (subtotal*m.taxBP + 5000) / 10000
	return Totals{Subtotal: Minor(subtotal), Tax: Minor(tax), Total: Minor(subtotal + tax), GrandTotal: Minor(subtotal + tax), CurrencyCode: cur}
}

func sumLines(lines []TransactionLine, cur string, rate string) TransactionDetails {
	d := TransactionDetails{LineItems: lines}
	t := Totals{CurrencyCode: cur}
	for _, l := range lines {
		t.Subtotal += l.Totals.Subtotal
		t.Tax += l.Totals.Tax
		t.Total += l.Totals.Total
	}
	t.GrandTotal = t.Total
	d.Totals = t
	if t.Tax > 0 {
		d.TaxRatesUsed = []TaxRateUsed{{TaxRate: rate, Totals: Totals{Subtotal: t.Subtotal, Tax: t.Tax, Total: t.Total, CurrencyCode: cur}}}
	}
	return d
}

func (m *mockPaddle) rate() string { return strconv.FormatFloat(float64(m.taxBP)/10000, 'f', -1, 64) }

type mockLine struct {
	price *Price
	qty   int64
}

func (m *mockPaddle) mkTx(customer, sub, origin string, custom CustomData, lines []TransactionLine) *Transaction {
	cur := "USD"
	if len(lines) > 0 {
		cur = lines[0].Totals.CurrencyCode
	}
	tx := &Transaction{ID: m.id("txn"), Status: "draft", CustomerID: customer, SubscriptionID: sub, CurrencyCode: cur,
		CollectionMode: "automatic", Origin: origin, CustomData: custom, CreatedAt: m.now}
	tx.Details = sumLines(lines, cur, m.rate())
	m.txs[tx.ID] = tx
	m.txOrder = append(m.txOrder, tx.ID)
	return tx
}

func (m *mockPaddle) linesFor(ml []mockLine, trial bool) []TransactionLine {
	var out []TransactionLine
	for _, l := range ml {
		sub := l.price.UnitPrice.Amount
		amount := int64(sub) * l.qty
		if trial {
			amount = 0
		}
		out = append(out, TransactionLine{ID: m.id("txnitm"), PriceID: l.price.ID, Quantity: l.qty,
			TaxRate: m.rate(), Totals: m.lineTotals(amount, l.price.UnitPrice.CurrencyCode)})
		out[len(out)-1].Product.Name = l.price.Description
	}
	return out
}

func (m *mockPaddle) createTransaction(tp TransactionParams) (any, bool, *apiError) {
	if tp.CustomerID != "" && m.customers[tp.CustomerID] == nil {
		return nil, false, missing("customer", tp.CustomerID)
	}
	var ml []mockLine
	for _, it := range tp.Items {
		if it.Quantity < 1 {
			return nil, false, bad("invalid_field", "quantity must be at least 1")
		}
		switch {
		case it.PriceID != "":
			pr, ok := m.prices[it.PriceID]
			if !ok || pr.Status != "active" {
				return nil, false, missing("price", it.PriceID)
			}
			ml = append(ml, mockLine{pr, it.Quantity})
		case it.Price != nil:
			prod := &Product{ID: m.id("pro"), Name: it.Price.Product.Name, TaxCategory: it.Price.Product.TaxCategory, Status: "active"}
			m.products[prod.ID] = prod
			pr := &Price{ID: m.id("pri"), ProductID: prod.ID, Description: it.Price.Description, Status: "active",
				UnitPrice: it.Price.UnitPrice, BillingCycle: it.Price.BillingCycle, CustomData: it.Price.CustomData}
			pr.UnitPrice.CurrencyCode = strings.ToUpper(pr.UnitPrice.CurrencyCode)
			m.prices[pr.ID], m.hidden[pr.ID] = pr, true
			ml = append(ml, mockLine{pr, it.Quantity})
		default:
			return nil, false, bad("invalid_field", "item needs price_id or price")
		}
	}
	trial := int64(0)
	if te, err := strconv.ParseInt(tp.CustomData[CustomTrialEnd], 10, 64); err == nil && te > m.now.Unix() && recurring(ml) {
		trial = te
	}
	tx := m.mkTx(tp.CustomerID, "", "api", tp.CustomData, m.linesFor(ml, trial > 0))
	tx.CollectionMode = cmpOr(tp.CollectionMode, "automatic")
	tx.Status = "ready"
	base := "https://pay.paddle.test/checkout"
	if tp.Checkout != nil && tp.Checkout.URL != "" {
		base = tp.Checkout.URL
	}
	tx.Checkout = &struct {
		URL string `json:"url"`
	}{base + "?_ptxn=" + tx.ID}
	m.pending[tx.ID] = ml
	if tp.Checkout == nil && tx.CollectionMode == "automatic" && tx.CustomerID != "" && !m.noPM[tx.CustomerID] {
		m.attempt(tx)
	}
	return tx, false, nil
}

func recurring(ml []mockLine) bool {
	for _, l := range ml {
		if l.price.BillingCycle == nil {
			return false
		}
	}
	return len(ml) > 0
}

func periodEnd(start time.Time, items []SubscriptionItem) time.Time {
	for _, it := range items {
		if it.Price.BillingCycle != nil && it.Price.BillingCycle.Interval == "year" {
			return start.AddDate(1, 0, 0)
		}
	}
	return start.AddDate(0, 1, 0)
}

func (m *mockPaddle) attempt(tx *Transaction) {
	switch {
	case m.action > 0:
		m.action--
	case m.decline > 0:
		m.decline--
		tx.Status = "past_due"
		tx.Payments = append(tx.Payments, Payment{ID: m.id("txnpay"), Status: "error", Amount: tx.Details.Totals.GrandTotal})
		m.emit("transaction.payment_failed", tx)
	default:
		m.complete(tx)
	}
}

func (m *mockPaddle) complete(tx *Transaction) {
	if ml := m.pending[tx.ID]; tx.SubscriptionID == "" && recurring(ml) {
		s := m.createSub(tx, ml)
		tx.SubscriptionID, tx.BillingPeriod = s.ID, s.CurrentBillingPeriod
	}
	tx.Status, tx.InvoiceID, tx.BilledAt = "completed", m.id("inv"), m.now
	tx.InvoiceNumber = fmt.Sprintf("MOCK-%04d", m.seq["inv"])
	tx.Payments = append(tx.Payments, Payment{ID: m.id("txnpay"), Status: "captured", Amount: tx.Details.Totals.GrandTotal})
	m.emit("transaction.completed", tx)
}

func (m *mockPaddle) createSub(tx *Transaction, ml []mockLine) *Subscription {
	s := &Subscription{ID: m.id("sub"), Status: "active", CustomerID: tx.CustomerID, CurrencyCode: tx.CurrencyCode,
		CollectionMode: "automatic", CreatedAt: m.now, StartedAt: m.now, CustomData: tx.CustomData}
	for _, l := range ml {
		s.Items = append(s.Items, SubscriptionItem{Status: "active", Quantity: l.qty, Recurring: true, Price: *l.price})
	}
	end := periodEnd(m.now, s.Items)
	if te, err := strconv.ParseInt(tx.CustomData[CustomTrialEnd], 10, 64); err == nil && te > m.now.Unix() {
		end = time.Unix(te, 0).UTC()
		s.Status = "trialing"
		for i := range s.Items {
			s.Items[i].Status = "trialing"
			s.Items[i].TrialDates = &Period{StartsAt: m.now, EndsAt: end}
		}
	}
	s.CurrentBillingPeriod, s.NextBilledAt = &Period{StartsAt: m.now, EndsAt: end}, end
	m.subs[s.ID] = s
	m.subOrder = append(m.subOrder, s.ID)
	m.emit("subscription.created", s)
	return s
}

func subtotal(items []SubscriptionItem) int64 {
	var sum int64
	for _, it := range items {
		sum += int64(it.Price.UnitPrice.Amount) * it.Quantity
	}
	return sum
}

func (m *mockPaddle) itemLines(items []SubscriptionItem) []TransactionLine {
	var ml []mockLine
	for _, it := range items {
		ml = append(ml, mockLine{m.prices[it.Price.ID], it.Quantity})
	}
	return m.linesFor(ml, false)
}

// charge bills a subscription with lines. A queued decline marks the
// subscription past due.
func (m *mockPaddle) charge(s *Subscription, lines []TransactionLine, origin string) bool {
	tx := m.mkTx(s.CustomerID, s.ID, origin, s.CustomData, lines)
	tx.BillingPeriod = s.CurrentBillingPeriod
	tx.Status = "ready"
	m.attempt(tx)
	if tx.Status != "completed" {
		s.Status = "past_due"
		m.emit("subscription.past_due", s)
		return false
	}
	return true
}

type updateBody struct {
	Items        []SubscriptionItemParams `json:"items"`
	Mode         string                   `json:"proration_billing_mode"`
	CustomData   CustomData               `json:"custom_data"`
	NextBilledAt time.Time                `json:"next_billed_at"`
}

func (m *mockPaddle) newItems(s *Subscription, ps []SubscriptionItemParams) ([]SubscriptionItem, *apiError) {
	var out []SubscriptionItem
	for _, ip := range ps {
		pr, ok := m.prices[ip.PriceID]
		if !ok || pr.Status != "active" {
			return nil, missing("price", ip.PriceID)
		}
		if ip.Quantity < 1 {
			return nil, bad("invalid_field", "quantity must be at least 1")
		}
		it := SubscriptionItem{Status: "active", Quantity: ip.Quantity, Recurring: true, Price: *pr}
		if s.Status == "trialing" {
			it.Status, it.TrialDates = "trialing", s.Items[0].TrialDates
		}
		out = append(out, it)
	}
	return out, nil
}

func (m *mockPaddle) fraction(s *Subscription, amount int64) int64 {
	p := s.CurrentBillingPeriod
	return amount * int64(p.EndsAt.Sub(m.now)) / int64(p.EndsAt.Sub(p.StartsAt))
}

func (m *mockPaddle) updateSubscription(s *Subscription, raw []byte) (any, *apiError) {
	if s.Status == "canceled" {
		return nil, bad("subscription_update_when_canceled", "subscription %s is canceled", s.ID)
	}
	var u updateBody
	decode(raw, &u)
	var keys map[string]json.RawMessage
	decode(raw, &keys)
	if u.Items != nil {
		items, err := m.newItems(s, u.Items)
		if err != nil {
			return nil, err
		}
		old, nw := subtotal(s.Items), subtotal(items)
		s.Items = items
		switch {
		case s.Status == "trialing":
		case u.Mode == FullImmediately:
			s.CurrentBillingPeriod = &Period{StartsAt: m.now, EndsAt: periodEnd(m.now, items)}
			s.NextBilledAt = s.CurrentBillingPeriod.EndsAt
			if m.charge(s, m.itemLines(items), "subscription_update") {
				s.Status = "active"
			}
		case u.Mode == ProratedImmediately && nw > old:
			d := m.fraction(s, nw-old)
			line := TransactionLine{ID: m.id("txnitm"), PriceID: items[0].Price.ID, Quantity: 1, TaxRate: m.rate(), Totals: m.lineTotals(d, s.CurrencyCode)}
			line.Proration = &struct {
				Rate          string `json:"rate"`
				BillingPeriod Period `json:"billing_period"`
			}{Rate: "1", BillingPeriod: Period{StartsAt: m.now, EndsAt: s.CurrentBillingPeriod.EndsAt}}
			m.charge(s, []TransactionLine{line}, "subscription_update")
		}
	}
	if u.CustomData != nil {
		s.CustomData = merge(s.CustomData, u.CustomData)
	}
	if _, ok := keys["scheduled_change"]; ok {
		s.ScheduledChange = nil
	}
	if !u.NextBilledAt.IsZero() {
		if s.Status == "trialing" {
			for i := range s.Items {
				s.Items[i].TrialDates = &Period{StartsAt: s.Items[i].TrialDates.StartsAt, EndsAt: u.NextBilledAt}
			}
			s.CurrentBillingPeriod = &Period{StartsAt: s.CurrentBillingPeriod.StartsAt, EndsAt: u.NextBilledAt}
		}
		s.NextBilledAt = u.NextBilledAt
	}
	m.emit("subscription.updated", s)
	return s, nil
}

func (m *mockPaddle) nextPreview(s *Subscription, items []SubscriptionItem) *TransactionPreview {
	start := s.CurrentBillingPeriod.EndsAt
	return &TransactionPreview{CurrencyCode: s.CurrencyCode, BillingPeriod: &Period{StartsAt: start, EndsAt: periodEnd(start, items)},
		Details: sumLines(m.itemLines(items), s.CurrencyCode, m.rate())}
}

func (m *mockPaddle) preview(s *Subscription, raw []byte) (any, bool, *apiError) {
	var u updateBody
	decode(raw, &u)
	items := s.Items
	if u.Items != nil {
		var err *apiError
		if items, err = m.newItems(s, u.Items); err != nil {
			return nil, false, err
		}
	}
	out := &SubscriptionPreview{CurrencyCode: s.CurrencyCode, NextTransaction: m.nextPreview(s, items)}
	if s.Status == "trialing" || (u.Mode != ProratedImmediately && u.Mode != FullImmediately) {
		return out, false, nil
	}
	old, nw := subtotal(s.Items), subtotal(items)
	credit, charge := m.fraction(s, old), m.fraction(s, nw)
	if u.Mode == FullImmediately {
		credit, charge = 0, nw
	}
	lines := []TransactionLine{
		{ID: "txnitm_prev1", PriceID: s.Items[0].Price.ID, Quantity: 1, Totals: m.lineTotals(-credit, s.CurrencyCode)},
		{ID: "txnitm_prev2", PriceID: items[0].Price.ID, Quantity: 1, Totals: m.lineTotals(charge, s.CurrencyCode)},
	}
	for i := range lines {
		lines[i].Proration = &struct {
			Rate          string `json:"rate"`
			BillingPeriod Period `json:"billing_period"`
		}{Rate: "1"}
	}
	out.ImmediateTransaction = &TransactionPreview{CurrencyCode: s.CurrencyCode, BillingPeriod: s.CurrentBillingPeriod, Details: sumLines(lines, s.CurrencyCode, m.rate())}
	sum := &UpdateSummary{Credit: UpdateAmount{Minor(credit), s.CurrencyCode}, Charge: UpdateAmount{Minor(charge), s.CurrencyCode}}
	sum.Result.Action, sum.Result.Amount, sum.Result.CurrencyCode = "charge", Minor(charge-credit), s.CurrencyCode
	if charge < credit {
		sum.Result.Action, sum.Result.Amount = "credit", Minor(credit-charge)
	}
	out.UpdateSummary = sum
	return out, false, nil
}

func (m *mockPaddle) doAction(s *Subscription, what string, body map[string]any) (any, *apiError) {
	from, _ := body["effective_from"].(string)
	switch what {
	case "cancel":
		if s.Status == "canceled" {
			return nil, bad("subscription_update_when_canceled", "subscription %s is canceled", s.ID)
		}
		if from == Immediately {
			s.Status, s.CanceledAt, s.ScheduledChange = "canceled", m.now, nil
			m.emit("subscription.canceled", s)
		} else {
			s.ScheduledChange = &ScheduledChange{Action: "cancel", EffectiveAt: s.CurrentBillingPeriod.EndsAt}
			m.emit("subscription.updated", s)
		}
	case "pause":
		if s.Status != "active" && s.Status != "past_due" {
			return nil, bad("subscription_update_when_not_active", "subscription %s is %s", s.ID, s.Status)
		}
		if from == Immediately {
			s.Status, s.PausedAt = "paused", m.now
			if ra, _ := body["resume_at"].(string); ra != "" {
				t, _ := time.Parse(time.RFC3339, ra)
				s.ScheduledChange = &ScheduledChange{Action: "resume", EffectiveAt: t, ResumeAt: t}
			}
			m.emit("subscription.paused", s)
		} else {
			s.ScheduledChange = &ScheduledChange{Action: "pause", EffectiveAt: s.CurrentBillingPeriod.EndsAt}
			m.emit("subscription.updated", s)
		}
	case "resume":
		if s.Status != "paused" {
			return nil, bad("subscription_resume_when_not_paused", "subscription %s is %s", s.ID, s.Status)
		}
		end := periodEnd(m.now, s.Items)
		s.Status, s.PausedAt, s.ScheduledChange = "active", time.Time{}, nil
		s.CurrentBillingPeriod, s.NextBilledAt = &Period{StartsAt: m.now, EndsAt: end}, end
		m.emit("subscription.resumed", s)
	default:
		return nil, &apiError{404, "request_error", "not_found", "no action " + what}
	}
	return s, nil
}

func (m *mockPaddle) createAdjustment(ap AdjustmentParams) (any, bool, *apiError) {
	tx, ok := m.txs[ap.TransactionID]
	if !ok {
		return nil, false, missing("transaction", ap.TransactionID)
	}
	if ap.Action != "refund" || ap.Reason == "" || tx.Status != "completed" {
		return nil, false, bad("adjustment_invalid", "refund needs a reason and a completed transaction")
	}
	done := map[string]Minor{}
	prior := false
	for _, a := range m.adjs {
		if a.TransactionID == tx.ID {
			prior = true
			for _, it := range a.Items {
				done[it.ItemID] += it.Amount
			}
		}
	}
	a := &Adjustment{ID: m.id("adj"), Action: "refund", Type: ap.Type, TransactionID: tx.ID, SubscriptionID: tx.SubscriptionID,
		CustomerID: tx.CustomerID, Reason: ap.Reason, Status: "approved", CurrencyCode: tx.CurrencyCode, CreatedAt: m.now}
	add := func(l TransactionLine, net Minor, typ string) {
		t := m.lineTotals(int64(net), tx.CurrencyCode)
		a.Items = append(a.Items, AdjustmentItem{ItemID: l.ID, Type: typ, Amount: net, Totals: t})
		a.Totals.Subtotal += t.Subtotal
		a.Totals.Tax += t.Tax
		a.Totals.Total += t.Total
	}
	a.Totals.CurrencyCode = tx.CurrencyCode
	switch ap.Type {
	case "full":
		if prior {
			return nil, false, bad("adjustment_invalid", "transaction %s already has adjustments", tx.ID)
		}
		for _, l := range tx.Details.LineItems {
			add(l, l.Totals.Subtotal, "full")
		}
	case "partial":
		for _, ip := range ap.Items {
			i := slices.IndexFunc(tx.Details.LineItems, func(l TransactionLine) bool { return l.ID == ip.ItemID })
			if i < 0 {
				return nil, false, missing("transaction item", ip.ItemID)
			}
			l := tx.Details.LineItems[i]
			if ip.Amount <= 0 || done[l.ID]+ip.Amount > l.Totals.Subtotal {
				return nil, false, bad("adjustment_amount_exceeds_item", "amount exceeds what is left on %s", l.ID)
			}
			add(l, ip.Amount, "partial")
		}
		if len(a.Items) == 0 {
			return nil, false, bad("invalid_field", "partial adjustments need items")
		}
	default:
		return nil, false, bad("invalid_field", "type must be full or partial")
	}
	m.adjs = append(m.adjs, a)
	m.emit("adjustment.created", a)
	return a, false, nil
}

// completeCheckout finishes a hosted checkout as when the customer pays.
func (m *mockPaddle) completeCheckout(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tx := m.txs[id]
	if tx == nil || tx.Status != "ready" {
		m.t.Fatalf("checkout %s cannot be completed", id)
	}
	m.complete(tx)
}

// advance moves the clock, ending trials and periods on the way: a
// subscription canceled at period end ends; others renew and charge.
func (m *mockPaddle) advance(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	target := m.now.Add(d)
	for {
		var next *Subscription
		for _, id := range m.subOrder {
			s := m.subs[id]
			if s.Status == "canceled" || s.Status == "paused" {
				continue
			}
			if e := s.CurrentBillingPeriod.EndsAt; !e.After(target) && (next == nil || e.Before(next.CurrentBillingPeriod.EndsAt)) {
				next = s
			}
		}
		if next == nil {
			break
		}
		at := next.CurrentBillingPeriod.EndsAt
		m.now = at
		if sc := next.ScheduledChange; sc != nil && sc.Action == "cancel" {
			next.Status, next.CanceledAt, next.ScheduledChange = "canceled", at, nil
			m.emit("subscription.canceled", next)
			continue
		}
		for i := range next.Items {
			next.Items[i].Status = "active"
		}
		end := periodEnd(at, next.Items)
		next.CurrentBillingPeriod, next.NextBilledAt = &Period{StartsAt: at, EndsAt: end}, end
		next.Status = "active"
		m.charge(next, m.itemLines(next.Items), "subscription_recurring")
		m.emit("subscription.updated", next)
	}
	m.now = target
}

// payOpen pays a subscription's past-due transactions and reactivates it.
func (m *mockPaddle) payOpen(subID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.txOrder {
		if tx := m.txs[id]; tx.SubscriptionID == subID && tx.Status == "past_due" {
			m.complete(tx)
		}
	}
	s := m.subs[subID]
	s.Status = "active"
	m.emit("subscription.updated", s)
}

func (m *mockPaddle) allEvents() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}

func (m *mockPaddle) sent(method, path string) []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []map[string]any
	for _, r := range m.requests {
		if r.method == method && r.path == path {
			out = append(out, r.body)
		}
	}
	return out
}
